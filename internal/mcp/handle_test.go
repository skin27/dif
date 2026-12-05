package mcp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// statelessMeta is the _meta of a request in the stateless revision.
func statelessMeta() map[string]any {
	return map[string]any{
		metaProtocolVersion:    StatelessProtocolVersion,
		metaClientCapabilities: map[string]any{},
		"io.modelcontextprotocol/clientInfo": map[string]any{
			"name": "test-client", "version": "0.1",
		},
	}
}

// withMeta returns params with _meta set to meta.
func withMeta(params map[string]any, meta map[string]any) map[string]any {
	out := map[string]any{"_meta": meta}
	for k, v := range params {
		out[k] = v
	}
	return out
}

func newTestServer(t *testing.T) *Server {
	t.Helper()
	s, err := New(Config{Version: "9.9.9"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

// handle sends one request with id 1 straight to Handle.
func handle(t *testing.T, s *Server, info RequestInfo, method string, params any) Response {
	t.Helper()
	req := &Request{JSONRPC: JSONRPCVersion, ID: json.RawMessage("1"), Method: method}
	if params != nil {
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatalf("marshal params: %v", err)
		}
		req.Params = raw
	}
	resp, reply := s.Handle(context.Background(), req, info)
	if !reply {
		t.Fatalf("%s: no response to a request", method)
	}
	if string(resp.ID) != "1" || resp.JSONRPC != JSONRPCVersion {
		t.Fatalf("%s: response id %s jsonrpc %q", method, resp.ID, resp.JSONRPC)
	}
	return resp
}

// resultAs re-decodes the result of resp as T, as a client would see it.
func resultAs[T any](t *testing.T, resp Response) T {
	t.Helper()
	if resp.Error != nil {
		t.Fatalf("unexpected error %d: %s", resp.Error.Code, resp.Error.Message)
	}
	raw, err := json.Marshal(resp.Result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("unmarshal result %s: %v", raw, err)
	}
	return v
}

func TestDiscover(t *testing.T) {
	s := newTestServer(t)
	res := resultAs[DiscoverResult](t, handle(t, s, RequestInfo{}, methodDiscover, map[string]any{"_meta": statelessMeta()}))
	if res.ResultType != "complete" {
		t.Errorf("resultType = %q, want complete", res.ResultType)
	}
	want := []string{"2026-07-28", "2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}
	if !slices.Equal(res.SupportedVersions, want) {
		t.Errorf("supportedVersions = %v, want %v", res.SupportedVersions, want)
	}
	if res.Capabilities.Tools == nil || res.Capabilities.Resources == nil {
		t.Errorf("capabilities = %+v, want tools and resources", res.Capabilities)
	}
	if res.Instructions == "" {
		t.Error("instructions are empty")
	}
	if res.TTLMs == nil || *res.TTLMs <= 0 || res.CacheScope != "public" {
		t.Errorf("cache hints = %v %q, want a positive ttlMs and public", res.TTLMs, res.CacheScope)
	}
	if res.Meta == nil || res.Meta.ServerInfo == nil || *res.Meta.ServerInfo != (Implementation{Name: "dif", Version: "9.9.9"}) {
		t.Errorf("_meta = %+v, want serverInfo dif 9.9.9", res.Meta)
	}
}

func TestEraPerRequest(t *testing.T) {
	s := newTestServer(t)
	noCaps := statelessMeta()
	delete(noCaps, metaClientCapabilities)
	noVersion := statelessMeta()
	delete(noVersion, metaProtocolVersion)
	unknown := statelessMeta()
	unknown[metaProtocolVersion] = "1999-01-01"
	handshakeMeta := map[string]any{metaProtocolVersion: "2025-06-18"}

	const stateless, handshake = "complete", ""
	tests := []struct {
		name           string
		method         string
		params         any
		info           RequestInfo
		wantCode       int    // 0: a result
		wantResultType string // of a result
	}{
		{"stateless tools/list", methodToolsList, map[string]any{"_meta": statelessMeta()}, RequestInfo{}, 0, stateless},
		{"stateless resources/list", methodResourcesList, map[string]any{"_meta": statelessMeta()}, RequestInfo{}, 0, stateless},
		{"stateless templates", methodResourceTemplatesList, map[string]any{"_meta": statelessMeta()}, RequestInfo{}, 0, stateless},
		{"stateless resources/read", methodResourcesRead, withMeta(map[string]any{"uri": uriLanguageDIL}, statelessMeta()), RequestInfo{}, 0, stateless},
		{"no _meta is the handshake era", methodToolsList, nil, RequestInfo{}, 0, handshake},
		{"handshake version in _meta", methodToolsList, map[string]any{"_meta": handshakeMeta}, RequestInfo{}, 0, handshake},
		{"unsupported version", methodToolsList, map[string]any{"_meta": unknown}, RequestInfo{}, CodeUnsupportedProtocolVersion, ""},
		{"capabilities without a version", methodToolsList, map[string]any{"_meta": noVersion}, RequestInfo{}, CodeInvalidParams, ""},
		{"stateless without capabilities", methodToolsList, map[string]any{"_meta": noCaps}, RequestInfo{}, CodeInvalidParams, ""},
		{"discover without a version", methodDiscover, nil, RequestInfo{}, CodeInvalidParams, ""},
		{"discover with an unsupported version", methodDiscover, map[string]any{"_meta": unknown}, RequestInfo{}, CodeUnsupportedProtocolVersion, ""},
		{"params not an object", methodToolsList, []any{1}, RequestInfo{}, CodeInvalidParams, ""},
		{"version not a string", methodToolsList, map[string]any{"_meta": map[string]any{metaProtocolVersion: 20260728}}, RequestInfo{}, CodeInvalidParams, ""},
		{"stateless ping is gone", methodPing, map[string]any{"_meta": statelessMeta()}, RequestInfo{}, CodeMethodNotFound, ""},
		{"handshake ping", methodPing, nil, RequestInfo{}, 0, handshake},
		{"unknown method, handshake", "does/not/exist", nil, RequestInfo{}, CodeMethodNotFound, ""},
		{"unknown method, stateless", "does/not/exist", map[string]any{"_meta": statelessMeta()}, RequestInfo{}, CodeMethodNotFound, ""},
		{"transport declares stateless, body has no _meta", methodToolsList, nil, RequestInfo{ProtocolVersion: StatelessProtocolVersion}, CodeInvalidParams, ""},
		{"transport declares a handshake version", methodToolsList, nil, RequestInfo{ProtocolVersion: "2025-06-18"}, 0, handshake},
		{"transport and _meta agree", methodToolsList, map[string]any{"_meta": statelessMeta()}, RequestInfo{ProtocolVersion: StatelessProtocolVersion}, 0, stateless},
		{"transport and _meta differ", methodToolsList, map[string]any{"_meta": statelessMeta()}, RequestInfo{ProtocolVersion: "2025-06-18"}, CodeHeaderMismatch, ""},
		{"transport declares an unknown version", methodToolsList, nil, RequestInfo{ProtocolVersion: "1999-01-01"}, CodeUnsupportedProtocolVersion, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := handle(t, s, tc.info, tc.method, tc.params)
			if tc.wantCode != 0 {
				if resp.Error == nil || resp.Error.Code != tc.wantCode {
					t.Fatalf("error = %+v, want code %d", resp.Error, tc.wantCode)
				}
				return
			}
			got := resultAs[map[string]any](t, resp)
			rt, _ := got["resultType"].(string)
			if rt != tc.wantResultType {
				t.Errorf("resultType = %q, want %q", rt, tc.wantResultType)
			}
			_, hasTTL := got["ttlMs"]
			_, hasMeta := got["_meta"]
			if isHandshake := tc.wantResultType == handshake; isHandshake == hasMeta || (isHandshake && hasTTL) {
				t.Errorf("result %v: _meta present %v, ttlMs present %v", got, hasMeta, hasTTL)
			}
		})
	}
}

func TestUnsupportedVersionData(t *testing.T) {
	s := newTestServer(t)
	meta := statelessMeta()
	meta[metaProtocolVersion] = "1999-01-01"
	resp := handle(t, s, RequestInfo{}, methodToolsCall, withMeta(map[string]any{"name": "dif_explain"}, meta))
	if resp.Error == nil || resp.Error.Code != CodeUnsupportedProtocolVersion {
		t.Fatalf("error = %+v, want %d", resp.Error, CodeUnsupportedProtocolVersion)
	}
	raw, err := json.Marshal(resp.Error.Data)
	if err != nil {
		t.Fatal(err)
	}
	var data UnsupportedVersionData
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("data %s: %v", raw, err)
	}
	if data.Requested != "1999-01-01" || !slices.Equal(data.Supported, SupportedProtocolVersions()) {
		t.Errorf("data = %+v", data)
	}
}

func TestInitializePerHandshakeVersion(t *testing.T) {
	s := newTestServer(t)
	tests := []struct {
		requested, want string
	}{
		{"2025-11-25", "2025-11-25"},
		{"2025-06-18", "2025-06-18"},
		{"2025-03-26", "2025-03-26"},
		{"2024-11-05", "2024-11-05"},
		{StatelessProtocolVersion, DefaultProtocolVersion},
		{"1999-01-01", DefaultProtocolVersion},
		{"", DefaultProtocolVersion},
	}
	for _, tc := range tests {
		t.Run(cmp.Or(tc.requested, "none"), func(t *testing.T) {
			// A stateless _meta does not turn initialize into a stateless request.
			params := withMeta(map[string]any{"protocolVersion": tc.requested}, statelessMeta())
			resp := handle(t, s, RequestInfo{}, methodInitialize, params)
			res := resultAs[InitializeResult](t, resp)
			if res.ProtocolVersion != tc.want {
				t.Errorf("protocolVersion = %q, want %q", res.ProtocolVersion, tc.want)
			}
			if res.ServerInfo != (Implementation{Name: "dif", Version: "9.9.9"}) || res.Capabilities.Tools == nil || res.Capabilities.Resources == nil {
				t.Errorf("unexpected result %+v", res)
			}
			if raw := mustJSON(t, resp.Result); strings.Contains(raw, "resultType") || strings.Contains(raw, "sessionId") {
				t.Errorf("initialize result carries stateless fields: %s", raw)
			}
		})
	}
}

func TestToolCallErrors(t *testing.T) {
	s := newTestServer(t)
	eras := []struct {
		name string
		meta map[string]any
	}{
		{"handshake", nil},
		{"stateless", statelessMeta()},
	}
	for _, e := range eras {
		call := func(name string, args any) Response {
			params := map[string]any{"name": name, "arguments": args}
			if e.meta != nil {
				params = withMeta(params, e.meta)
			}
			return handle(t, s, RequestInfo{}, methodToolsCall, params)
		}
		t.Run(e.name+"/unknown tool", func(t *testing.T) {
			resp := call("no_such_tool", map[string]any{})
			if resp.Error == nil || resp.Error.Code != CodeInvalidParams || !strings.Contains(resp.Error.Message, "no_such_tool") {
				t.Errorf("error = %+v, want %d naming the tool", resp.Error, CodeInvalidParams)
			}
		})
		t.Run(e.name+"/empty tool name", func(t *testing.T) {
			if resp := call("", nil); resp.Error == nil || resp.Error.Code != CodeInvalidParams {
				t.Errorf("error = %+v, want %d", resp.Error, CodeInvalidParams)
			}
		})
		t.Run(e.name+"/invalid arguments", func(t *testing.T) {
			for _, args := range []any{map[string]any{"code": 7}, map[string]any{"nope": true}, []any{"x"}} {
				res := resultAs[ToolCallResult](t, call("dif_explain", args))
				if !res.IsError || !strings.Contains(res.Content[0].Text, "invalid arguments") || res.StructuredContent != nil {
					t.Errorf("args %v: result %+v, want a tool error", args, res)
				}
			}
		})
		t.Run(e.name+"/structured content", func(t *testing.T) {
			resp := call("dif_explain", map[string]any{"code": "header-leak"})
			res := resultAs[ToolCallResult](t, resp)
			if res.IsError || len(res.Content) != 1 || res.Content[0].Type != "text" {
				t.Fatalf("result %+v", res)
			}
			var fromText, structured map[string]any
			if err := json.Unmarshal([]byte(res.Content[0].Text), &fromText); err != nil {
				t.Fatalf("text block is not JSON: %v", err)
			}
			if err := json.Unmarshal(res.StructuredContent, &structured); err != nil {
				t.Fatalf("structuredContent is not an object: %v", err)
			}
			if fmt.Sprint(fromText) != fmt.Sprint(structured) || structured["code"] != "header-leak" {
				t.Errorf("text %v and structuredContent %v differ", fromText, structured)
			}
			wantType := map[bool]string{true: "complete", false: ""}[e.meta != nil]
			if res.ResultType != wantType {
				t.Errorf("resultType = %q, want %q", res.ResultType, wantType)
			}
		})
	}
}

func TestResourceNotFoundPerEra(t *testing.T) {
	s := newTestServer(t)
	tests := []struct {
		name     string
		meta     map[string]any
		info     RequestInfo
		wantCode int
	}{
		{"handshake, no _meta", nil, RequestInfo{}, CodeResourceNotFound},
		{"handshake version", map[string]any{metaProtocolVersion: "2025-11-25"}, RequestInfo{}, CodeResourceNotFound},
		{"handshake version from the transport", nil, RequestInfo{ProtocolVersion: "2025-03-26"}, CodeResourceNotFound},
		{"stateless", statelessMeta(), RequestInfo{}, CodeInvalidParams},
	}
	for _, tc := range tests {
		for _, uri := range []string{"dif://unknown/thing", "dif://step/not-a-step", "dif://step/"} {
			t.Run(tc.name+"/"+uri, func(t *testing.T) {
				params := map[string]any{"uri": uri}
				if tc.meta != nil {
					params = withMeta(params, tc.meta)
				}
				resp := handle(t, s, tc.info, methodResourcesRead, params)
				if resp.Error == nil || resp.Error.Code != tc.wantCode {
					t.Errorf("error = %+v, want code %d", resp.Error, tc.wantCode)
				}
			})
		}
	}
}

func TestNotificationsGetNoResponse(t *testing.T) {
	errLog := &bytes.Buffer{}
	s, err := New(Config{ErrLog: errLog})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, method, params string
		logged               bool
	}{
		{"initialized", "notifications/initialized", "", false},
		{"cancelled", "notifications/cancelled", `{"requestId":3}`, false},
		{"stateless cancelled", "notifications/cancelled", `{"requestId":3,"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}`, false},
		{"unknown", "notifications/whatever", "", true},
		{"a method without an id", methodToolsList, "", true},
		{"invalid jsonrpc", "", "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errLog.Reset()
			req := &Request{JSONRPC: JSONRPCVersion, Method: tc.method, Params: json.RawMessage(tc.params)}
			if resp, reply := s.Handle(context.Background(), req, RequestInfo{}); reply {
				t.Errorf("notification answered: %+v", resp)
			}
			if got := errLog.Len() > 0; got != tc.logged {
				t.Errorf("logged = %v (%q), want %v", got, errLog.String(), tc.logged)
			}
		})
	}
}

func TestInvalidRequest(t *testing.T) {
	s := newTestServer(t)
	for _, req := range []*Request{
		{JSONRPC: "1.0", ID: json.RawMessage("1"), Method: methodToolsList},
		{JSONRPC: JSONRPCVersion, ID: json.RawMessage("1")},
	} {
		resp, reply := s.Handle(context.Background(), req, RequestInfo{})
		if !reply || resp.Error == nil || resp.Error.Code != CodeInvalidRequest || string(resp.ID) != "1" {
			t.Errorf("request %+v: response %+v, want %d", req, resp, CodeInvalidRequest)
		}
	}
}

func TestToolHandlerSeesCancellation(t *testing.T) {
	s := newTestServer(t)
	started := make(chan struct{})
	err := s.registerTool(Tool{
		Name:        "test_block",
		Title:       "Block until cancelled",
		Description: "Blocks until its context ends.",
		InputSchema: map[string]any{"type": "object", "additionalProperties": false},
		Annotations: readOnlyLocal(),
	}, func(ctx context.Context, _ json.RawMessage) (any, error) {
		close(started)
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("blocked tool stopped: %w", ctx.Err())
		case <-time.After(10 * time.Second):
			return nil, errors.New("context never cancelled")
		}
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan Response, 1)
	go func() {
		req := &Request{JSONRPC: JSONRPCVersion, ID: json.RawMessage("7"), Method: methodToolsCall, Params: json.RawMessage(`{"name":"test_block"}`)}
		resp, _ := s.Handle(ctx, req, RequestInfo{})
		done <- resp
	}()
	<-started
	cancel()
	select {
	case resp := <-done:
		res := resultAs[ToolCallResult](t, resp)
		if !res.IsError || !strings.Contains(res.Content[0].Text, context.Canceled.Error()) {
			t.Errorf("result %+v, want a tool error naming the cancellation", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("tool call did not return after cancellation")
	}
}

func TestToolFailureWithAnswer(t *testing.T) {
	s := newTestServer(t)
	for name, err := range map[string]error{
		"test_answered": fmt.Errorf("wrapped: %w", failWith(map[string]any{"stage": "load", "error": "no such step"}, errors.New("no such step"))),
		"test_plain":    errors.New("plain failure"),
	} {
		if err := s.registerTool(Tool{Name: name, Title: name, Description: name, InputSchema: closedSchema(map[string]any{}), Annotations: readOnlyLocal()},
			func(context.Context, json.RawMessage) (any, error) { return nil, err }); err != nil {
			t.Fatal(err)
		}
	}
	res := callTool(t, context.Background(), s, "test_answered", nil)
	if want := `{"error":"no such step","stage":"load"}`; !res.IsError || res.Content[0].Text != want || string(res.StructuredContent) != want {
		t.Errorf("answered failure: %+v, want isError with %s as text and structuredContent", res, want)
	}
	res = callTool(t, context.Background(), s, "test_plain", nil)
	if !res.IsError || res.Content[0].Text != "plain failure" || res.StructuredContent != nil {
		t.Errorf("plain failure: %+v, want isError with the text only", res)
	}
	raw := mustJSON(t, handle(t, s, RequestInfo{}, methodToolsCall, map[string]any{"name": "test_answered"}).Result)
	if !strings.Contains(raw, `"structuredContent":{"error":"no such step","stage":"load"},"isError":true`) {
		t.Errorf("on the wire: %s", raw)
	}
}

func TestConcurrentToolCalls(t *testing.T) {
	s := newTestServer(t)
	const flow = "flow greet {\n  message as in\n    -> setbody(language: \"simple\", expression: \"Hi ${body}\") as fmt\n}\n"
	calls := []struct {
		name string
		args map[string]any
	}{
		{"dif_catalog_list", map[string]any{"tier": "core"}},
		{"dif_validate", map[string]any{"source": flow}},
		{"dif_trace", map[string]any{"source": flow, "body": "MCP"}},
		{"dif_diagram", map[string]any{"source": flow}},
		{"dif_explain", map[string]any{"code": "header-leak"}},
	}
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := calls[i%len(calls)]
			params := map[string]any{"name": c.name, "arguments": c.args}
			if i%2 == 0 {
				params = withMeta(params, statelessMeta())
			}
			raw, err := json.Marshal(params)
			if err != nil {
				t.Error(err)
				return
			}
			id := json.RawMessage(fmt.Sprint(i + 1))
			resp, _ := s.Handle(context.Background(), &Request{JSONRPC: JSONRPCVersion, ID: id, Method: methodToolsCall, Params: raw}, RequestInfo{})
			if resp.Error != nil || string(resp.ID) != string(id) {
				t.Errorf("call %d %s: response %+v", i, c.name, resp)
				return
			}
			if res, ok := resp.Result.(ToolCallResult); !ok || res.IsError {
				t.Errorf("call %d %s: result %+v", i, c.name, resp.Result)
			}
		}()
	}
	wg.Wait()
}

// TestServeBothEras plays a stateless client, which never initializes, and a
// handshake client against one stdio server.
func TestServeBothEras(t *testing.T) {
	s := newTestServer(t)
	const meta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{` + meta + `}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"dif_explain","arguments":{"code":"header-leak"},` + meta + `}}`,
		`{"jsonrpc":"2.0","id":3,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"dif_explain","arguments":{"code":"header-leak"}}}`,
		"",
	}, "\n")
	var out bytes.Buffer
	if err := s.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("got %d response lines, want 4:\n%s", len(lines), out.String())
	}
	for i, want := range []string{
		`"id":1,"result":{"resultType":"complete"`,
		`"id":2,"result":{"resultType":"complete"`,
		`"id":3,"result":{"protocolVersion":"2025-06-18"`,
		`"id":4,"result":{"content":`,
	} {
		if !strings.Contains(lines[i], want) {
			t.Errorf("line %d = %s, want it to contain %s", i+1, lines[i], want)
		}
	}
	if !strings.Contains(lines[3], `"structuredContent":{"code":"header-leak"`) {
		t.Errorf("handshake tool result lacks structuredContent: %s", lines[3])
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
