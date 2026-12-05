// Package mcp_test plays an MCP client of each protocol era against a running
// DIF service over real HTTP, through `--mcp-address`, and asserts what a real
// client reads: status codes, result fields, annotations, and structured
// content equal to the text content. It uses only the exported API.
package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"dif/internal/service"
)

const stateless = "2026-07-28"

var token = "contract-test-token-" + strings.Repeat("abcdefghij", 3)

// The flow the service runs: testdata/timer.json, a timer that logs a body.
const flowID = "timer"

// startService runs testdata/timer.json with an MCP endpoint until the test
// ends and returns the endpoint's URL.
func startService(t *testing.T) string {
	t.Helper()
	return runService(t, "--file", filepath.Join("..", "..", "testdata", "timer.json"))
}

// startGateway runs a service in gateway mode, without flows, with an MCP
// endpoint until the test ends and returns the endpoint's URL.
func startGateway(t *testing.T) string {
	t.Helper()
	return runService(t, "--gateway-address", "127.0.0.1:0")
}

// runService runs a service of args with an MCP endpoint until the test ends
// and returns the endpoint's URL.
func runService(t *testing.T, args ...string) string {
	t.Helper()
	for _, v := range []string{service.MCPTokenEnv, service.MCPTokenEnv + "_FILE"} {
		t.Setenv(v, "")
		os.Unsetenv(v)
	}
	t.Setenv(service.MCPTokenEnv, token)
	o, err := service.ParseOptions(append(args, "--mcp-address", "127.0.0.1:0", "--shutdown-timeout=2s"), func(string) string { return "" }, false)
	if err != nil {
		t.Fatal(err)
	}
	o.Version = "contract"
	s := service.New(o, io.Discard)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the service did not stop")
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for s.MCPAddr() == nil {
		select {
		case err := <-done:
			t.Fatalf("Run ended: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the MCP listener did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return "http://" + s.MCPAddr().String() + "/mcp"
}

// client is an MCP client of one era over Streamable HTTP.
type client struct {
	t       *testing.T
	url     string
	version string // stateless or a handshake revision
	http    *http.Client
	id      int
}

// response is a JSON-RPC response as the wire carries it.
type response struct {
	status  int
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// send posts one message; a notification (id false) has no id and no params
// _meta.
func (c *client) send(method string, params map[string]any, notification bool) response {
	c.t.Helper()
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if !notification {
		c.id++
		msg["id"] = c.id
	}
	if c.version == stateless && !notification {
		if params == nil {
			params = map[string]any{}
		}
		params["_meta"] = map[string]any{
			"io.modelcontextprotocol/protocolVersion":    stateless,
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
			"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "contract-test", "version": "1"},
		}
	}
	if params != nil {
		msg["params"] = params
	}
	body, err := json.Marshal(msg)
	if err != nil {
		c.t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	if c.version != "" && method != "initialize" {
		req.Header.Set("MCP-Protocol-Version", c.version)
	}
	if c.version == stateless {
		req.Header.Set("Mcp-Method", method)
		if name, ok := params["name"].(string); ok {
			req.Header.Set("Mcp-Name", name)
		}
	}
	res, err := c.http.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	if res.Header.Get("Mcp-Session-Id") != "" {
		c.t.Errorf("%s: the server minted a session", method)
	}
	out := response{status: res.StatusCode}
	if notification {
		if res.StatusCode != http.StatusAccepted || len(data) != 0 {
			c.t.Errorf("%s: %d %q, want 202 without a body", method, res.StatusCode, data)
		}
		return out
	}
	if ct := res.Header.Get("Content-Type"); ct != "application/json" {
		c.t.Errorf("%s: content type %q", method, ct)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		c.t.Fatalf("%s: %d %s: %v", method, res.StatusCode, data, err)
	}
	if out.JSONRPC != "2.0" || string(out.ID) != strings.TrimSpace(string(mustJSON(c.t, c.id))) {
		c.t.Errorf("%s: jsonrpc %q id %s, want 2.0 and %d", method, out.JSONRPC, out.ID, c.id)
	}
	return out
}

// result sends a request that must succeed and returns its result object.
func (c *client) result(method string, params map[string]any) map[string]any {
	c.t.Helper()
	resp := c.send(method, params, false)
	if resp.status != http.StatusOK || resp.Error != nil {
		c.t.Fatalf("%s: %d %+v", method, resp.status, resp.Error)
	}
	var result map[string]any
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		c.t.Fatal(err)
	}
	if got := result["resultType"]; (c.version == stateless) != (got == "complete") {
		c.t.Errorf("%s: resultType %v in era %s", method, got, c.version)
	}
	return result
}

// call calls a tool and returns its structured content, which must equal its
// text content parsed; isError says whether it is a tool error. A tool error
// has structured content only when its answer is needed to act on it, as for
// a failed install; otherwise structured is nil.
func (c *client) call(name string, args map[string]any) (structured map[string]any, text string, isError bool) {
	c.t.Helper()
	res := c.result("tools/call", map[string]any{"name": name, "arguments": args})
	content, _ := res["content"].([]any)
	if len(content) != 1 {
		c.t.Fatalf("%s: content %v", name, res["content"])
	}
	block, _ := content[0].(map[string]any)
	text, _ = block["text"].(string)
	if block["type"] != "text" {
		c.t.Errorf("%s: content block %v", name, block)
	}
	isError, _ = res["isError"].(bool)
	structured, ok := res["structuredContent"].(map[string]any)
	if isError && !ok {
		return nil, text, true
	}
	if !ok {
		c.t.Fatalf("%s: no structured content: %v", name, res)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		c.t.Fatalf("%s: the text is not JSON: %v", name, err)
	}
	if string(mustJSON(c.t, parsed)) != string(mustJSON(c.t, structured)) {
		c.t.Errorf("%s: structuredContent differs from the text content", name)
	}
	return structured, text, isError
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// session plays the calls every client makes after its era's opening.
func session(t *testing.T, c *client) {
	tools := c.result("tools/list", nil)["tools"].([]any)
	var names []string
	for _, raw := range tools {
		tool := raw.(map[string]any)
		name := tool["name"].(string)
		names = append(names, name)
		a, _ := tool["annotations"].(map[string]any)
		for _, hint := range []string{"readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"} {
			if _, ok := a[hint].(bool); !ok {
				t.Errorf("%s: annotation %s missing", name, hint)
			}
		}
		if a["readOnlyHint"] != true || a["destructiveHint"] != false {
			t.Errorf("%s: annotations %v, want read-only", name, a)
		}
		schema, _ := tool["inputSchema"].(map[string]any)
		if tool["title"] == "" || schema["type"] != "object" || schema["additionalProperties"] != false {
			t.Errorf("%s: title %v, input schema %v", name, tool["title"], schema)
		}
	}
	want := []string{"dif_catalog_list", "dif_catalog_get", "dif_validate", "dif_explain", "dif_describe", "dif_diagram", "dif_test", "dif_trace",
		"dif_convert", "dif_export", "dif_runtime_status", "dif_flow_get", "dif_errors"}
	if !slices.Equal(names, want) {
		t.Errorf("tools = %v, want %v", names, want)
	}

	validation, _, isError := c.call("dif_validate", map[string]any{"source": "flow inline { timer:t(period: 1000) as in -> log as out }"})
	if isError || validation["valid"] != true {
		t.Errorf("dif_validate: %v", validation)
	}
	invalid, _, _ := c.call("dif_validate", map[string]any{"source": "flow broken { nosuchstep:x as in }"})
	if invalid["valid"] != false {
		t.Errorf("dif_validate of an invalid program: %v", invalid)
	}

	var status map[string]any
	deadline := time.Now().Add(10 * time.Second)
	for {
		status, _, _ = c.call("dif_runtime_status", nil)
		if status["ready"] == true || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	flows, _ := status["flows"].([]any)
	if status["ready"] != true || status["mode"] != "files" || len(flows) != 1 || flows[0].(map[string]any)["id"] != flowID || status["flowsTotal"] != float64(1) {
		t.Errorf("dif_runtime_status: %v", status)
	}
	if history, _ := status["history"].(map[string]any); history["kept"] != false {
		t.Errorf("history: %v", status["history"])
	}

	flow, text, _ := c.call("dif_flow_get", map[string]any{"id": flowID})
	if flow["id"] != flowID || flow["state"] != "started" {
		t.Errorf("dif_flow_get: %v", flow)
	}
	for _, leak := range []string{"tick ${body}", "period", "5000"} {
		if strings.Contains(text, leak) {
			t.Errorf("dif_flow_get shows %q: %s", leak, text)
		}
	}
	if _, text, isError := c.call("dif_flow_get", map[string]any{"id": "timers"}); !isError || !strings.Contains(text, "did you mean timer?") {
		t.Errorf("unknown flow: %v %s", isError, text)
	}
	if _, text, isError := c.call("dif_errors", map[string]any{"last": 0}); !isError || !strings.Contains(text, "between 1 and 200") {
		t.Errorf("dif_errors with last 0: %v %s", isError, text)
	}

	// An unknown tool is a protocol error.
	resp := c.send("tools/call", map[string]any{"name": "dif_history", "arguments": map[string]any{}}, false)
	wantStatus := http.StatusOK
	if c.version == stateless {
		wantStatus = http.StatusBadRequest
	}
	if resp.status != wantStatus || resp.Error == nil || resp.Error.Code != -32602 {
		t.Errorf("a tool the service does not have: %d %+v", resp.status, resp.Error)
	}
}

// httpClient opens a connection per request. A pooled transport may dial a
// connection it then does not use; the server's shutdown waits up to 5 seconds
// for a connection that never sent a request, longer than these services get
// to stop.
func httpClient() *http.Client {
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
}

func newClient(t *testing.T, url, version string) *client {
	return &client{t: t, url: url, version: version, http: httpClient()}
}

func TestStatelessClient(t *testing.T) {
	url := startService(t)
	c := newClient(t, url, stateless)
	discover := c.result("server/discover", nil)
	versions, _ := discover["supportedVersions"].([]any)
	if len(versions) == 0 || versions[0] != stateless {
		t.Errorf("supportedVersions: %v", discover["supportedVersions"])
	}
	if caps, _ := discover["capabilities"].(map[string]any); caps["tools"] == nil {
		t.Errorf("capabilities: %v", discover["capabilities"])
	}
	if instructions, _ := discover["instructions"].(string); !strings.Contains(instructions, "dif_runtime_status") {
		t.Errorf("instructions: %q", instructions)
	}
	meta, _ := discover["_meta"].(map[string]any)
	if info, _ := meta["io.modelcontextprotocol/serverInfo"].(map[string]any); info["name"] != "dif" || info["version"] != "contract" {
		t.Errorf("_meta: %v", discover["_meta"])
	}
	session(t, c)
}

func TestHandshakeClient(t *testing.T) {
	url := startService(t)
	for _, version := range []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"} {
		t.Run(version, func(t *testing.T) {
			c := newClient(t, url, "")
			init := c.result("initialize", map[string]any{"protocolVersion": version, "capabilities": map[string]any{},
				"clientInfo": map[string]any{"name": "contract-test", "version": "1"}})
			if init["protocolVersion"] != version {
				t.Errorf("protocolVersion: %v, want %s", init["protocolVersion"], version)
			}
			if info, _ := init["serverInfo"].(map[string]any); info["name"] != "dif" || info["version"] != "contract" {
				t.Errorf("serverInfo: %v", init["serverInfo"])
			}
			c.version = version
			c.send("notifications/initialized", nil, true)
			session(t, c)
		})
	}
}

func TestEndpointRefusals(t *testing.T) {
	url := startService(t)
	tests := []struct {
		name, method, path, auth string
		want                     int
	}{
		{"without a token", http.MethodPost, "", "", http.StatusUnauthorized},
		{"with another token", http.MethodPost, "", "Bearer " + token + "x", http.StatusUnauthorized},
		{"GET", http.MethodGet, "", "Bearer " + token, http.StatusMethodNotAllowed},
		{"another path", http.MethodPost, "/other", "Bearer " + token, http.StatusNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u := url
			if tc.path != "" {
				u = strings.TrimSuffix(url, "/mcp") + tc.path
			}
			req, err := http.NewRequest(tc.method, u, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			res, err := httpClient().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != tc.want {
				t.Errorf("status %d, want %d", res.StatusCode, tc.want)
			}
			if tc.want == http.StatusUnauthorized && res.Header.Get("WWW-Authenticate") != "Bearer" {
				t.Errorf("WWW-Authenticate %q", res.Header.Get("WWW-Authenticate"))
			}
		})
	}
}

// operateSession installs, observes, controls and uninstalls the flow id
// through the operate tools of a gateway, as an agent would.
func operateSession(t *testing.T, c *client, id string) {
	want := map[string][4]bool{ // readOnly, destructive, idempotent, openWorld
		"dif_flow_install":   {false, true, false, true},
		"dif_flow_control":   {false, true, false, true},
		"dif_flow_uninstall": {false, true, true, false},
	}
	listed := 0
	for _, raw := range c.result("tools/list", nil)["tools"].([]any) {
		tool := raw.(map[string]any)
		hints, ok := want[tool["name"].(string)]
		if !ok {
			continue
		}
		listed++
		a, _ := tool["annotations"].(map[string]any)
		if got := [4]bool{a["readOnlyHint"] == true, a["destructiveHint"] == true, a["idempotentHint"] == true, a["openWorldHint"] == true}; got != hints {
			t.Errorf("%s: annotations %v, want %v", tool["name"], a, hints)
		}
	}
	if listed != 3 {
		t.Fatalf("%d operate tools listed, want 3", listed)
	}

	source := "flow " + id + " { timer:t(period: 50) as in -> log as out }"
	if v, _, isError := c.call("dif_validate", map[string]any{"source": source}); isError || v["valid"] != true {
		t.Fatalf("dif_validate: %v", v)
	}
	installed, text, isError := c.call("dif_flow_install", map[string]any{"id": id, "source": source})
	if isError || installed["id"] != id || installed["state"] != "started" || len(installed["steps"].([]any)) != 2 {
		t.Fatalf("dif_flow_install: %s", text)
	}
	if strings.Contains(text, "period") {
		t.Errorf("dif_flow_install shows an option: %s", text)
	}
	status, _, _ := c.call("dif_runtime_status", nil)
	found := false
	for _, raw := range status["flows"].([]any) {
		if f := raw.(map[string]any); f["id"] == id && f["state"] == "started" {
			found = true
		}
	}
	if status["mode"] != "gateway" || !found {
		t.Errorf("dif_runtime_status: %v", status)
	}
	for _, step := range [][2]string{{"pause", "paused"}, {"resume", "started"}, {"stop", "stopped"}, {"start", "started"}, {"restart", "started"}} {
		got, text, isError := c.call("dif_flow_control", map[string]any{"id": id, "action": step[0], "stopTimeoutMs": 500})
		if isError || got["state"] != step[1] || got["action"] != step[0] {
			t.Errorf("%s: %s", step[0], text)
		}
	}

	// A draft that does not validate changes nothing, and says why.
	failed, text, isError := c.call("dif_flow_install", map[string]any{"id": id, "source": "flow " + id + " { timer:t(period: 50) as in -> nosuchstep:x as bad -> log as out }"})
	diagnostics, _ := failed["diagnostics"].([]any)
	if !isError || failed["stage"] != "resolve" || len(diagnostics) == 0 || !strings.Contains(failed["installedNow"].(string), "still runs") {
		t.Errorf("an invalid install: %s", text)
	}
	if got, _, _ := c.call("dif_flow_get", map[string]any{"id": id}); got["state"] != "started" {
		t.Errorf("after an invalid install: %v", got)
	}

	removed, text, isError := c.call("dif_flow_uninstall", map[string]any{"id": id})
	if isError || removed["uninstalled"] != true {
		t.Errorf("dif_flow_uninstall: %s", text)
	}
	if _, text, isError := c.call("dif_flow_uninstall", map[string]any{"id": id}); !isError || !strings.Contains(text, "is not installed") {
		t.Errorf("a second uninstall: %v %s", isError, text)
	}
}

func TestStatelessClientOperates(t *testing.T) {
	c := newClient(t, startGateway(t), stateless)
	if instructions, _ := c.result("server/discover", nil)["instructions"].(string); !strings.Contains(instructions, "dif_flow_install") {
		t.Errorf("instructions: %q", instructions)
	}
	operateSession(t, c, "stateless")
}

func TestHandshakeClientOperates(t *testing.T) {
	url := startGateway(t)
	for _, version := range []string{"2025-11-25", "2025-06-18"} {
		t.Run(version, func(t *testing.T) {
			c := newClient(t, url, "")
			c.result("initialize", map[string]any{"protocolVersion": version, "capabilities": map[string]any{},
				"clientInfo": map[string]any{"name": "contract-test", "version": "1"}})
			c.version = version
			c.send("notifications/initialized", nil, true)
			operateSession(t, c, "handshake-"+strings.ReplaceAll(version, "-", ""))
		})
	}
}
