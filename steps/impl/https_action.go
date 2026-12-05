package impl

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"dif/keystore"
	"dif/message"
	stepdef "dif/steps/definition"
)

// httpsAction calls an HTTPS endpoint with the message and replaces the body
// with the response. The message body is sent (with POST, PUT, PATCH and
// DELETE) and its string headers become HTTP headers, except those that
// excludeHeaders matches; metadata and http.* headers are never sent directly.
// In a flow with scoped headers, the headers a wire source brought in are not
// sent unless the flow changed them or forwardHeaders names them (see
// headerScope).
// Trace identity is mapped explicitly to DIF-Trace-Id. With authMethod Basic
// the credentials are sent with every request. The response sets the body,
// http.status and Content-Type. Cookies of the cookie store go along, and
// cookies the server sets are kept. Only servers whose certificate chains to
// the trust store are trusted.
//
// With retryRequests a call that cannot connect, or that the server answers
// with 503, is tried again up to retryAttempts times, retryInterval apart.
type httpsAction struct {
	url            string      // the address, unless it has ${...} parts
	dynamicURL     *expression // the address with ${...} parts, evaluated for each message; nil if url is it
	method         string
	client         *http.Client
	throwOnFailure bool
	basicAuth      bool
	user, password string
	exclude        *regexp.Regexp // names of the headers not to send; nil for none
	scope          headerScope    // which headers that came in over a wire go on
	accept         string         // the Accept header the step itself sends; "" for none
	retries        int
	retryInterval  time.Duration
	cookies        *cookieStore // of the runtime: what setcookie set and servers sent
}

// notForwarded are headers that belong to one HTTP hop, so a message carrying
// them from an https source does not pass them on.
var notForwarded = map[string]bool{
	"Accept-Encoding": true, "Connection": true, "Content-Length": true, "Host": true, "Keep-Alive": true,
	"Proxy-Authorization": true, "Proxy-Connection": true, "Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
}

func newHTTPSAction(_ string, p stepdef.Params) (stepdef.Processor, error) {
	rt, err := channelRuntime(p)
	if err != nil {
		return nil, err
	}
	a := httpsAction{
		method:         p["httpMethod"].(string),
		throwOnFailure: p["throwExceptionOnFailure"].(bool) || p["useErrorRoute"].(bool),
		retryInterval:  time.Duration(p["retryInterval"].(int)) * time.Millisecond,
		cookies:        rt.cookies,
	}
	if p["retryRequests"].(bool) {
		a.retries = p["retryAttempts"].(int)
	}
	if target := p["path"].(string); strings.Contains(target, "${") {
		x, err := compileExpressionIn(flowOf(p), "simple", target)
		if err != nil {
			return nil, fmt.Errorf("uri: %w", err)
		}
		a.dynamicURL = &x
	} else if a.url, err = httpsURL(target); err != nil {
		return nil, fmt.Errorf("uri: %w", err)
	}
	if p["mutualTls"].(bool) || p["authMethod"] == "MutualSSL" {
		if strings.TrimSpace(optString(p, "clientIdentity")) == "" {
			return nil, fmt.Errorf("option clientIdentity: required for mutual TLS")
		}
	}
	if raw := strings.TrimSpace(optString(p, "certificateStore")); raw != "" {
		var cs struct {
			Name string `json:"name"`
			Data string `json:"data"`
		}
		if err := json.Unmarshal([]byte(raw), &cs); err != nil {
			return nil, fmt.Errorf("option certificateStore: invalid JSON: %w", err)
		}
		if strings.TrimSpace(cs.Name) != "" || strings.TrimSpace(cs.Data) != "" {
			return nil, fmt.Errorf("option certificateStore: custom certificate stores are not supported yet; use trustStoreFile")
		}
	}
	if p["authMethod"] == "Basic" {
		if a.user, _ = p["authUsername"].(string); a.user == "" {
			return nil, fmt.Errorf("option authUsername: required with authMethod Basic")
		}
		a.basicAuth = true
		a.password, _ = p["authPassword"].(string)
	}
	if pattern, _ := p["excludeHeaders"].(string); pattern != "" {
		re, err := regexp.Compile("(?i)^(?:" + pattern + ")$")
		if err != nil {
			return nil, fmt.Errorf("option excludeHeaders: %w", err)
		}
		a.exclude = re
	}
	if a.scope, err = newHeaderScope(p); err != nil {
		return nil, err
	}
	if a.client, err = httpsClient(p); err != nil {
		return nil, err
	}
	return a, nil
}

// httpsURL returns the address a step names: https://host[:port]/path, either
// as the DIL writes it, https:https://host/path, or as the URI of the step
// itself gives it, https://host/path (so s is //host/path).
func httpsURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if rest, ok := strings.CutPrefix(s, "//"); ok {
		s = "https://" + rest
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", fmt.Errorf("want https://host[:port]/path")
	}
	return u.String(), nil
}

// httpsClient returns an HTTP client that trusts the trust store of the options
// trustStoreFile and trustStorePassword (the system's roots if trustStoreFile is
// empty), takes at most connectTimeout ms (if the option is there) to connect,
// and times out after socketTimeout ms.
func httpsClient(p stepdef.Params) (*http.Client, error) {
	pool, err := outboundRoots(p)
	if err != nil {
		return nil, err
	}
	var clientCerts []tls.Certificate
	if src := strings.TrimSpace(optString(p, "clientIdentity")); src != "" {
		pw, _ := p["clientIdentityPassword"].(string)
		cert, err := loadIdentitySource(src, pw)
		if err != nil {
			return nil, fmt.Errorf("client identity: %w", err)
		}
		clientCerts = []tls.Certificate{cert}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if ms, ok := p["connectTimeout"].(int); ok {
		transport.DialContext = (&net.Dialer{Timeout: time.Duration(ms) * time.Millisecond, KeepAlive: 30 * time.Second}).DialContext
	}
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, Certificates: clientCerts, MinVersion: tls.VersionTLS12}
	return &http.Client{Transport: guardedTransport{transport}, Timeout: time.Duration(p["socketTimeout"].(int)) * time.Millisecond}, nil
}

// closeIdle closes the kept-alive connections of a step's own HTTP client (from
// httpsClient): the stop hook of the steps that call out over HTTP. The client
// stays usable; the next call connects again.
func closeIdle(c *http.Client) error {
	if c != nil {
		c.CloseIdleConnections()
	}
	return nil
}

// Stop closes the idle connections of the step's client, when its flow stops.
func (a httpsAction) Stop(context.Context) error { return closeIdle(a.client) }

// guardedTransport asks the capability guard of a request's context whether
// it may connect to the request's host and port before it sends it, also for
// each redirect the client follows.
type guardedTransport struct{ http.RoundTripper }

func (t guardedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	port := req.URL.Port()
	if port == "" {
		port = "443"
		if req.URL.Scheme == "http" {
			port = "80"
		}
	}
	if err := stepdef.Permit(req.Context(), stepdef.NetConnect, net.JoinHostPort(req.URL.Hostname(), port)); err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	return t.RoundTripper.RoundTrip(req)
}

// CloseIdleConnections closes the idle connections of the transport it guards,
// which http.Client.CloseIdleConnections does not reach through a wrapper.
func (t guardedTransport) CloseIdleConnections() {
	if c, ok := t.RoundTripper.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// outboundRoots returns the certificates a step trusts for the servers it calls:
// those of the PKCS#12 trust store trustStoreFile, opened with trustStorePassword,
// or, if there is none, nil for the system's roots.
func outboundRoots(p stepdef.Params) (*x509.CertPool, error) {
	file, _ := p["trustStoreFile"].(string)
	if file == "" {
		return nil, nil
	}
	pw, given, err := trustStorePassword.get(p)
	if err != nil {
		return nil, err
	}
	pool, err := keystore.LoadTrustPool(file, pw)
	if err != nil {
		return nil, trustStorePassword.explain("trust store", err, given)
	}
	return pool, nil
}

func (a httpsAction) Process(ctx context.Context, m message.Message) (message.Message, error) {
	m.EnsureIdentity()
	var body io.Reader
	switch a.method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
	default:
		body = bytes.NewReader(bytesOf(m[message.Body]))
	}
	target := a.url
	if a.dynamicURL != nil {
		v, err := a.dynamicURL.eval(m, ctx)
		if err != nil {
			return nil, err
		}
		if target, err = httpsURL(v); err != nil {
			return nil, fmt.Errorf("url %q: %w", v, err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, a.method, target, body)
	if err != nil {
		return nil, err
	}
	for k, v := range m {
		s, ok := v.(string)
		if !ok || k == message.Body || message.IsMetadata(k) || strings.HasPrefix(k, "http.") || strings.EqualFold(k, traceIDHeader) ||
			notForwarded[http.CanonicalHeaderKey(k)] || !validHeader(k, s) || a.scope.withholds(m, k, s) {
			continue
		}
		req.Header.Set(k, s)
	}
	if a.accept != "" {
		req.Header.Set("Accept", a.accept)
	}
	writeIdentityHeaders(req.Header, m)
	a.cookies.addTo(req)
	if a.basicAuth {
		req.SetBasicAuth(a.user, a.password)
	}
	for k := range req.Header {
		if a.exclude != nil && a.exclude.MatchString(k) {
			delete(req.Header, k)
		}
	}

	resp, err := a.send(ctx, req)
	if timedOut(ctx, err) {
		return nil, fmt.Errorf("%s %s: %w", a.method, target, clientTimeout(ctx, err, a.client, "socketTimeout", false))
	}
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	a.cookies.keep(req.URL, resp.Cookies())
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBodySize))
	if timedOut(ctx, err) {
		return nil, fmt.Errorf("%s %s: %w", a.method, target, clientTimeout(ctx, err, a.client, "socketTimeout", true))
	}
	if err != nil {
		return nil, fmt.Errorf("%s %s: reading response: %w", a.method, target, err)
	}
	if a.throwOnFailure && resp.StatusCode >= 400 {
		return nil, fmt.Errorf("%s %s: %s", a.method, target, resp.Status)
	}

	m[message.Body] = string(data)
	m["http.status"] = resp.StatusCode
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		m[message.ContentType] = ct
	} else {
		delete(m, message.ContentType)
	}
	return m, nil
}

// timedOut reports whether err means that the call ran out of socketTimeout,
// not out of the caller's own deadline. The error text cannot tell: because
// guardedTransport is not a transport net/http knows, the client enforces its
// Timeout with both a context deadline and a timer of its own, and it adds
// "Client.Timeout exceeded" to the error only when the timer fires first.
func timedOut(ctx context.Context, err error) bool {
	return ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded)
}

// clientTimeout returns err as it is, unless err means that the call ran out
// of the Timeout of client c, a client from httpsClient (see timedOut). Then
// it returns one error, in the same words whichever of the client's two
// timers noticed first, that wraps context.DeadlineExceeded: no response
// within the timeout, or, when reading tells that the answer had begun and
// its body was being read, response not read within it. option names the
// option of the step that sets the timeout. A timeout is transient: the
// engine may redeliver it.
func clientTimeout(ctx context.Context, err error, c *http.Client, option string, reading bool) error {
	if !timedOut(ctx, err) {
		return err
	}
	what := "no response"
	if reading {
		what = "response not read"
	}
	return fmt.Errorf("%s within %s %v: %w", what, option, c.Timeout, context.DeadlineExceeded)
}

// send makes the call, again if retryRequests asks for it and the call cannot
// connect or the server answers 503.
func (a httpsAction) send(ctx context.Context, req *http.Request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		resp, err := a.client.Do(req)
		retry := err != nil && ctx.Err() == nil || err == nil && resp.StatusCode == http.StatusServiceUnavailable
		if !retry || attempt >= a.retries {
			return resp, err
		}
		if resp != nil {
			io.Copy(io.Discard, io.LimitReader(resp.Body, maxBodySize))
			resp.Body.Close()
		}
		select {
		case <-time.After(a.retryInterval):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			req.Body = body
		}
	}
}

// validHeader reports whether name and value can be sent as an HTTP header:
// the name is a token and the value has no line breaks.
func validHeader(name, value string) bool {
	if name == "" || strings.ContainsAny(value, "\r\n") {
		return false
	}
	for _, c := range name {
		if c <= ' ' || c >= 0x7f || strings.ContainsRune(`"(),/:;<=>?@[\]{}`, c) {
			return false
		}
	}
	return true
}
