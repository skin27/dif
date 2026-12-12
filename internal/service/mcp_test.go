package service

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	stepdef "dif/steps/definition"
)

// testMCPToken is the bearer token of the MCP endpoint in these tests.
var testMCPToken = "mcp-test-token-" + strings.Repeat("0123456789", 4)

// mcpEnv sets the token of the MCP endpoint for the test, or clears it when
// token is "".
func mcpEnv(t *testing.T, token string) {
	t.Helper()
	for _, v := range []string{MCPTokenEnv, MCPTokenEnv + "_FILE"} {
		t.Setenv(v, "")
		os.Unsetenv(v)
	}
	if token != "" {
		t.Setenv(MCPTokenEnv, token)
	}
}

// mcpClient talks to the MCP endpoint of a running service over HTTP, in the
// handshake era, which needs no protocol headers.
type mcpClient struct {
	t    *testing.T
	base string
	http *http.Client
}

func newMCPClient(t *testing.T, s *Service) *mcpClient {
	t.Helper()
	addr := s.MCPAddr()
	if addr == nil {
		t.Fatal("the service has no MCP listener")
	}
	return &mcpClient{t: t, base: "http://" + addr.String(), http: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}}
}

// post sends body to path with the token (unless token is "") and returns the
// status and the body of the answer.
func (c *mcpClient) post(path, token, body string) (int, []byte) {
	c.t.Helper()
	req, err := http.NewRequest(http.MethodPost, c.base+path, strings.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	return resp.StatusCode, data
}

// rpc sends one request and returns its result; it fails the test on an
// error.
func (c *mcpClient) rpc(method string, params any) json.RawMessage {
	c.t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		c.t.Fatal(err)
	}
	status, data := c.post(mcpPath, testMCPToken, string(body))
	var resp struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &resp); status != http.StatusOK || err != nil || resp.Error != nil {
		c.t.Fatalf("%s: %d %s", method, status, data)
	}
	return resp.Result
}

// tools returns the names tools/list lists.
func (c *mcpClient) tools() []string {
	c.t.Helper()
	var list struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(c.rpc("tools/list", nil), &list); err != nil {
		c.t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	return names
}

// call calls a tool and returns its text and whether it is a tool error; a
// successful answer is also decoded into v when v is not nil.
func (c *mcpClient) call(name string, args any, v any) (text string, isError bool) {
	c.t.Helper()
	var res struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	}
	if err := json.Unmarshal(c.rpc("tools/call", map[string]any{"name": name, "arguments": args}), &res); err != nil || len(res.Content) != 1 {
		c.t.Fatalf("%s: %+v, %v", name, res, err)
	}
	text = res.Content[0].Text
	if !res.IsError && v != nil {
		if string(res.StructuredContent) != text {
			c.t.Errorf("%s: structuredContent differs from the text", name)
		}
		if err := json.Unmarshal(res.StructuredContent, v); err != nil {
			c.t.Fatalf("%s: %s: %v", name, text, err)
		}
	}
	return text, res.IsError
}

// The answers of the runtime tools, as far as these tests read them.
type (
	mcpStatus struct {
		Ready, Started, Stopping bool
		Mode                     string
		Flows                    []struct {
			ID, State, Source string
			Completed, Failed int64
		}
		FlowsTotal int
		History    struct{ Kept bool }
		Reload     *struct {
			Generation int
			Result     string
		}
		RestoreFailures []struct{ ID, Stage string }
	}
	mcpFlow struct {
		ID, State, Failure string
		Completed, Failed  int64
		Steps              []struct {
			ID, Kind, Step string
			Links          []string
		}
		RecentErrors []struct{ Step, Outcome string }
	}
	mcpErrors struct {
		Errors []struct{ Flow, Step, Outcome, MessageID string }
		Total  int
	}
	mcpHistoryAnswer struct {
		Transitions []struct{ Step, Status, MessageID string }
		Truncated   bool
	}
)

var authoringTools = []string{"dif_catalog_list", "dif_catalog_get", "dif_validate", "dif_explain", "dif_describe", "dif_diagram", "dif_test", "dif_trace", "dif_convert", "dif_export"}

func withTools(names ...string) []string { return append(slices.Clone(authoringTools), names...) }

// noMCPGoroutine fails the test when a goroutine of the MCP listener is left.
// A goroutine that has signalled its end (sent the result of Shutdown, closed
// served) still has to return, so a single look at the stacks right after Run
// may catch it in its last instructions: it is left only if it is still there
// after a while.
func noMCPGoroutine(t *testing.T, addr net.Addr) {
	t.Helper()
	frames := []string{"service.(*Service).listenMCP", "service.(*mcpEndpoint).shutdown"}
	left := func() []string {
		buf := make([]byte, 1<<20)
		stacks := string(buf[:runtime.Stack(buf, true)])
		var found []string
		for _, frame := range frames {
			if strings.Contains(stacks, frame) {
				found = append(found, frame)
			}
		}
		return found
	}
	found := left()
	for deadline := time.Now().Add(2 * time.Second); len(found) > 0 && time.Now().Before(deadline); found = left() {
		time.Sleep(10 * time.Millisecond)
	}
	for _, frame := range found {
		t.Errorf("a goroutine of %s outlived Run", frame)
	}
	if conn, err := net.DialTimeout("tcp", addr.String(), 3*time.Second); err == nil {
		conn.Close()
		t.Error("the MCP listener is still open after Run returned")
	}
}

// startedSource records that its flow started.
type startedSource struct{ started *atomic.Bool }

func (s startedSource) Run(ctx context.Context, emit stepdef.Emit) error {
	return s.RunReady(ctx, emit, func() {})
}
func (s startedSource) RunReady(ctx context.Context, _ stepdef.Emit, ready func()) error {
	s.started.Store(true)
	ready()
	<-ctx.Done()
	return nil
}

func TestMCPStartupFails(t *testing.T) {
	short := "short-" + strings.Repeat("s", 20)
	tests := []struct {
		name, token, address string
		want                 []string
	}{
		{"without a token", "", "127.0.0.1:0", []string{MCPTokenEnv, "at least 32 bytes"}},
		{"with a short token", short, "127.0.0.1:0", []string{MCPTokenEnv, "at least 32 bytes"}},
		{"with a token that no header carries", strings.Repeat("x", 20) + " " + strings.Repeat("y", 20), "127.0.0.1:0", []string{MCPTokenEnv, "visible ASCII"}},
		{"on an address that cannot be bound", testMCPToken, "127.0.0.1:99999", []string{"mcp listener"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mcpEnv(t, tc.token)
			var started atomic.Bool
			source := register(t, stepdef.Source, startedSource{&started})
			path := writeFlow(t, t.TempDir(), "flow.json", "flow", source, nil, nil)
			logs := &lockedBuffer{}
			s := New(options(t, "--file", path, "--monitor-address", "127.0.0.1:0", "--mcp-address", tc.address), logs)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err := s.Run(ctx)
			if err == nil {
				t.Fatal("Run succeeded")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q lacks %q", err, want)
				}
			}
			if started.Load() {
				t.Error("a flow started")
			}
			if s.MCPAddr() != nil {
				t.Error("the MCP listener was bound")
			}
			if tc.token != "" {
				noSecrets(t, err.Error()+logs.String(), tc.token)
			}
		})
	}
}

// historyService starts testdata/reliable/history.dil with a message history
// and an MCP endpoint: four orders, of which the third fails at "charge".
func historyService(t *testing.T, logs io.Writer) (*Service, func() error) {
	t.Helper()
	root := filepath.Join("..", "..")
	o, err := ParseOptions([]string{"--config", filepath.Join(root, "testdata", "reliable", "history-service.json"), "--mcp-address", "127.0.0.1:0"}, func(string) string { return "" }, false)
	if err != nil {
		t.Fatal(err)
	}
	for i, path := range o.Files {
		o.Files[i] = filepath.Join(root, path)
	}
	o.Channels.Directory = t.TempDir()
	o.Version = "1.2.3"
	s := New(o, logs)
	cancel, done := startService(t, s)
	await(t, func() bool {
		_, _, _, flows := s.snapshot()
		return len(flows) == 1 && flows[0].Completed == 3 && flows[0].Failed == 1
	})
	return s, func() error { cancel(); return finish(t, done) }
}

func TestMCPEndpointInFileMode(t *testing.T) {
	mcpEnv(t, testMCPToken)
	logs := &lockedBuffer{}
	s, stop := historyService(t, logs)
	c := newMCPClient(t, s)
	addr := s.MCPAddr()

	var info struct {
		ServerInfo   struct{ Name, Version string } `json:"serverInfo"`
		Instructions string
	}
	if err := json.Unmarshal(c.rpc("initialize", map[string]any{"protocolVersion": "2025-06-18"}), &info); err != nil ||
		info.ServerInfo.Version != "1.2.3" || !strings.Contains(info.Instructions, "dif_runtime_status") {
		t.Errorf("initialize: %+v %v", info, err)
	}
	if got, want := c.tools(), withTools("dif_runtime_status", "dif_flow_get", "dif_errors", "dif_history"); !slices.Equal(got, want) {
		t.Errorf("tools = %v, want %v", got, want)
	}

	var status mcpStatus
	c.call("dif_runtime_status", nil, &status)
	if !status.Ready || !status.Started || status.Stopping || status.Mode != "files" || !status.History.Kept || status.FlowsTotal != 1 ||
		status.Flows[0].ID != "history-orders" || status.Flows[0].Completed != 3 || status.Flows[0].Failed != 1 || status.Reload != nil {
		t.Errorf("status = %+v", status)
	}
	var flow mcpFlow
	c.call("dif_flow_get", map[string]any{"id": "history-orders"}, &flow)
	if flow.State != "started" || flow.Completed != 3 || flow.Failed != 1 || flow.Steps != nil ||
		len(flow.RecentErrors) != 1 || flow.RecentErrors[0].Step != "charge" || flow.RecentErrors[0].Outcome != "failed" {
		t.Errorf("flow = %+v", flow)
	}
	if text, isError := c.call("dif_flow_get", map[string]any{"id": "history-order"}, nil); !isError || !strings.Contains(text, "did you mean history-orders?") {
		t.Errorf("unknown flow: %v %s", isError, text)
	}
	var errs mcpErrors
	c.call("dif_errors", map[string]any{"flow": "history-orders"}, &errs)
	if errs.Total != 1 || len(errs.Errors) != 1 || errs.Errors[0].Step != "charge" || errs.Errors[0].MessageID == "" {
		t.Errorf("errors = %+v", errs)
	}
	var hist mcpHistoryAnswer
	text, _ := c.call("dif_history", map[string]any{"message": errs.Errors[0].MessageID, "last": 200}, &hist)
	var steps []string
	for _, tr := range hist.Transitions {
		steps = append(steps, strings.TrimSpace(tr.Status+" "+tr.Step))
	}
	if want := "received in, completed key, completed validate, completed enrich, failed charge, exchange.failed charge"; strings.Join(steps, ", ") != want || hist.Truncated {
		t.Errorf("history of the failed order = %s; want %s", strings.Join(steps, ", "), want)
	}
	c.call("dif_history", map[string]any{"status": []string{"exchange.completed"}, "last": 2}, &hist)
	if len(hist.Transitions) != 2 || !hist.Truncated {
		t.Errorf("the last two completed exchanges of three: %+v", hist)
	}
	for _, leak := range []string{"order 3 for customer", "validated", "changes"} {
		if strings.Contains(text, leak) {
			t.Errorf("dif_history shows %q: %s", leak, text)
		}
	}
	if text, isError := c.call("dif_validate", map[string]any{"source": "flow x { timer:t(period: 10) as in -> log as out }"}, nil); isError || !strings.Contains(text, `"valid":true`) {
		t.Errorf("dif_validate over the endpoint: %v %s", isError, text)
	}

	// Only /mcp, only with the token.
	if status, _ := c.post("/other", testMCPToken, `{}`); status != http.StatusNotFound {
		t.Errorf("/other: %d, want 404", status)
	}
	if status, _ := c.post("/mcp/", testMCPToken, `{}`); status != http.StatusNotFound {
		t.Errorf("/mcp/: %d, want 404", status)
	}
	if status, _ := c.post(mcpPath, "", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); status != http.StatusUnauthorized {
		t.Errorf("without the token: %d, want 401", status)
	}
	if status, _ := c.post(mcpPath, testMCPToken+"x", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); status != http.StatusUnauthorized {
		t.Errorf("with another token: %d, want 401", status)
	}
	if resp, err := c.http.Get(c.base + mcpPath); err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET /mcp: %v %v, want 405", resp, err)
	} else {
		resp.Body.Close()
	}

	// While the service stops, the endpoint refuses what it is asked.
	s.mu.Lock()
	s.stopping = true
	s.mu.Unlock()
	if status, _ := c.post(mcpPath, testMCPToken, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); status != http.StatusServiceUnavailable {
		t.Errorf("while stopping: %d, want 503", status)
	}
	s.mu.Lock()
	s.stopping = false
	s.mu.Unlock()

	if err := stop(); err != nil {
		t.Fatal(err)
	}
	noMCPGoroutine(t, addr)
	out := logs.String()
	if !strings.Contains(out, `"msg":"mcp listener started","address":"`+addr.String()+`","allowed_origins":0,"tools":14`) {
		t.Errorf("startup not logged:\n%s", out)
	}
	if !strings.Contains(out, `"msg":"mcp tool call","tool":"dif_history","outcome":"ok"`) {
		t.Errorf("tool call not logged:\n%s", out)
	}
	noSecrets(t, out, testMCPToken)
}

func TestMCPEndpointInWatchMode(t *testing.T) {
	mcpEnv(t, testMCPToken)
	dir := t.TempDir()
	ticks := register(t, stepdef.Source, tickSource{})
	writeFlow(t, dir, "ticks.json", "ticks", ticks, nil, nil)
	w := startWatching(t, nil, "--dir", dir, "--mcp-address", "127.0.0.1:0")
	c := newMCPClient(t, w.s)
	addr := w.s.MCPAddr()
	if got, want := c.tools(), withTools("dif_runtime_status", "dif_flow_get", "dif_errors"); !slices.Equal(got, want) {
		t.Errorf("tools without a history = %v, want %v", got, want)
	}
	var status mcpStatus
	c.call("dif_runtime_status", nil, &status)
	if !status.Ready || status.Mode != "watch" || status.History.Kept || status.Reload == nil || status.Reload.Generation != 1 || status.Reload.Result != "ok" ||
		len(status.Flows) != 1 || status.Flows[0].ID != "ticks" || status.RestoreFailures != nil {
		t.Errorf("status = %+v", status)
	}
	await(t, func() bool {
		var flow mcpFlow
		c.call("dif_flow_get", map[string]any{"id": "ticks"}, &flow)
		return flow.State == "started" && flow.Completed > 0
	})
	w.stop()
	noMCPGoroutine(t, addr)
}

func TestMCPEndpointInGatewayMode(t *testing.T) {
	mcpEnv(t, testMCPToken)
	dir := t.TempDir()
	putFlow(t, openStore(t, dir), "broken", "{")
	s, f, stop := startGateway(t, nil, nil, "--mcp-address", "127.0.0.1:0", "--install-dir", dir)
	c := newMCPClient(t, s)
	addr := s.MCPAddr()
	var count atomic.Int64
	counter := register(t, stepdef.Action, countAction{count: &count})
	install(t, f, "installed", flowDoc(t, 0, "installed", "message:manual", nil, []map[string]any{action(counter, nil)}))

	if got, want := c.tools(), withTools("dif_runtime_status", "dif_flow_get", "dif_errors", "dif_flow_install", "dif_flow_control", "dif_flow_uninstall"); !slices.Equal(got, want) {
		t.Errorf("tools = %v, want %v", got, want)
	}
	var status mcpStatus
	c.call("dif_runtime_status", nil, &status)
	if !status.Ready || status.Mode != "gateway" || status.Reload != nil || len(status.Flows) != 1 || status.Flows[0].ID != "installed" ||
		len(status.RestoreFailures) != 1 || status.RestoreFailures[0].ID != "broken" || status.RestoreFailures[0].Stage != "resolve" {
		t.Errorf("status = %+v", status)
	}
	var flow mcpFlow
	text, _ := c.call("dif_flow_get", map[string]any{"id": "installed"}, &flow)
	var ids []string
	for _, st := range flow.Steps {
		ids = append(ids, st.ID+":"+st.Kind+":"+strings.Join(st.Links, ","))
	}
	if flow.State != "started" || strings.Join(ids, " ") != "source:source:action action:action:sink sink:sink:" {
		t.Errorf("flow = %+v (%s)", flow, text)
	}
	if strings.Contains(text, "manual") {
		t.Errorf("dif_flow_get shows the URI of a step: %s", text)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	noMCPGoroutine(t, addr)
}
