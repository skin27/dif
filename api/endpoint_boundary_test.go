package api

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dif/keystore"
)

const (
	boundaryIdentity   = "../keystore/testdata/server-identity.p12"
	boundaryTrustStore = "../keystore/testdata/truststore.p12"
	boundaryPassword   = "changeit"
)

// erpServer is a TLS server with the test identity that records the headers
// of each request it gets.
func erpServer(t *testing.T) (*httptest.Server, chan http.Header) {
	t.Helper()
	cert, err := keystore.LoadIdentity(boundaryIdentity, boundaryPassword)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan http.Header, 10)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		got <- r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"accepted":true}`)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, got
}

func boundaryClient(t *testing.T) *http.Client {
	t.Helper()
	pool, err := keystore.LoadTrustPool(boundaryTrustStore, boundaryPassword)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
}

func freeLocalAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// relayFlow is the relay flow of the README: a rest source, a header the flow
// sets, and the ERP system called with forwardHeaders. params are the flow's
// parameters, such as headers: "scoped".
func relayFlow(addr, erp, params string) string {
	return fmt.Sprintf(`connection erp {
  type: "https"
  url: %q
  tls: {trustStoreFile: %q, trustStorePassword: %q}
}

flow relay%s {
  rest(method: "post", path: "/orders", address: %q, serverIdentityFile: %q, serverIdentityPassword: %q) as in
    -> setheader(name: "X-Tenant", language: "constant", value: "acme") as tenant
    -> https:/orders(connection: "erp", httpMethod: "POST", forwardHeaders: ["X-Request-Id"]) as erp
}
`, erp, boundaryTrustStore, boundaryPassword, params, addr, boundaryIdentity, boundaryPassword)
}

// postOrder calls the relay as a client with credentials does and returns the
// status and body of the reply.
func postOrder(t *testing.T, c *http.Client, url string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"sku":"BOOK-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer client-secret")
	req.Header.Set("Cookie", "session=client-session")
	req.Header.Set("User-Agent", "relay-test/1")
	req.Header.Set("X-Request-Id", "req-42")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

// serveRelay loads the relay flow and waits until its source answers.
func serveRelay(t *testing.T, src, url string, c *http.Client) {
	t.Helper()
	loadText(t, src)
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if resp, err := c.Get(url); err == nil {
			resp.Body.Close()
			return
		}
	}
	t.Fatalf("%s is not served", url)
}

// TestRelayHeaders checks what the ERP system gets from a client's request
// relayed through a rest source and an https action: in an open flow (the
// default) every header of the client goes on, in a scoped flow only what the
// flow set or changed, what forwardHeaders names and what describes the body.
func TestRelayHeaders(t *testing.T) {
	type row struct {
		header, value string // the value the client or the flow gave it
		open          bool   // sent in an open flow
		scoped        bool   // sent in a scoped flow
	}
	table := []row{
		{"Authorization", "Bearer client-secret", true, false},
		{"Cookie", "session=client-session", true, false},
		{"User-Agent", "relay-test/1", true, false}, // Go's own User-Agent goes instead
		{"X-Request-Id", "req-42", true, true},
		{"X-Tenant", "acme", true, true},
		{"Content-Type", "application/json", true, true},
	}
	for _, mode := range []string{"open", "scoped", "default"} {
		t.Run(mode, func(t *testing.T) {
			erp, got := erpServer(t)
			addr, c := freeLocalAddr(t), boundaryClient(t)
			params := ""
			if mode != "default" {
				params = `(headers: "` + mode + `")`
			}
			url := "https://" + addr + "/orders"
			serveRelay(t, relayFlow(addr, erp.URL, params), url, c)
			if status, body := postOrder(t, c, url); status != 200 || body != `{"accepted":true}` {
				t.Fatalf("reply = %d %q", status, body)
			}
			var h http.Header
			select {
			case h = <-got:
			case <-time.After(5 * time.Second):
				t.Fatal("the ERP system got no request")
			}
			for _, r := range table {
				want := r.open
				if mode == "scoped" {
					want = r.scoped
				}
				sent := h.Get(r.header) == r.value
				if sent != want {
					t.Errorf("%s: %s sent = %v, want %v", mode, r.header, sent, want)
				}
				t.Logf("%s: %s sent = %v", mode, r.header, sent)
			}
			if mode == "scoped" && (h.Get("Authorization") != "" || h.Get("Cookie") != "") {
				t.Errorf("scoped: credentials reached the ERP system")
			}
			if h.Get("Message-Id") == "" {
				t.Errorf("%s: the identity headers were not sent", mode)
			}
		})
	}
}

// loadProgramText loads and starts the flows of DIL text in a runtime of its own.
func loadProgramText(t *testing.T, src string) *Runtime {
	t.Helper()
	path := filepath.Join(t.TempDir(), "program.dil")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	rt, err := NewRuntime(ChannelConfig{})
	if err != nil {
		t.Fatal(err)
	}
	prog, err := rt.LoadProgram(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range prog.Flows {
		if err := f.Start(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, f := range prog.Flows {
			f.Stop()
		}
		rt.Close()
	})
	return rt
}

// relayOnce serves src, posts an order and returns the headers the ERP
// system got.
func relayOnce(t *testing.T, src func(addr, erp string) string) http.Header {
	t.Helper()
	erp, got := erpServer(t)
	addr, c := freeLocalAddr(t), boundaryClient(t)
	url := "https://" + addr + "/orders"
	loadProgramText(t, src(addr, erp.URL))
	waitURL(t, c, url)
	if status, body := postOrder(t, c, url); status != 200 {
		t.Fatalf("reply = %d %q", status, body)
	}
	for {
		select {
		case h := <-got:
			if h.Get("X-Request-Id") == "" && h.Get("Authorization") == "" && h.Get("X-Tenant") == "" {
				continue // the probe of waitURL
			}
			return h
		case <-time.After(5 * time.Second):
			t.Fatal("the ERP system got no request")
			return nil
		}
	}
}

func waitURL(t *testing.T, c *http.Client, url string) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if resp, err := c.Get(url); err == nil {
			resp.Body.Close()
			return
		}
	}
	t.Fatalf("%s is not served", url)
}

// TestIntegrationHeadersDefault checks that an integration's headers field is
// the default of its flows, and that a flow's own value wins.
func TestIntegrationHeadersDefault(t *testing.T) {
	for _, tc := range []struct {
		integration, flow string
		credentials       bool // the client's Authorization reaches the ERP system
	}{
		{`(headers: "scoped")`, "", false},
		{`(headers: "scoped")`, `(headers: "open")`, true},
		{`(headers: "open")`, `(headers: "Scoped")`, false},
		{"", "", true},
	} {
		h := relayOnce(t, func(addr, erp string) string {
			src := relayFlow(addr, erp, tc.flow)
			i := strings.Index(src, "flow relay")
			return src[:i] + "integration shop" + tc.integration + " {\n" + src[i:] + "}\n"
		})
		if got := h.Get("Authorization") != ""; got != tc.credentials {
			t.Errorf("integration%s flow%s: Authorization sent = %v, want %v", tc.integration, tc.flow, got, tc.credentials)
		}
	}
}

// TestInboundScopeCrossesChannels checks that the headers a wire source took
// in stay inbound when the message goes to another flow through a channel: a
// scoped flow there does not send them on either.
func TestInboundScopeCrossesChannels(t *testing.T) {
	h := relayOnce(t, func(addr, erp string) string {
		return fmt.Sprintf(`connection erp {
  type: "https"
  url: %q
  tls: {trustStoreFile: %q, trustStorePassword: %q}
}

flow front {
  rest(method: "post", path: "/orders", address: %q, serverIdentityFile: %q, serverIdentityPassword: %q) as in
    -> flowlink(targetFlowId: "back", exchangePattern: "InOut") as to-back
}

flow back(headers: "scoped") {
  flowlink as from-front
    -> setheader(name: "X-Tenant", language: "constant", value: "acme") as tenant
    -> https:/orders(connection: "erp", httpMethod: "POST", forwardHeaders: "x-request-*") as erp
}
`, erp, boundaryTrustStore, boundaryPassword, addr, boundaryIdentity, boundaryPassword)
	})
	for name, want := range map[string]string{"Authorization": "", "Cookie": "", "X-Request-Id": "req-42", "X-Tenant": "acme", "Content-Type": "application/json"} {
		if got := h.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

// TestRelayErrorDetail checks the reply to a request whose flow fails: 500
// with the id of the message by default, the error's text with exposeErrors.
// The error registry has the full error either way.
func TestRelayErrorDetail(t *testing.T) {
	for _, expose := range []bool{false, true} {
		addr, c := freeLocalAddr(t), boundaryClient(t)
		url := "https://" + addr + "/orders"
		rt := loadProgramText(t, fmt.Sprintf(`flow failing {
  rest(method: "post", path: "/orders", address: %q, serverIdentityFile: %q, serverIdentityPassword: %q, exposeErrors: %v) as in
    -> simplevalidator(expression: "${body} contains 'internal-db-7'") as check
}
`, addr, boundaryIdentity, boundaryPassword, expose))
		waitURL(t, c, url)
		status, body := postOrder(t, c, url)
		if status != 500 {
			t.Fatalf("exposeErrors %v: status %d, want 500", expose, status)
		}
		detailed := strings.Contains(body, "check")
		if detailed != expose {
			t.Errorf("exposeErrors %v: body %q", expose, body)
		}
		if !expose && !strings.HasPrefix(body, "internal error (Message-Id ") {
			t.Errorf("generic body %q, want the Message-Id to quote", body)
		}
		recs := recorded(t, rt, 1) // the probe (GET) gets 405 and never reaches the flow
		last := recs[0]
		if !strings.Contains(last.Error, "check") && !strings.Contains(last.Error, "internal-db-7") {
			t.Errorf("error registry: %+v, want the full error", last)
		}
		if !expose && !strings.Contains(body, last.MessageID) {
			t.Errorf("body %q does not quote the message id %s of the registry (%+v)", body, last.MessageID, recs)
		}
	}
}

func relayDiagnostics(t *testing.T, src string) []Diagnostic {
	t.Helper()
	path := filepath.Join(t.TempDir(), "relay.dil")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := PrepareProgram(context.Background(), []ProgramSource{{Name: "relay.dil", Path: path}}, ProgramLimits{})
	if err != nil {
		t.Fatal(err)
	}
	return p.Info().Diagnostics
}

// TestHeaderLeakDiagnostic checks the header-leak warning: on the open relay,
// at the https step with a hint, and neither on the scoped relay nor on one
// with a removeheaders step.
func TestHeaderLeakDiagnostic(t *testing.T) {
	const addr, erp = "127.0.0.1:9443", "https://erp.example"
	leaks := func(ds []Diagnostic) []Diagnostic {
		var out []Diagnostic
		for _, d := range ds {
			if d.Code == "header-leak" {
				out = append(out, d)
			}
		}
		return out
	}
	open := leaks(relayDiagnostics(t, relayFlow(addr, erp, "")))
	if len(open) != 1 {
		t.Fatalf("open relay: %v, want one header-leak", open)
	}
	d := open[0]
	if d.Severity != SeverityWarning || d.Step != "erp" || d.Line != 10 || d.Col != 8 || d.Hint == "" ||
		!strings.Contains(d.Message, "source in") || !strings.Contains(d.Message, "Authorization") {
		t.Errorf("open relay: %+v", d)
	}
	if strings.Contains(d.Message+d.Hint, erp) {
		t.Errorf("the diagnostic shows a value: %+v", d)
	}
	if got := leaks(relayDiagnostics(t, relayFlow(addr, erp, `(headers: "scoped")`))); len(got) != 0 {
		t.Errorf("scoped relay: %v", got)
	}
	removed := strings.Replace(relayFlow(addr, erp, ""), "-> https:", `-> removeheaders(pattern: "Authorization|Cookie") -> https:`, 1)
	if got := leaks(relayDiagnostics(t, removed)); len(got) != 0 {
		t.Errorf("relay with removeheaders: %v", got)
	}
	if _, ok := ExplainDiagnostic("header-leak"); !ok {
		t.Error("dif explain header-leak has no text")
	}
}

// TestHeadersOptionValidation checks that a headers value other than open or
// scoped is an error at the flow's parameter, or at the integration's field
// it comes from, which never shows the value.
func TestHeadersOptionValidation(t *testing.T) {
	for _, tc := range []struct {
		src       string
		line, col int
	}{
		{"flow f(headers: \"closed\") {\n  message -> passthrough\n}\n", 1, 8},
		{"integration i(headers: \"closed\") {\n  flow f {\n    message -> passthrough\n  }\n}\n", 1, 15},
		{"integration i(headers: \"scoped\") {\n  flow f(headers: 1) {\n    message -> passthrough\n  }\n}\n", 2, 10},
	} {
		path := filepath.Join(t.TempDir(), "f.dil")
		if err := os.WriteFile(path, []byte(tc.src), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := PrepareProgram(context.Background(), []ProgramSource{{Name: "f.dil", Path: path}}, ProgramLimits{})
		ds := ErrorDiagnostics(err)
		if len(ds) != 1 {
			t.Fatalf("%q: err = %v, diagnostics %v", tc.src, err, ds)
		}
		d := ds[0]
		if d.Code != CodeOptionEnum || d.Option != "headers" || d.Line != tc.line || d.Col != tc.col || d.Severity != SeverityError {
			t.Errorf("%q: %+v", tc.src, d)
		}
		if strings.Contains(d.Message, "closed") || strings.Contains(err.Error(), "closed") {
			t.Errorf("%q: the value is shown: %v", tc.src, err)
		}
	}
}
