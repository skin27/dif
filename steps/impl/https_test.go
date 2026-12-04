package impl

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	flowdef "dif/flows/definition"
	"dif/internal/sanitize"
	"dif/keystore"
	"dif/message"
	stepdef "dif/steps/definition"
)

const (
	testIdentity   = "../../keystore/testdata/server-identity.p12"
	testTrustStore = "../../keystore/testdata/truststore.p12"
	testPassword   = "changeit"
)

// freeAddr returns a local address with a port that is free right now.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// trustingClient trusts the test server identity.
func trustingClient(t *testing.T) *http.Client {
	t.Helper()
	pool, err := keystore.LoadTrustPool(testTrustStore, testPassword)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}},
	}
}

// serve runs an https source for uri until the test ends (or stop is called)
// and waits until it accepts connections. Run's error is sent on errs.
func serve(t *testing.T, uri string, opts map[string]any, emit stepdef.Emit) (stop func(), errs chan error) {
	t.Helper()
	all := map[string]any{"serverIdentityFile": testIdentity, "serverIdentityPassword": testPassword}
	for k, v := range opts {
		all[k] = v
	}
	src := mustProcessor(t, stepdef.Source, uri, all).(stepdef.SourceProcessor)

	ctx, cancel := context.WithCancel(context.Background())
	errs = make(chan error, 1)
	done := make(chan struct{})
	go func() {
		errs <- src.Run(ctx, emit)
		close(done)
	}()
	stop = func() {
		cancel()
		<-done
	}
	t.Cleanup(stop)
	return stop, errs
}

// waitServing waits until a request to url gets an HTTP response.
func waitServing(t *testing.T, c *http.Client, url string) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if resp, err := c.Get(url); err == nil {
			resp.Body.Close()
			return
		}
	}
	t.Fatalf("%s is not served", url)
}

func call(t *testing.T, c *http.Client, method, url, body string) (int, string, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Test", "yes")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data), resp.Header
}

// pong replies to every message with "pong <body>" and passes the message to seen.
func pong(seen chan message.Message) stepdef.Emit {
	return func(m message.Message, reply func(message.Message, error)) error {
		if seen != nil {
			seen <- m
		}
		out := message.New("pong " + text(m[message.Body]))
		out["Content-Type"] = "text/x-pong"
		reply(out, nil)
		return nil
	}
}

func TestHTTPSSourceRequestReply(t *testing.T) {
	addr, c := freeAddr(t), trustingClient(t)
	seen := make(chan message.Message, 10)
	serve(t, "https://"+addr+"/in", nil, pong(seen))
	waitServing(t, c, "https://"+addr+"/in")
	<-seen // the probe

	status, body, h := call(t, c, http.MethodPost, "https://"+addr+"/in", "ping")
	if status != 200 || body != "pong ping" || h.Get("Content-Type") != "text/x-pong" {
		t.Errorf("reply = %d %q %q, want 200 \"pong ping\" text/x-pong", status, body, h.Get("Content-Type"))
	}
	m := <-seen
	if m["X-Test"] != "yes" || m[message.TraceID] == nil {
		t.Errorf("message = %v, want the request headers and metadata", m)
	}
	if _, ok := m["http.method"]; ok {
		t.Error("http.method set without preserveHttpHeaders")
	}

	if status, _, _ := call(t, c, http.MethodGet, "https://"+addr+"/other", ""); status != 404 {
		t.Errorf("other path: status %d, want 404", status)
	}
	if status, _, _ := call(t, c, http.MethodGet, "https://"+addr+"/in/sub", ""); status != 404 {
		t.Errorf("sub path without matchPrefix: status %d, want 404", status)
	}
}

func TestHTTPSSourceOptions(t *testing.T) {
	addr, c := freeAddr(t), trustingClient(t)
	seen := make(chan message.Message, 10)
	serve(t, "https://"+addr+"/api", map[string]any{"matchPrefix": true, "preserveHttpHeaders": "true"}, pong(seen))
	waitServing(t, c, "https://"+addr+"/api")
	<-seen

	status, body, _ := call(t, c, http.MethodPut, "https://"+addr+"/api/orders?id=7", "x")
	if status != 200 || body != "pong x" {
		t.Errorf("prefix match: %d %q", status, body)
	}
	m := <-seen
	for k, want := range map[string]string{"http.method": "PUT", "http.path": "/api/orders", "http.query": "id=7", "http.uri": "/api/orders?id=7"} {
		if m[k] != want {
			t.Errorf("%s = %v, want %q", k, m[k], want)
		}
	}
}

// TestHTTPSSourceQueryParametersAreHeaders checks that ?config=A reaches the
// flow as the header config, as in Camel, without reaching the body or metadata.
func TestHTTPSSourceQueryParametersAreHeaders(t *testing.T) {
	addr, c := freeAddr(t), trustingClient(t)
	seen := make(chan message.Message, 10)
	serve(t, "https://"+addr+"/q", nil, pong(seen))
	waitServing(t, c, "https://"+addr+"/q")
	<-seen

	url := "https://" + addr + "/q?config=TTT&list=a&list=b&empty=&body=evil&metadata.traceid=evil&X-Test=fromquery"
	if status, body, _ := call(t, c, http.MethodPost, url, "payload"); status != 200 || body != "pong payload" {
		t.Fatalf("reply = %d %q, want 200 \"pong payload\"", status, body)
	}
	m := <-seen
	for k, want := range map[string]any{"config": "TTT", "list": "a,b", "empty": "", message.Body: "payload", "X-Test": "yes"} {
		if m[k] != want {
			t.Errorf("%s = %v, want %v", k, m[k], want)
		}
	}
	if m[message.TraceID] == "evil" {
		t.Error("a query parameter set the trace id")
	}
	// The headers and query parameters are the inbound headers, the body,
	// metadata and identity the source adds are not.
	for k, want := range map[string]any{"config": "TTT", "list": "a,b", "X-Test": "yes"} {
		if v, ok := m.InboundValue(k); !ok || v != want {
			t.Errorf("inbound %s = %v, %v; want %v", k, v, ok, want)
		}
	}
	for _, k := range []string{message.Body, message.MessageID, message.TraceID, message.Timestamp} {
		if _, ok := m.InboundValue(k); ok {
			t.Errorf("%s is recorded as an inbound header", k)
		}
	}
}

func TestHTTPSSourceOneWay(t *testing.T) {
	addr, c := freeAddr(t), trustingClient(t)
	seen := make(chan message.Message, 10)
	emit := func(m message.Message, reply func(message.Message, error)) error {
		if reply != nil {
			t.Error("one-way source waits for a reply")
		}
		seen <- m
		return nil
	}
	serve(t, "https://"+addr+"/in", map[string]any{"exchangePattern": "InOnly", "matchOnUriPrefix": true, "authenticationPreemptive": true}, emit)
	waitServing(t, c, "https://"+addr+"/in")
	<-seen

	status, body, _ := call(t, c, http.MethodPost, "https://"+addr+"/in/sub", "ping")
	if status != 200 || body != "ping" {
		t.Errorf("reply = %d %q, want 200 \"ping\" (the request)", status, body)
	}
	if m := <-seen; m[message.Body] != "ping" {
		t.Errorf("message body = %v, want ping", m[message.Body])
	}
}

func TestHTTPSSourceErrors(t *testing.T) {
	addr, c := freeAddr(t), trustingClient(t)
	ids := make(chan string, 10)
	fail := func(m message.Message, reply func(message.Message, error)) error {
		ids <- m[message.MessageID].(string)
		m[message.MessageID] = "changed by the flow"
		reply(nil, errors.New("step x: dial tcp 10.0.0.7:5432: boom"))
		return nil
	}
	serve(t, "https://"+addr+"/fail", nil, fail)
	serve(t, "https://"+addr+"/expose", map[string]any{"exposeErrors": true}, fail)
	serve(t, "https://"+addr+"/stopping", nil, func(message.Message, func(message.Message, error)) error {
		return errors.New("flow is stopping")
	})
	waitServing(t, c, "https://"+addr+"/fail")
	<-ids // the probe
	waitServing(t, c, "https://"+addr+"/expose")
	<-ids

	// By default the caller learns that the flow failed, and the id of the
	// message to quote, not what the error says about the inside.
	status, body, _ := call(t, c, http.MethodPost, "https://"+addr+"/fail", "")
	id := <-ids
	if want := "internal error (Message-Id " + id + ")\n"; status != 500 || body != want {
		t.Errorf("failed message: %d %q, want 500 %q", status, body, want)
	}
	if strings.Contains(body, "10.0.0.7") || strings.Contains(body, "boom") {
		t.Errorf("failed message: the reply %q tells the error", body)
	}
	// exposeErrors answers with the error.
	if status, body, _ := call(t, c, http.MethodPost, "https://"+addr+"/expose", ""); status != 500 || !strings.Contains(body, "step x: dial tcp 10.0.0.7:5432: boom") {
		t.Errorf("exposeErrors: %d %q, want 500 with the error", status, body)
	}
	<-ids
	if status, _, _ := call(t, c, http.MethodPost, "https://"+addr+"/stopping", ""); status != 503 {
		t.Errorf("stopping flow: %d, want 503", status)
	}
}

func TestHTTPSSourceSharedPort(t *testing.T) {
	addr, c := freeAddr(t), trustingClient(t)
	stopA, _ := serve(t, "https://"+addr+"/a", nil, pong(nil))
	stopB, _ := serve(t, "https://"+addr+"/b", nil, pong(nil))
	waitServing(t, c, "https://"+addr+"/a")
	waitServing(t, c, "https://"+addr+"/b")

	// The same path on the same address belongs to one flow only.
	_, errs := serve(t, "https://"+addr+"/a", nil, pong(nil))
	if err := <-errs; err == nil || !strings.Contains(err.Error(), "path /a on "+addr+" is already served") {
		t.Errorf("duplicate path: err = %v", err)
	}

	// All routes at one address share its certificate.
	other := filepath.Join(t.TempDir(), "other.p12")
	data, err := os.ReadFile(testIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, data, 0o644); err != nil {
		t.Fatal(err)
	}
	_, errs = serve(t, "https://"+addr+"/c", map[string]any{"serverIdentityFile": other}, pong(nil))
	if err := <-errs; err == nil || !strings.Contains(err.Error(), "already serves with server identity") {
		t.Errorf("other identity: err = %v", err)
	}

	stopA()
	if status, body, _ := call(t, c, http.MethodPost, "https://"+addr+"/b", "still"); status != 200 || body != "pong still" {
		t.Errorf("b after a stopped: %d %q", status, body)
	}
	stopB()
	if _, err := c.Get("https://" + addr + "/b"); err == nil {
		t.Error("the server still runs after its last flow stopped")
	}
	listeners := testChannels(t).https
	listeners.Lock()
	defer listeners.Unlock()
	if listeners.m[addr] != nil {
		t.Error("the server is still registered")
	}
}

func TestHTTPSSourceInvalid(t *testing.T) {
	ok := map[string]any{"serverIdentityFile": testIdentity, "serverIdentityPassword": testPassword}
	with := func(k string, v any) map[string]any {
		m := map[string]any{k: v}
		for k, v := range ok {
			if _, set := m[k]; !set {
				m[k] = v
			}
		}
		return m
	}
	wantInvalid(t, stepdef.Source, "https://localhost:9001/x", with("serverIdentityPassword", "wrong"), "server identity: ")
	wantInvalid(t, stepdef.Source, "https://localhost:9001/x", with("serverIdentityPassword", "wrong"), "wrong password")
	wantInvalid(t, stepdef.Source, "https://localhost:9001/x", with("serverIdentityFile", "missing.p12"), "server identity: open missing.p12")
	wantInvalid(t, stepdef.Source, "https://localhost:9001/x", with("serverIdentityFile", testTrustStore), "holds 0 private keys")
	wantInvalid(t, stepdef.Source, "https:nohost", ok, "want https://host:port/path")
	wantInvalid(t, stepdef.Source, "https://localhost/x", with("exchangePattern", "InOptionalOut"), "exchangePattern")

	// The password falls back to the environment.
	t.Setenv("DIF_SERVER_IDENTITY_PASSWORD", testPassword)
	if _, err := newProcessor(t, stepdef.Source, "https://localhost/x", map[string]any{"serverIdentityFile": testIdentity}); err != nil {
		t.Errorf("password from the environment: %v", err)
	}
}

func TestSplitAddress(t *testing.T) {
	for in, want := range map[string][2]string{
		"//0.0.0.0:9001/_new2/httpsinbound": {"0.0.0.0:9001", "/_new2/httpsinbound"},
		"//localhost/x":                     {"localhost:443", "/x"},
		"//localhost:8443":                  {"localhost:8443", "/"},
		"//[::1]:9001/x":                    {"[::1]:9001", "/x"},
	} {
		addr, path, err := splitAddress(in)
		if err != nil || addr != want[0] || path != want[1] {
			t.Errorf("splitAddress(%q) = %q, %q, %v; want %q, %q", in, addr, path, err, want[0], want[1])
		}
	}
}

// testServer is a TLS server with the test identity, which the test trust store trusts.
func testServer(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	cert, err := keystore.LoadIdentity(testIdentity, testPassword)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func newHTTPSActionT(t *testing.T, url string, opts map[string]any) stepdef.ActionProcessor {
	t.Helper()
	all := map[string]any{"trustStoreFile": testTrustStore, "trustStorePassword": testPassword}
	for k, v := range opts {
		all[k] = v
	}
	return mustProcessor(t, stepdef.Action, url, all).(stepdef.ActionProcessor)
}

func TestHTTPSAction(t *testing.T) {
	type request struct {
		method, body string
		header       http.Header
	}
	got := make(chan request, 1)
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- request{r.Method, string(b), r.Header}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		io.WriteString(w, `{"ok":true}`)
	})

	for _, method := range []string{"GET", "POST"} {
		m := message.New("payload")
		m["X-Custom"] = "1"
		m["Accept-Encoding"] = "gzip" // from an inbound request; not passed on
		m["http.method"] = "PUT"
		m["count"] = 3    // not a string: not sent
		m["bad"] = "a\nb" // not a valid header value: not sent
		m["Content-Type"] = "text/plain"

		out, err := newHTTPSActionT(t, srv.URL+"/orders", map[string]any{"httpMethod": method}).Process(context.Background(), m)
		if err != nil {
			t.Fatal(err)
		}
		r := <-got
		wantBody := "payload"
		if method == "GET" {
			wantBody = ""
		}
		if r.method != method || r.body != wantBody {
			t.Errorf("%s: server got %s %q, want body %q", method, r.method, r.body, wantBody)
		}
		if r.header.Get("X-Custom") != "1" || r.header.Get("Count") != "" || r.header.Get("Bad") != "" ||
			r.header.Get("Http.method") != "" || r.header.Get("Metadata.traceid") != "" {
			t.Errorf("%s: server got headers %v", method, r.header)
		}
		if out[message.Body] != `{"ok":true}` || out["http.status"] != 201 || out["Content-Type"] != "application/json" {
			t.Errorf("%s: message = %v", method, out)
		}
	}
}

func TestHTTPSActionFailures(t *testing.T) {
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow":
			time.Sleep(300 * time.Millisecond)
		case "/slowbody":
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			select { // until the client gives up
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		http.Error(w, "nope", http.StatusNotFound)
	})

	// An error status is a normal response unless throwExceptionOnFailure is set.
	out, err := newHTTPSActionT(t, srv.URL+"/x", nil).Process(context.Background(), message.New(nil))
	if err != nil || out["http.status"] != 404 {
		t.Errorf("404 = %v, %v; want http.status 404 and no error", out, err)
	}
	_, err = newHTTPSActionT(t, srv.URL+"/x", map[string]any{"throwExceptionOnFailure": true}).Process(context.Background(), message.New(nil))
	if err == nil || !strings.Contains(err.Error(), "404 Not Found") {
		t.Errorf("throwExceptionOnFailure: err = %v", err)
	}

	// Running out of socketTimeout gives one error, whichever of the client's
	// two deadlines notices it first; the caller's own deadline is not
	// reported as socketTimeout.
	for _, c := range []struct {
		name, path string
		timeout    int
		ctxTimeout time.Duration
		want       string
	}{
		{"headers", "/slow", 50, 0, "no response within socketTimeout 50ms"},
		{"body", "/slowbody", 500, 0, "response not read within socketTimeout 500ms"},
		{"caller deadline", "/slow", 5000, 50 * time.Millisecond, "context deadline exceeded"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			if c.ctxTimeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, c.ctxTimeout)
				defer cancel()
			}
			_, err := newHTTPSActionT(t, srv.URL+c.path, map[string]any{"socketTimeout": c.timeout}).Process(ctx, message.New(nil))
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want %q wrapping context.DeadlineExceeded", err, c.want)
			}
			if c.ctxTimeout > 0 && strings.Contains(err.Error(), "socketTimeout") {
				t.Errorf("err = %v, want the caller's deadline, not socketTimeout", err)
			}
		})
	}

	// A server outside the trust store is rejected.
	untrusted := httptest.NewTLSServer(http.NotFoundHandler())
	defer untrusted.Close()
	_, err = newHTTPSActionT(t, untrusted.URL, nil).Process(context.Background(), message.New(nil))
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Errorf("untrusted server: err = %v", err)
	}
}

func TestHTTPSActionInvalid(t *testing.T) {
	trust := map[string]any{"trustStoreFile": testTrustStore, "trustStorePassword": testPassword}
	wantInvalid(t, stepdef.Action, "https://localhost/x", map[string]any{"trustStoreFile": testTrustStore, "trustStorePassword": "wrong"}, "trust store: ")
	wantInvalid(t, stepdef.Action, "https://localhost/x", map[string]any{"trustStoreFile": "missing.p12"}, "trust store: open missing.p12")
	wantInvalid(t, stepdef.Action, "https:nohost", trust, "want https://host[:port]/path")
	wantInvalid(t, stepdef.Action, "https://localhost/x", map[string]any{"httpMethod": "FETCH"}, `option httpMethod: "FETCH" is not one of`)
	wantInvalid(t, stepdef.Action, "https://localhost/x", map[string]any{"socketTimeout": 0}, "option socketTimeout: 0 is less than 1")

	// As a sink, the https step is the action.
	p, err := newProcessor(t, stepdef.Sink, "https://localhost/x", trust)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.(stepdef.ActionProcessor); !ok {
		t.Errorf("sink processor = %T, want the https action", p)
	}
}

func TestKeystorePasswordHint(t *testing.T) {
	for _, env := range []string{"DIF_SERVER_IDENTITY_PASSWORD", "DIF_TRUSTSTORE_PASSWORD"} {
		t.Setenv(env, "") // restored after the test
		os.Unsetenv(env)
	}

	wantInvalid(t, stepdef.Source, "https://localhost/x", map[string]any{"serverIdentityFile": testIdentity},
		"server identity: "+testIdentity+": wrong password or corrupt keystore; no password was given: set the serverIdentityPassword option or the DIF_SERVER_IDENTITY_PASSWORD environment variable")
	wantInvalid(t, stepdef.Action, "https://localhost/x", map[string]any{"trustStoreFile": testTrustStore},
		"trust store: "+testTrustStore+": wrong password or corrupt keystore; no password was given: set the trustStorePassword option or the DIF_TRUSTSTORE_PASSWORD environment variable")

	// A password that was given but is wrong gets no hint.
	_, err := newProcessor(t, stepdef.Source, "https://localhost/x", map[string]any{"serverIdentityFile": testIdentity, "serverIdentityPassword": "wrong"})
	if err == nil || strings.Contains(err.Error(), "no password was given") {
		t.Errorf("wrong password: err = %v, want no hint", err)
	}
	t.Setenv("DIF_TRUSTSTORE_PASSWORD", "wrong")
	_, err = newProcessor(t, stepdef.Action, "https://localhost/x", map[string]any{"trustStoreFile": testTrustStore})
	if err == nil || strings.Contains(err.Error(), "no password was given") {
		t.Errorf("wrong password from the environment: err = %v, want no hint", err)
	}
}

// TestHTTPSSourceStopsWithIdleConnection checks that a connection that never
// sent a request (Go clients open such spare connections) does not hold up
// stopping the flow; http.Server.Shutdown alone would wait 5 seconds for it.
func TestHTTPSSourceStopsWithIdleConnection(t *testing.T) {
	addr, c := freeAddr(t), trustingClient(t)
	stop, _ := serve(t, "https://"+addr+"/in", nil, pong(nil))
	waitServing(t, c, "https://"+addr+"/in")

	conn, err := tls.Dial("tcp", addr, c.Transport.(*http.Transport).TLSClientConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	start := time.Now()
	stop()
	if d := time.Since(start); d > time.Second {
		t.Errorf("stopping took %v, want well under a second", d)
	}
}

func TestHTTPSActionMethodsWithoutBody(t *testing.T) {
	type request struct{ method, body string }
	got := make(chan request, 1)
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- request{r.Method, string(b)}
	})
	for method, wantBody := range map[string]string{"OPTIONS": "", "TRACE": "", "head": "", "DELETE": "payload", "PATCH": "payload"} {
		out, err := newHTTPSActionT(t, srv.URL+"/x", map[string]any{"httpMethod": method}).Process(context.Background(), message.New("payload"))
		if err != nil || out["http.status"] != 200 {
			t.Fatalf("%s: %v, %v", method, out, err)
		}
		if r := <-got; r.method != strings.ToUpper(method) || r.body != wantBody {
			t.Errorf("%s: server got %s with body %q, want the body %q", method, r.method, r.body, wantBody)
		}
	}
}

func TestHTTPSActionBasicAuthAndExcludedHeaders(t *testing.T) {
	got := make(chan http.Header, 1)
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) { got <- r.Header })

	m := message.New("")
	m["hello"] = "1"
	m["Goodbye"] = "2"
	m["keep"] = "3"
	m["Authorization"] = "Bearer from-the-caller" // replaced by the step's credentials
	opts := map[string]any{"authMethod": "basic", "authUsername": "tester", "authPassword": "s3cret", "excludeHeaders": "hello|goodbye"}
	if _, err := newHTTPSActionT(t, srv.URL+"/x", opts).Process(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	h := <-got
	if user, pw, ok := (&http.Request{Header: h}).BasicAuth(); !ok || user != "tester" || pw != "s3cret" {
		t.Errorf("Authorization = %q, want Basic tester:s3cret", h.Get("Authorization"))
	}
	if h.Get("Hello") != "" || h.Get("Goodbye") != "" || h.Get("Keep") != "3" {
		t.Errorf("headers = %v, want hello and goodbye left out and keep sent", h)
	}

	// Without authMethod Basic the step sends no credentials of its own.
	m = message.New("")
	if _, err := newHTTPSActionT(t, srv.URL+"/x", map[string]any{"authUsername": "tester", "authPassword": "x"}).Process(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if h := <-got; h.Get("Authorization") != "" {
		t.Errorf("Authorization = %q, want none", h.Get("Authorization"))
	}
}

func TestHTTPSActionRetries(t *testing.T) {
	var calls atomic.Int32
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if calls.Add(1) < 3 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "done "+string(b))
	})

	retry := map[string]any{"httpMethod": "POST", "retryRequests": true, "retryAttempts": 3, "retryInterval": 1}
	out, err := newHTTPSActionT(t, srv.URL+"/x", retry).Process(context.Background(), message.New("payload"))
	if err != nil || out[message.Body] != "done payload" || calls.Load() != 3 {
		t.Errorf("with retries: %v, %v after %d calls; want \"done payload\" after 3", out[message.Body], err, calls.Load())
	}

	// Without retryRequests the 503 is the answer; with too few attempts it still is.
	for _, opts := range []map[string]any{{"retryAttempts": 3}, {"retryRequests": true, "retryAttempts": 1, "retryInterval": 1}} {
		calls.Store(0)
		out, err = newHTTPSActionT(t, srv.URL+"/x", opts).Process(context.Background(), message.New(nil))
		if err != nil || out["http.status"] != 503 {
			t.Errorf("%v: %v, %v; want the 503 as the answer", opts, out, err)
		}
	}

	// A call that cannot connect is tried again, and a canceled one is not.
	dead := httptest.NewTLSServer(http.NotFoundHandler())
	url := dead.URL
	dead.Close()
	start := time.Now()
	_, err = newHTTPSActionT(t, url, map[string]any{"retryRequests": true, "retryAttempts": 2, "retryInterval": 20}).Process(context.Background(), message.New(nil))
	if err == nil || time.Since(start) < 40*time.Millisecond {
		t.Errorf("unreachable server: err = %v after %v, want an error after two waits of 20ms", err, time.Since(start))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start = time.Now()
	_, err = newHTTPSActionT(t, url, map[string]any{"retryRequests": true, "retryAttempts": 5, "retryInterval": 10000}).Process(ctx, message.New(nil))
	if err == nil || time.Since(start) > time.Second {
		t.Errorf("canceled: err = %v after %v, want an error at once", err, time.Since(start))
	}
}

func TestHTTPSActionUseErrorRouteFailsOnErrorStatus(t *testing.T) {
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "nope", http.StatusNotFound) })
	for _, on := range []bool{true, false} {
		_, err := newHTTPSActionT(t, srv.URL+"/x", map[string]any{"useErrorRoute": on}).Process(context.Background(), message.New(nil))
		if (err != nil) != on {
			t.Errorf("useErrorRoute %v: err = %v", on, err)
		}
	}
}

func TestHTTPSActionDesignerOptions(t *testing.T) {
	// The options of the designer that change nothing are accepted.
	if _, err := newProcessor(t, stepdef.Action, "https://localhost/x", map[string]any{
		"trustStoreFile": testTrustStore, "trustStorePassword": testPassword,
		"maxTotalConnections": 20, "connectionsPerRoute": "2", "connectTimeout": 180000, "socketTimeout": 180000,
		"authenticationPreemptive": true, "useCustomDateHeader": false, "sslContextParameters": "#sslContext", "mutualTls": false,
		"certificateStore": `{"name":"","data":""}`,
	}); err != nil {
		t.Errorf("designer options: %v", err)
	}
	wantInvalid(t, stepdef.Action, "https://localhost/x", map[string]any{"certificateStore": `{"name":"store.p12","data":""}`}, "option certificateStore: custom certificate stores are not supported yet")
	wantInvalid(t, stepdef.Action, "https://localhost/x", map[string]any{"certificateStore": `{"name":"","data":"abc"}`}, "option certificateStore: custom certificate stores are not supported yet")
	wantInvalid(t, stepdef.Action, "https://localhost/x", map[string]any{"certificateStore": `not-json`}, "option certificateStore: invalid JSON")
	wantInvalid(t, stepdef.Action, "https://localhost/x", map[string]any{"mutualTls": true}, "option clientIdentity: required for mutual TLS")
	wantInvalid(t, stepdef.Action, "https://localhost/x", map[string]any{"authMethod": "MutualSSL"}, "option clientIdentity: required for mutual TLS")
	wantInvalid(t, stepdef.Action, "https://localhost/x", map[string]any{"authMethod": "Basic"}, "option authUsername: required with authMethod Basic")
	wantInvalid(t, stepdef.Action, "https://localhost/x", map[string]any{"excludeHeaders": "(open"}, "option excludeHeaders:")
	wantInvalid(t, stepdef.Action, "https://localhost/x", map[string]any{"connectTimeout": 0}, "option connectTimeout: 0 is less than 1")
}

func TestHTTPSActionAddressForms(t *testing.T) {
	paths := make(chan string, 4)
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) { paths <- r.URL.RequestURI() })

	// The URI of the step, the address as the DIL writes it, and an address from the message.
	for uri, want := range map[string]string{
		srv.URL + "/a?x=1":                   "/a?x=1",
		"https:" + srv.URL + "/b":            "/b",
		"https:${header.url}":                "/from-header",
		"https:" + srv.URL + "/c?id=${body}": "/c?id=42",
	} {
		m := message.New("42")
		m["url"] = srv.URL + "/from-header"
		if _, err := newHTTPSActionT(t, uri, nil).Process(context.Background(), m); err != nil {
			t.Fatalf("%s: %v", uri, err)
		}
		if got := <-paths; got != want {
			t.Errorf("%s: server got %s, want %s", uri, got, want)
		}
	}

	// An address from the message must be an https address.
	for _, bad := range []string{"", "http://example.com/x", "nohost", "ftp://example.com"} {
		m := message.New(nil)
		m["url"] = bad
		if _, err := newHTTPSActionT(t, "https:${header.url}", nil).Process(context.Background(), m); err == nil || !strings.Contains(err.Error(), "want https://host[:port]/path") {
			t.Errorf("url %q: err = %v, want an address error", bad, err)
		}
	}
	wantInvalid(t, stepdef.Action, "https:http://example.com/x", nil, "want https://host[:port]/path")
}

// TestHTTPSActionScopedHeaders checks which headers that came in over a wire
// an https action sends in a flow with scoped headers: not those the flow
// passes on unchanged, unless forwardHeaders names them; those it set or
// changed, and Content-Type, always. In an open flow it sends them all.
func TestHTTPSActionScopedHeaders(t *testing.T) {
	got := make(chan http.Header, 1)
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) { got <- r.Header })
	action := func(scoped bool, forward string) stepdef.ActionProcessor {
		t.Helper()
		opts := map[string]any{"trustStoreFile": testTrustStore, "trustStorePassword": testPassword, "httpMethod": "POST"}
		if forward != "" {
			opts["forwardHeaders"] = forward
		}
		n := &flowdef.Node{ID: "erp", Kind: stepdef.Action, URI: srv.URL + "/orders", Options: opts}
		p, err := steps.ProcessorWithParams(n, stepdef.Params{ChannelRuntimeKey: testChannels(t), FlowRuntimeKey: &flowdef.Flow{ID: "relay", ScopedHeaders: scoped}})
		if err != nil {
			t.Fatal(err)
		}
		return p.(stepdef.ActionProcessor)
	}
	request := func() message.Message {
		m := message.Message{message.Body: "{}", "Authorization": "Bearer client", "X-Request-Id": "r1", "X-Trace-Parent": "p1",
			"Content-Type": "application/json", "X-Changed": "before", "Accept-Encoding": "br"}
		m.RecordInbound()
		m["X-Changed"] = "after"             // the flow changed it
		m["X-Tenant"] = "acme"               // the flow set it
		m["Authorization"] = "Bearer client" // set again to the same value: still the client's
		return m
	}
	for _, tc := range []struct {
		name    string
		scoped  bool
		forward string
		want    map[string]string
	}{
		{"open", false, "", map[string]string{"Authorization": "Bearer client", "X-Request-Id": "r1", "X-Trace-Parent": "p1", "X-Changed": "after", "X-Tenant": "acme", "Content-Type": "application/json", "Accept-Encoding": "gzip"}},
		{"scoped", true, "", map[string]string{"Authorization": "", "X-Request-Id": "", "X-Trace-Parent": "", "X-Changed": "after", "X-Tenant": "acme", "Content-Type": "application/json", "Accept-Encoding": "gzip"}},
		{"forward", true, "x-request-id, X-Trace-*", map[string]string{"Authorization": "", "X-Request-Id": "r1", "X-Trace-Parent": "p1", "X-Tenant": "acme"}},
		{"forward one char", true, "X-Request-I?", map[string]string{"X-Request-Id": "r1", "X-Trace-Parent": ""}},
	} {
		if _, err := action(tc.scoped, tc.forward).Process(context.Background(), request()); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		h := <-got
		for name, want := range tc.want {
			if h.Get(name) != want {
				t.Errorf("%s: %s = %q, want %q", tc.name, name, h.Get(name), want)
			}
		}
	}
	// A step that sets a credential itself sends it in a scoped flow too.
	m := request()
	n := &flowdef.Node{ID: "erp", Kind: stepdef.Action, URI: srv.URL + "/orders", Options: map[string]any{
		"trustStoreFile": testTrustStore, "trustStorePassword": testPassword, "authMethod": "Basic", "authUsername": "dif", "authPassword": "pw"}}
	p, err := steps.ProcessorWithParams(n, stepdef.Params{ChannelRuntimeKey: testChannels(t), FlowRuntimeKey: &flowdef.Flow{ScopedHeaders: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.(stepdef.ActionProcessor).Process(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if h := <-got; !strings.HasPrefix(h.Get("Authorization"), "Basic ") {
		t.Errorf("Basic authentication of the step: Authorization = %q", h.Get("Authorization"))
	}
	wantInvalid(t, stepdef.Action, srv.URL+"/x", map[string]any{"forwardHeaders": "X-A, bad name"}, "option forwardHeaders")
}

func TestHTTPSSourceBasicAuth(t *testing.T) {
	addr, c := freeAddr(t), trustingClient(t)
	seen := make(chan message.Message, 10)
	serve(t, "https://"+addr+"/auth", map[string]any{
		"authUsername": "fruit",
		"authPassword": "s3cret-password",
	}, pong(seen))
	waitServing(t, c, "https://"+addr+"/auth")

	// Missing credentials: 401 + WWW-Authenticate, no message emitted.
	req, _ := http.NewRequest(http.MethodPost, "https://"+addr+"/auth", strings.NewReader("hello"))
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Basic ") {
		t.Errorf("missing auth: status=%d WWW-Authenticate=%q, want 401 Basic", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}

	// Wrong password: 401 + WWW-Authenticate, no message emitted.
	req, _ = http.NewRequest(http.MethodPost, "https://"+addr+"/auth", strings.NewReader("hello"))
	req.SetBasicAuth("fruit", "wrong")
	resp, err = c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Basic ") {
		t.Errorf("wrong password: status=%d WWW-Authenticate=%q, want 401 Basic", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}

	// Wrong username: 401.
	req, _ = http.NewRequest(http.MethodPost, "https://"+addr+"/auth", strings.NewReader("hello"))
	req.SetBasicAuth("other", "s3cret-password")
	resp, err = c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("wrong username: status=%d, want 401", resp.StatusCode)
	}

	select {
	case m := <-seen:
		t.Fatalf("unauthenticated request emitted a message: %v", m)
	default:
	}

	// Valid credentials: 200 and message emitted.
	req, _ = http.NewRequest(http.MethodPost, "https://"+addr+"/auth", strings.NewReader("hello"))
	req.SetBasicAuth("fruit", "s3cret-password")
	resp, err = c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "pong hello" {
		t.Errorf("valid auth: status=%d body=%q, want 200 \"pong hello\"", resp.StatusCode, string(body))
	}
	if m := <-seen; m[message.Body] != "hello" {
		t.Errorf("emitted message body = %v, want hello", m[message.Body])
	}

	// authPassword without authUsername is rejected.
	wantInvalid(t, stepdef.Source, "https://localhost:9001/x", map[string]any{
		"serverIdentityFile":     testIdentity,
		"serverIdentityPassword": testPassword,
		"authPassword":           "only-pass",
	}, "option authUsername: required when authPassword is set")
}

// selfSignedCert generates an ephemeral self-signed client certificate not in any test trust store.
func selfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "untrusted-client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestHTTPSSourceMutualSSLAndSharedPort(t *testing.T) {
	addr := freeAddr(t)
	plainClient := trustingClient(t)

	// Start a plain route FIRST on addr, then register an mTLS route on the SAME addr.
	serve(t, "https://"+addr+"/plain", nil, pong(nil))
	waitServing(t, plainClient, "https://"+addr+"/plain")

	seen := make(chan message.Message, 10)
	serve(t, "https://"+addr+"/secure", map[string]any{
		"clientTrustStore":         sanitize.DummyKeystoreDataURI(),
		"clientTrustStorePassword": sanitize.DummyPassword,
	}, pong(seen))

	// Plain route on the same host:port MUST still succeed without any client cert!
	freshPlain := trustingClient(t)
	status, body, _ := call(t, freshPlain, http.MethodPost, "https://"+addr+"/plain", "open")
	if status != http.StatusOK || body != "pong open" {
		t.Fatalf("plain route alongside mTLS: status=%d body=%q, want 200 \"pong open\"", status, body)
	}

	// Missing client cert on mTLS route: 401, no message emitted.
	status, _, _ = call(t, freshPlain, http.MethodPost, "https://"+addr+"/secure", "nope")
	if status != http.StatusUnauthorized {
		t.Errorf("missing client cert: status=%d, want 401", status)
	}

	// Untrusted client cert on mTLS route: 403, no message emitted.
	pool, err := keystore.LoadTrustPool(testTrustStore, testPassword)
	if err != nil {
		t.Fatal(err)
	}
	untrustedClient := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:      pool,
				Certificates: []tls.Certificate{selfSignedCert(t)},
			},
		},
	}
	status, _, _ = call(t, untrustedClient, http.MethodPost, "https://"+addr+"/secure", "badcert")
	if status != http.StatusForbidden {
		t.Errorf("untrusted client cert: status=%d, want 403", status)
	}

	select {
	case m := <-seen:
		t.Fatalf("rejected mTLS request emitted a message: %v", m)
	default:
	}

	// Valid client cert (dummy identity matching DummyKeystoreDataURI): 200 and message emitted.
	validCert, err := keystore.DecodeIdentity(sanitize.DummyIdentityPKCS12(), sanitize.DummyPassword)
	if err != nil {
		t.Fatal(err)
	}
	mtlsClient := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:      pool,
				Certificates: []tls.Certificate{validCert},
			},
		},
	}
	status, body, _ = call(t, mtlsClient, http.MethodPost, "https://"+addr+"/secure", "secret")
	if status != http.StatusOK || body != "pong secret" {
		t.Errorf("valid client cert: status=%d body=%q, want 200 \"pong secret\"", status, body)
	}
	if m := <-seen; m[message.Body] != "secret" {
		t.Errorf("emitted message body = %v, want secret", m[message.Body])
	}

	// Invalid clientTrustStore password or data URI is rejected at build time.
	wantInvalid(t, stepdef.Source, "https://localhost:9001/x", map[string]any{
		"serverIdentityFile":       testIdentity,
		"serverIdentityPassword":   testPassword,
		"clientTrustStore":         sanitize.DummyKeystoreDataURI(),
		"clientTrustStorePassword": "wrong",
	}, "client trust store:")
	wantInvalid(t, stepdef.Source, "https://localhost:9001/x", map[string]any{
		"serverIdentityFile":     testIdentity,
		"serverIdentityPassword": testPassword,
		"clientTrustStore":       "data:application/x-pkcs12;base64,!!!not-base64!!!",
	}, "client trust store:")
}

func TestHTTPSActionMutualSSLRoundTrip(t *testing.T) {
	addr := freeAddr(t)
	serve(t, "https://"+addr+"/mtls-data", map[string]any{
		"clientTrustStore":         sanitize.DummyKeystoreDataURI(),
		"clientTrustStorePassword": sanitize.DummyPassword,
	}, pong(nil))
	serve(t, "https://"+addr+"/mtls-file", map[string]any{
		"clientTrustStore":         testTrustStore,
		"clientTrustStorePassword": testPassword,
	}, pong(nil))
	waitServing(t, trustingClient(t), "https://"+addr+"/mtls-data")

	// Round-trip 1: authMethod MutualSSL with inline data:application/x-pkcs12;base64,... URI.
	actData := newHTTPSActionT(t, "https://"+addr+"/mtls-data", map[string]any{
		"httpMethod":             "POST",
		"authMethod":             "MutualSSL",
		"clientIdentity":         sanitize.DummyKeystoreDataURI(),
		"clientIdentityPassword": sanitize.DummyPassword,
		"useErrorRoute":          true,
	})
	out, err := actData.Process(context.Background(), message.New("via-data-uri"))
	if err != nil {
		t.Fatalf("MutualSSL data URI round-trip failed: %v", err)
	}
	if out["http.status"] != http.StatusOK || out[message.Body] != "pong via-data-uri" {
		t.Errorf("data URI round-trip: status=%v body=%q", out["http.status"], out[message.Body])
	}

	// Round-trip 2: mutualTls: true with PKCS#12 file path.
	actFile := newHTTPSActionT(t, "https://"+addr+"/mtls-file", map[string]any{
		"httpMethod":             "POST",
		"mutualTls":              true,
		"clientIdentity":         testIdentity,
		"clientIdentityPassword": testPassword,
		"useErrorRoute":          true,
	})
	out, err = actFile.Process(context.Background(), message.New("via-file"))
	if err != nil {
		t.Fatalf("mutualTls file round-trip failed: %v", err)
	}
	if out["http.status"] != http.StatusOK || out[message.Body] != "pong via-file" {
		t.Errorf("file round-trip: status=%v body=%q", out["http.status"], out[message.Body])
	}

	// Mismatched client identity (testIdentity against dummy-identity truststore) -> 403.
	actMismatch := newHTTPSActionT(t, "https://"+addr+"/mtls-data", map[string]any{
		"httpMethod":             "POST",
		"authMethod":             "MutualSSL",
		"clientIdentity":         testIdentity,
		"clientIdentityPassword": testPassword,
	})
	out, err = actMismatch.Process(context.Background(), message.New("mismatch"))
	if err != nil {
		t.Fatalf("mismatched cert unexpected error: %v", err)
	}
	if out["http.status"] != http.StatusForbidden {
		t.Errorf("mismatched client cert: status=%v, want 403", out["http.status"])
	}

	// Invalid clientIdentity password or keystore without private key is rejected at build time.
	wantInvalid(t, stepdef.Action, "https://localhost/x", map[string]any{
		"trustStoreFile":         testTrustStore,
		"trustStorePassword":     testPassword,
		"authMethod":             "MutualSSL",
		"clientIdentity":         sanitize.DummyKeystoreDataURI(),
		"clientIdentityPassword": "wrong",
	}, "client identity:")
	wantInvalid(t, stepdef.Action, "https://localhost/x", map[string]any{
		"trustStoreFile":         testTrustStore,
		"trustStorePassword":     testPassword,
		"authMethod":             "MutualSSL",
		"clientIdentity":         testTrustStore,
		"clientIdentityPassword": testPassword,
	}, "holds 0 private keys")
}

// The listener table belongs to the runtime: another runtime does not see the
// routes and the identity of a listener, so it does not share it.
func TestHTTPSListenersArePerRuntime(t *testing.T) {
	cert, err := keystore.LoadIdentity(testIdentity, testPassword)
	if err != nil {
		t.Fatal(err)
	}
	mine, theirs := newHTTPSListeners(), newHTTPSListeners()
	addr := freeAddr(t)
	unregister, _, err := mine.serve(addr, testIdentity, cert, "/x", false, false, http.NotFoundHandler())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unregister(context.Background()) })

	theirs.Lock()
	shared := theirs.m[addr] != nil
	theirs.Unlock()
	if shared {
		t.Fatal("the other runtime has the listener")
	}
	// Were the table shared, this would fail for the identity or the path.
	unregisterTheirs, _, err := theirs.serve(addr, "other-identity", cert, "/x", false, false, http.NotFoundHandler())
	if err == nil {
		unregisterTheirs(context.Background()) // WSL 1 lets a second listener bind a busy port
		return
	}
	if strings.Contains(err.Error(), "already serves") || strings.Contains(err.Error(), "already served") {
		t.Errorf("other runtime: err = %v, want a bind error of its own listener", err)
	}
}
