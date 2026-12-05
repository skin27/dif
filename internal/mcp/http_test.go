package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// testToken is a bearer token of exactly the minimum length.
const testToken = "0123456789abcdef0123456789abcdef"

func newTestHTTPHandler(t *testing.T, s *Server, mutate func(*HTTPConfig)) http.Handler {
	t.Helper()
	// Parallel subtests share one handler: a cap they cannot reach.
	cfg := HTTPConfig{Token: testToken, MaxBodyBytes: 1 << 20, MaxConcurrent: 1024, AllowedOrigins: []string{"https://app.example"}}
	if mutate != nil {
		mutate(&cfg)
	}
	h, err := NewHTTPHandler(s, cfg)
	if err != nil {
		t.Fatalf("NewHTTPHandler: %v", err)
	}
	return h
}

// rpcMessage encodes a JSON-RPC message; a nil id makes a notification.
func rpcMessage(t *testing.T, id any, method string, params any) []byte {
	t.Helper()
	msg := map[string]any{"jsonrpc": JSONRPCVersion, "method": method}
	if id != nil {
		msg["id"] = id
	}
	if params != nil {
		msg["params"] = params
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// postRequest builds an authenticated JSON POST, then applies mutate.
func postRequest(body io.Reader, mutate func(*http.Request)) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/mcp", body)
	r.Header.Set("Authorization", "Bearer "+testToken)
	r.Header.Set("Content-Type", "application/json")
	if mutate != nil {
		mutate(r)
	}
	return r
}

// statelessHeaders sets the headers a 2026-07-28 client sends.
func statelessHeaders(method, name string) func(*http.Request) {
	return func(r *http.Request) {
		r.Header.Set("MCP-Protocol-Version", StatelessProtocolVersion)
		r.Header.Set("Mcp-Method", method)
		if name != "" {
			r.Header.Set("Mcp-Name", name)
		}
	}
}

func serveHTTP(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// wireResponse is a JSON-RPC response as a client decodes it.
type wireResponse struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
}

func decodeWire(t *testing.T, rec *httptest.ResponseRecorder) wireResponse {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json; body %s", ct, rec.Body)
	}
	var resp wireResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	return resp
}

// poisonBody fails the test when the handler reads it.
type poisonBody struct{ t *testing.T }

func (p poisonBody) Read([]byte) (int, error) {
	p.t.Error("the body was read")
	return 0, io.EOF
}

func TestHTTPRefusalsBeforeTheBody(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	stopped := newTestHTTPHandler(t, s, func(c *HTTPConfig) { c.Stopping = func() bool { return true } })
	running := newTestHTTPHandler(t, s, func(c *HTTPConfig) { c.Stopping = func() bool { return false } })
	setHeader := func(k, v string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set(k, v) }
	}
	tests := []struct {
		name       string
		handler    http.Handler
		mutate     func(*http.Request)
		wantStatus int
		wantHeader [2]string
	}{
		{"stopping, before any other check", stopped, func(r *http.Request) {
			r.Method = http.MethodGet
			r.Header.Del("Authorization")
		}, http.StatusServiceUnavailable, [2]string{}},
		{"GET", running, func(r *http.Request) { r.Method = http.MethodGet }, http.StatusMethodNotAllowed, [2]string{"Allow", "POST"}},
		{"DELETE with a session id", running, func(r *http.Request) {
			r.Method = http.MethodDelete
			r.Header.Set("Mcp-Session-Id", "abc")
		}, http.StatusMethodNotAllowed, [2]string{"Allow", "POST"}},
		{"method before origin", running, func(r *http.Request) {
			r.Method = http.MethodPut
			r.Header.Set("Origin", "https://evil.example")
		}, http.StatusMethodNotAllowed, [2]string{"Allow", "POST"}},
		{"disallowed origin", running, setHeader("Origin", "https://evil.example"), http.StatusForbidden, [2]string{}},
		{"origin before authentication", running, func(r *http.Request) {
			r.Header.Set("Origin", "null")
			r.Header.Del("Authorization")
		}, http.StatusForbidden, [2]string{}},
		{"allowed origin, other port", running, setHeader("Origin", "https://app.example:8443"), http.StatusForbidden, [2]string{}},
		{"missing credential", running, func(r *http.Request) { r.Header.Del("Authorization") }, http.StatusUnauthorized, [2]string{"WWW-Authenticate", "Bearer"}},
		{"basic credential", running, setHeader("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("u:"+testToken))), http.StatusUnauthorized, [2]string{"WWW-Authenticate", "Bearer"}},
		{"token too short", running, setHeader("Authorization", "Bearer "+testToken[:31]), http.StatusUnauthorized, [2]string{"WWW-Authenticate", "Bearer"}},
		{"token too long", running, setHeader("Authorization", "Bearer "+testToken+"0"), http.StatusUnauthorized, [2]string{"WWW-Authenticate", "Bearer"}},
		{"wrong token", running, setHeader("Authorization", "Bearer "+strings.Repeat("x", len(testToken))), http.StatusUnauthorized, [2]string{"WWW-Authenticate", "Bearer"}},
		{"bare token", running, setHeader("Authorization", testToken), http.StatusUnauthorized, [2]string{"WWW-Authenticate", "Bearer"}},
		{"two credentials", running, func(r *http.Request) { r.Header.Add("Authorization", "Bearer "+testToken) }, http.StatusUnauthorized, [2]string{"WWW-Authenticate", "Bearer"}},
		{"no content type", running, func(r *http.Request) { r.Header.Del("Content-Type") }, http.StatusUnsupportedMediaType, [2]string{}},
		{"text/plain", running, setHeader("Content-Type", "text/plain"), http.StatusUnsupportedMediaType, [2]string{}},
		{"json in latin-1", running, setHeader("Content-Type", "application/json; charset=iso-8859-1"), http.StatusUnsupportedMediaType, [2]string{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := serveHTTP(tc.handler, postRequest(poisonBody{t}, tc.mutate))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.wantStatus, rec.Body)
			}
			if k := tc.wantHeader[0]; k != "" && rec.Header().Get(k) != tc.wantHeader[1] {
				t.Errorf("%s = %q, want %q", k, rec.Header().Get(k), tc.wantHeader[1])
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
			if body := rec.Body.String(); strings.Contains(body, testToken) {
				t.Errorf("the refusal quotes the token: %s", body)
			}
		})
	}
}

func TestHTTPAccepted(t *testing.T) {
	t.Parallel()
	h := newTestHTTPHandler(t, newTestServer(t), nil)
	tests := []struct {
		name   string
		mutate func(*http.Request)
	}{
		{"no origin", nil},
		{"allowed origin", func(r *http.Request) { r.Header.Set("Origin", "https://app.example") }},
		{"allowed origin in capitals", func(r *http.Request) { r.Header.Set("Origin", "HTTPS://APP.EXAMPLE") }},
		{"bearer in lower case", func(r *http.Request) { r.Header.Set("Authorization", "bearer "+testToken) }},
		{"json in utf-8", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; charset=utf-8") }},
		{"incoming session id", func(r *http.Request) { r.Header.Set("Mcp-Session-Id", "abc") }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := bytes.NewReader(rpcMessage(t, 1, methodToolsList, nil))
			rec := serveHTTP(h, postRequest(body, tc.mutate))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
			}
			if resp := decodeWire(t, rec); resp.Error != nil || string(resp.ID) != "1" {
				t.Errorf("response %s", rec.Body)
			}
			if rec.Header().Get("Mcp-Session-Id") != "" || rec.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("headers %v", rec.Header())
			}
		})
	}
}

func TestHTTPBodyErrors(t *testing.T) {
	t.Parallel()
	h := newTestHTTPHandler(t, newTestServer(t), func(c *HTTPConfig) { c.MaxBodyBytes = 256 })
	tests := []struct {
		name       string
		body       string
		wantStatus int
		wantCode   int // 0: no JSON-RPC body
		wantID     string
	}{
		{"oversized", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"pad":"` + strings.Repeat("x", 300) + `"}}`, http.StatusRequestEntityTooLarge, 0, ""},
		{"empty", "", http.StatusBadRequest, CodeParseError, "null"},
		{"blank", " \n ", http.StatusBadRequest, CodeParseError, "null"},
		{"invalid JSON", `{"jsonrpc":"2.0","id":1,`, http.StatusBadRequest, CodeParseError, "null"},
		{"trailing data", `{"jsonrpc":"2.0","id":1,"method":"ping"} {}`, http.StatusBadRequest, CodeParseError, "null"},
		{"batch", `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, http.StatusBadRequest, CodeInvalidRequest, "null"},
		{"not an object", `"ping"`, http.StatusBadRequest, CodeInvalidRequest, "null"},
		{"method not a string", `{"jsonrpc":"2.0","id":1,"method":7}`, http.StatusBadRequest, CodeInvalidRequest, "null"},
		{"a response", `{"jsonrpc":"2.0","id":4,"result":{}}`, http.StatusBadRequest, CodeInvalidRequest, "4"},
		{"notification of JSON-RPC 1.0", `{"jsonrpc":"1.0","method":"notifications/initialized"}`, http.StatusBadRequest, CodeInvalidRequest, "null"},
		{"request of JSON-RPC 1.0", `{"jsonrpc":"1.0","id":"a","method":"tools/list"}`, http.StatusBadRequest, CodeInvalidRequest, `"a"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := serveHTTP(h, postRequest(strings.NewReader(tc.body), nil))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.wantStatus, rec.Body)
			}
			if tc.wantCode == 0 {
				return
			}
			resp := decodeWire(t, rec)
			if resp.Error == nil || resp.Error.Code != tc.wantCode || string(resp.ID) != tc.wantID {
				t.Errorf("response %s, want code %d and id %s", rec.Body, tc.wantCode, tc.wantID)
			}
		})
	}
}

func TestHTTPStatusMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		code                 int
		stateless, handshake int
	}{
		{CodeParseError, 400, 400},
		{CodeInvalidRequest, 400, 400},
		{CodeHeaderMismatch, 400, 400},
		{CodeMissingRequiredClientCapability, 400, 400},
		{CodeUnsupportedProtocolVersion, 400, 400},
		{CodeMethodNotFound, 404, 200},
		{CodeInvalidParams, 400, 200},
		{CodeInternalError, 500, 200},
		{CodeResourceNotFound, 200, 200},
		{-1, 200, 200},
	}
	for _, tc := range tests {
		if got := httpStatus(eraStateless, tc.code); got != tc.stateless {
			t.Errorf("stateless %d: status %d, want %d", tc.code, got, tc.stateless)
		}
		if got := httpStatus(eraHandshake, tc.code); got != tc.handshake {
			t.Errorf("handshake %d: status %d, want %d", tc.code, got, tc.handshake)
		}
	}
}

func TestNewHTTPHandlerRefuses(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	rooted, err := New(Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	good := func() HTTPConfig { return HTTPConfig{Token: testToken, MaxBodyBytes: 1024} }
	tests := []struct {
		name   string
		server *Server
		mutate func(*HTTPConfig)
		want   string
	}{
		{"nil server", nil, func(*HTTPConfig) {}, "nil server"},
		{"server with a root", rooted, func(*HTTPConfig) {}, "inline sources only"},
		{"empty token", s, func(c *HTTPConfig) { c.Token = "" }, "at least 32 bytes"},
		{"short token", s, func(c *HTTPConfig) { c.Token = testToken[:31] }, "at least 32 bytes"},
		{"token with a space", s, func(c *HTTPConfig) { c.Token = testToken + " x" }, "visible ASCII"},
		{"zero body cap", s, func(c *HTTPConfig) { c.MaxBodyBytes = 0 }, "max body bytes"},
		{"negative body cap", s, func(c *HTTPConfig) { c.MaxBodyBytes = -1 }, "max body bytes"},
		{"negative concurrency", s, func(c *HTTPConfig) { c.MaxConcurrent = -1 }, "must not be negative"},
		{"origin with a path", s, func(c *HTTPConfig) { c.AllowedOrigins = []string{"https://app.example/"} }, "allowed origin"},
		{"origin without a scheme", s, func(c *HTTPConfig) { c.AllowedOrigins = []string{"app.example"} }, "allowed origin"},
		{"origin of another scheme", s, func(c *HTTPConfig) { c.AllowedOrigins = []string{"ftp://app.example"} }, "allowed origin"},
		{"origin wildcard", s, func(c *HTTPConfig) { c.AllowedOrigins = []string{"*"} }, "allowed origin"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := good()
			tc.mutate(&cfg)
			h, err := NewHTTPHandler(tc.server, cfg)
			if err == nil || h != nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("NewHTTPHandler = %v, %v; want an error with %q", h, err, tc.want)
			}
			if strings.Contains(err.Error(), testToken[:31]) {
				t.Errorf("the error quotes the token: %v", err)
			}
		})
	}
	h, err := NewHTTPHandler(s, good())
	if err != nil {
		t.Fatalf("NewHTTPHandler(good) = %v", err)
	}
	if got := cap(h.(*httpHandler).slots); got != DefaultHTTPMaxConcurrent {
		t.Errorf("default concurrency cap %d, want %d", got, DefaultHTTPMaxConcurrent)
	}
}

func TestHTTPStateless(t *testing.T) {
	t.Parallel()
	h := newTestHTTPHandler(t, newTestServer(t), nil)
	meta := statelessMeta()
	call := func(name string, args any) map[string]any {
		return withMeta(map[string]any{"name": name, "arguments": args}, meta)
	}
	read := withMeta(map[string]any{"uri": uriLanguageDIL}, meta)
	unknownMeta := statelessMeta()
	unknownMeta[metaProtocolVersion] = "1999-01-01"
	noCaps := statelessMeta()
	delete(noCaps, metaClientCapabilities)
	b64 := func(s string) string {
		return base64Prefix + base64.StdEncoding.EncodeToString([]byte(s)) + base64Suffix
	}
	set := func(k, v string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set(k, v) }
	}
	del := func(k string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Del(k) }
	}

	tests := []struct {
		name       string
		method     string
		params     any
		headerName string              // Mcp-Name sent with the stateless headers
		mutate     func(*http.Request) // applied after them
		wantStatus int                 // HTTP status
		wantCode   int                 // 0: a result
		check      func(*testing.T, wireResponse)
	}{
		{name: "discover", method: methodDiscover, params: map[string]any{"_meta": meta}, wantStatus: 200},
		{name: "tools/list", method: methodToolsList, params: map[string]any{"_meta": meta}, wantStatus: 200},
		{name: "tools/call ok", method: methodToolsCall, params: call("dif_explain", map[string]any{}), headerName: "dif_explain", wantStatus: 200,
			check: wantToolError(false)},
		{name: "tools/call tool error", method: methodToolsCall, params: call("dif_explain", map[string]any{"code": "nope"}), headerName: "dif_explain", wantStatus: 200,
			check: wantToolError(true)},
		{name: "tools/call unknown tool", method: methodToolsCall, params: call("no_such_tool", nil), headerName: "no_such_tool", wantStatus: 400, wantCode: CodeInvalidParams},
		{name: "resources/read", method: methodResourcesRead, params: read, headerName: uriLanguageDIL, wantStatus: 200},
		{name: "resources/read unknown", method: methodResourcesRead, params: withMeta(map[string]any{"uri": "dif://nope"}, meta), headerName: "dif://nope", wantStatus: 400, wantCode: CodeInvalidParams},
		{name: "base64 Mcp-Name", method: methodToolsCall, params: call("dif_explain", nil), mutate: set("Mcp-Name", b64("dif_explain")), wantStatus: 200},
		{name: "base64 Mcp-Name of a URI", method: methodResourcesRead, params: read, mutate: set("Mcp-Name", b64(uriLanguageDIL)), wantStatus: 200},
		{name: "unknown method", method: "does/not/exist", params: map[string]any{"_meta": meta}, wantStatus: 404, wantCode: CodeMethodNotFound},
		{name: "ping is gone", method: methodPing, params: map[string]any{"_meta": meta}, wantStatus: 404, wantCode: CodeMethodNotFound},
		{name: "prompts/get needs Mcp-Name", method: "prompts/get", params: withMeta(map[string]any{"name": "p"}, meta), wantStatus: 400, wantCode: CodeHeaderMismatch},
		{name: "prompts/get is unknown", method: "prompts/get", params: withMeta(map[string]any{"name": "p"}, meta), headerName: "p", wantStatus: 404, wantCode: CodeMethodNotFound},

		{name: "missing MCP-Protocol-Version", method: methodToolsList, params: map[string]any{"_meta": meta}, mutate: del("MCP-Protocol-Version"), wantStatus: 400, wantCode: CodeHeaderMismatch},
		{name: "missing Mcp-Method", method: methodToolsList, params: map[string]any{"_meta": meta}, mutate: del("Mcp-Method"), wantStatus: 400, wantCode: CodeHeaderMismatch},
		{name: "missing Mcp-Name on tools/call", method: methodToolsCall, params: call("dif_explain", nil), wantStatus: 400, wantCode: CodeHeaderMismatch},
		{name: "missing Mcp-Name on resources/read", method: methodResourcesRead, params: read, wantStatus: 400, wantCode: CodeHeaderMismatch},
		{name: "MCP-Protocol-Version differs from _meta", method: methodToolsList, params: map[string]any{"_meta": meta}, mutate: set("MCP-Protocol-Version", "2025-06-18"), wantStatus: 400, wantCode: CodeHeaderMismatch},
		{name: "Mcp-Method differs", method: methodToolsList, params: map[string]any{"_meta": meta}, mutate: set("Mcp-Method", methodResourcesList), wantStatus: 400, wantCode: CodeHeaderMismatch},
		{name: "Mcp-Method differs in case", method: methodToolsList, params: map[string]any{"_meta": meta}, mutate: set("Mcp-Method", "Tools/List"), wantStatus: 400, wantCode: CodeHeaderMismatch},
		{name: "Mcp-Name differs", method: methodToolsCall, params: call("dif_explain", nil), headerName: "dif_validate", wantStatus: 400, wantCode: CodeHeaderMismatch},
		{name: "Mcp-Name differs from the URI", method: methodResourcesRead, params: read, headerName: "dif://catalog/core", wantStatus: 400, wantCode: CodeHeaderMismatch},
		{name: "base64 Mcp-Name differs", method: methodToolsCall, params: call("dif_explain", nil), mutate: set("Mcp-Name", b64("dif_validate")), wantStatus: 400, wantCode: CodeHeaderMismatch},
		{name: "malformed base64 Mcp-Name", method: methodToolsCall, params: call("dif_explain", nil), mutate: set("Mcp-Name", base64Prefix+"!!!"+base64Suffix), wantStatus: 400, wantCode: CodeHeaderMismatch},
		{name: "unencoded non-ASCII Mcp-Name", method: methodToolsCall, params: call("dif_é", nil), mutate: set("Mcp-Name", "dif_é"), wantStatus: 400, wantCode: CodeHeaderMismatch},
		{name: "repeated Mcp-Method", method: methodToolsList, params: map[string]any{"_meta": meta}, mutate: func(r *http.Request) { r.Header.Add("Mcp-Method", methodToolsList) }, wantStatus: 400, wantCode: CodeHeaderMismatch},
		{name: "missing _meta capabilities", method: methodToolsList, params: map[string]any{"_meta": noCaps}, wantStatus: 400, wantCode: CodeInvalidParams},
		{name: "header without _meta", method: methodToolsList, params: nil, wantStatus: 400, wantCode: CodeInvalidParams},
		{name: "unsupported version", method: methodToolsList, params: map[string]any{"_meta": unknownMeta}, mutate: set("MCP-Protocol-Version", "1999-01-01"), wantStatus: 400, wantCode: CodeUnsupportedProtocolVersion,
			check: wantUnsupported("1999-01-01")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := bytes.NewReader(rpcMessage(t, 7, tc.method, tc.params))
			r := postRequest(body, statelessHeaders(tc.method, tc.headerName))
			if tc.mutate != nil {
				tc.mutate(r)
			}
			rec := serveHTTP(h, r)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.wantStatus, rec.Body)
			}
			resp := decodeWire(t, rec)
			if string(resp.ID) != "7" {
				t.Errorf("id = %s, want 7", resp.ID)
			}
			switch {
			case tc.wantCode == 0 && resp.Error != nil:
				t.Fatalf("error %+v", resp.Error)
			case tc.wantCode == 0 && !strings.Contains(string(resp.Result), `"resultType":"complete"`):
				t.Errorf("result %s lacks resultType complete", resp.Result)
			case tc.wantCode != 0 && (resp.Error == nil || resp.Error.Code != tc.wantCode):
				t.Fatalf("response %s, want code %d", rec.Body, tc.wantCode)
			}
			if tc.check != nil {
				tc.check(t, resp)
			}
		})
	}
}

func wantToolError(want bool) func(*testing.T, wireResponse) {
	return func(t *testing.T, resp wireResponse) {
		t.Helper()
		var res ToolCallResult
		if err := json.Unmarshal(resp.Result, &res); err != nil {
			t.Fatal(err)
		}
		if res.IsError != want || len(res.Content) == 0 {
			t.Errorf("isError = %v, want %v: %s", res.IsError, want, resp.Result)
		}
	}
}

func wantUnsupported(requested string) func(*testing.T, wireResponse) {
	return func(t *testing.T, resp wireResponse) {
		t.Helper()
		var data UnsupportedVersionData
		if err := json.Unmarshal(resp.Error.Data, &data); err != nil {
			t.Fatalf("data %s: %v", resp.Error.Data, err)
		}
		if data.Requested != requested || !slices.Equal(data.Supported, SupportedProtocolVersions()) {
			t.Errorf("data = %+v", data)
		}
	}
}

// TestHTTPHandshakeClient plays a client of each handshake revision: it
// initializes, confirms, then lists and calls tools with and without the
// version header, sending none of the stateless headers.
func TestHTTPHandshakeClient(t *testing.T) {
	t.Parallel()
	h := newTestHTTPHandler(t, newTestServer(t), nil)
	for _, version := range []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			send := func(body []byte, versionHeader string) *httptest.ResponseRecorder {
				t.Helper()
				rec := serveHTTP(h, postRequest(bytes.NewReader(body), func(r *http.Request) {
					r.Header.Set("Accept", "application/json, text/event-stream")
					r.Header.Set("Mcp-Session-Id", "client-made-up")
					if versionHeader != "" {
						r.Header.Set("MCP-Protocol-Version", versionHeader)
					}
				}))
				if sid := rec.Header().Get("Mcp-Session-Id"); sid != "" {
					t.Errorf("response carries Mcp-Session-Id %q", sid)
				}
				return rec
			}

			rec := send(rpcMessage(t, 1, methodInitialize, map[string]any{
				"protocolVersion": version, "capabilities": map[string]any{},
				"clientInfo": map[string]any{"name": "legacy", "version": "1"},
			}), "")
			if rec.Code != http.StatusOK {
				t.Fatalf("initialize: status %d, body %s", rec.Code, rec.Body)
			}
			var init InitializeResult
			if err := json.Unmarshal(decodeWire(t, rec).Result, &init); err != nil || init.ProtocolVersion != version {
				t.Fatalf("initialize result %s (%v), want version %s", rec.Body, err, version)
			}

			rec = send(rpcMessage(t, nil, "notifications/initialized", nil), version)
			if rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
				t.Fatalf("notifications/initialized: status %d, body %q; want 202 and no body", rec.Code, rec.Body)
			}

			for _, header := range []string{version, ""} {
				rec = send(rpcMessage(t, 2, methodToolsList, nil), header)
				if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "resultType") {
					t.Fatalf("tools/list (header %q): status %d, body %.200s", header, rec.Code, rec.Body)
				}
				rec = send(rpcMessage(t, 3, methodToolsCall, map[string]any{"name": "dif_explain", "arguments": map[string]any{}}), header)
				if rec.Code != http.StatusOK {
					t.Fatalf("tools/call (header %q): status %d", header, rec.Code)
				}
				wantToolError(false)(t, decodeWire(t, rec))
			}

			// An unknown method or tool is a JSON-RPC error in a 200 response.
			rec = send(rpcMessage(t, 4, "does/not/exist", nil), version)
			if resp := decodeWire(t, rec); rec.Code != http.StatusOK || resp.Error == nil || resp.Error.Code != CodeMethodNotFound {
				t.Errorf("unknown method: status %d, body %s", rec.Code, rec.Body)
			}
			rec = send(rpcMessage(t, 5, methodToolsCall, map[string]any{"name": "no_such_tool"}), version)
			if resp := decodeWire(t, rec); rec.Code != http.StatusOK || resp.Error == nil || resp.Error.Code != CodeInvalidParams {
				t.Errorf("unknown tool: status %d, body %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestHTTPHandshakeHeaders(t *testing.T) {
	t.Parallel()
	h := newTestHTTPHandler(t, newTestServer(t), nil)
	initialize := map[string]any{"protocolVersion": "2025-06-18"}
	tests := []struct {
		name       string
		id         any
		method     string
		params     any
		headers    map[string]string
		wantStatus int
		wantCode   int
	}{
		{"initialize with an unsupported version header", 1, methodInitialize, initialize, map[string]string{"MCP-Protocol-Version": "1999-01-01"}, 400, CodeUnsupportedProtocolVersion},
		{"request with an unsupported version header", 1, methodToolsList, nil, map[string]string{"MCP-Protocol-Version": "1999-01-01"}, 400, CodeUnsupportedProtocolVersion},
		{"notification with an unsupported version header", nil, "notifications/initialized", nil, map[string]string{"MCP-Protocol-Version": "1999-01-01"}, 400, CodeUnsupportedProtocolVersion},
		{"Mcp-Method that differs", 1, methodToolsList, nil, map[string]string{"Mcp-Method": methodResourcesList}, 400, CodeHeaderMismatch},
		{"notification with an Mcp-Method that differs", nil, "notifications/initialized", nil, map[string]string{"Mcp-Method": methodToolsList}, 400, CodeHeaderMismatch},
		{"Mcp-Name that differs", 1, methodToolsCall, map[string]any{"name": "dif_explain"}, map[string]string{"Mcp-Name": "dif_validate"}, 400, CodeHeaderMismatch},
		{"Mcp-Name that matches", 1, methodToolsCall, map[string]any{"name": "dif_explain"}, map[string]string{"Mcp-Name": "dif_explain"}, 200, 0},
		{"unknown notification", nil, "notifications/whatever", nil, nil, 202, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := serveHTTP(h, postRequest(bytes.NewReader(rpcMessage(t, tc.id, tc.method, tc.params)), func(r *http.Request) {
				for k, v := range tc.headers {
					r.Header.Set(k, v)
				}
			}))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.wantStatus, rec.Body)
			}
			if tc.wantCode == 0 {
				return
			}
			if resp := decodeWire(t, rec); resp.Error == nil || resp.Error.Code != tc.wantCode {
				t.Errorf("response %s, want code %d", rec.Body, tc.wantCode)
			}
		})
	}
}
