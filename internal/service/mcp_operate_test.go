package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"dif/engine"
	stepdef "dif/steps/definition"
)

// The answers of the operate tools, as far as these tests read them.
type (
	mcpInstalled struct {
		ID, Name, State string
		Steps           []struct{ ID, Kind, Step string }
		Warnings        []string
	}
	mcpInstallFailure struct {
		ID, Error, Stage, Step, InstalledNow string
		Diagnostics                          []struct{ Code, Severity, Flow, Step, Option, Message string }
	}
	mcpControlled  struct{ ID, Action, State string }
	mcpUninstalled struct {
		ID          string
		Uninstalled bool
		Warnings    []string
	}
)

var operateTools = []string{"dif_flow_install", "dif_flow_control", "dif_flow_uninstall"}

// toolResult is a tools/call result as the wire carries it.
type toolResult struct {
	Content []struct {
		Text string `json:"text"`
	} `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent"`
	IsError           bool            `json:"isError"`
}

// callResult calls a tool and returns its result, or the JSON-RPC error of a
// protocol error. It does not touch the test, so goroutines may call it.
func (c *mcpClient) callResult(name string, args any) (toolResult, *struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}, error) {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	if err != nil {
		return toolResult{}, nil, err
	}
	req, err := http.NewRequest(http.MethodPost, c.base+mcpPath, strings.NewReader(string(body)))
	if err != nil {
		return toolResult{}, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testMCPToken)
	resp, err := c.http.Do(req)
	if err != nil {
		return toolResult{}, nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Result toolResult `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return toolResult{}, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return toolResult{}, out.Error, fmt.Errorf("status %d", resp.StatusCode)
	}
	return out.Result, out.Error, nil
}

// failed calls a tool that must fail with a structured answer, which must
// equal its text, and decodes it into v.
func (c *mcpClient) failed(name string, args any, v any) string {
	c.t.Helper()
	res, rpcErr, err := c.callResult(name, args)
	if err != nil || rpcErr != nil || len(res.Content) != 1 {
		c.t.Fatalf("%s: %+v %+v %v", name, res, rpcErr, err)
	}
	text := res.Content[0].Text
	if !res.IsError || string(res.StructuredContent) != text {
		c.t.Fatalf("%s: isError %v, structuredContent %s, text %s", name, res.IsError, res.StructuredContent, text)
	}
	if err := json.Unmarshal(res.StructuredContent, v); err != nil {
		c.t.Fatal(err)
	}
	return text
}

// unknownTool asserts that calling name is the protocol error of a tool the
// endpoint does not have.
func (c *mcpClient) unknownTool(name string, args any) {
	c.t.Helper()
	_, rpcErr, err := c.callResult(name, args)
	if err != nil || rpcErr == nil || rpcErr.Code != -32602 || !strings.Contains(rpcErr.Message, "unknown tool") {
		c.t.Errorf("%s: %+v %v, want the protocol error of an unknown tool", name, rpcErr, err)
	}
}

// operated is a flow that ticks into a counter, for the operate tools.
func operated(t *testing.T, id string, version int) ([]byte, *atomic.Int64) {
	t.Helper()
	var count atomic.Int64
	counter := register(t, stepdef.Action, countAction{count: &count})
	ticks := register(t, stepdef.Source, tickSource{})
	return flowDoc(t, version, id, ticks, nil, []map[string]any{action(counter, nil)}), &count
}

// ticking waits until count grows, so that the flow runs.
func ticking(t *testing.T, count *atomic.Int64) {
	t.Helper()
	before := count.Load()
	await(t, func() bool { return count.Load() > before })
}

func TestMCPOperateRoundTrip(t *testing.T) {
	mcpEnv(t, testMCPToken)
	logs := &lockedBuffer{}
	s, f, stop := startGateway(t, logs, nil, "--mcp-address", "127.0.0.1:0")
	c := newMCPClient(t, s)
	if got, want := c.tools(), withTools("dif_runtime_status", "dif_flow_get", "dif_errors", "dif_flow_install", "dif_flow_control", "dif_flow_uninstall"); !slices.Equal(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
	doc, count := operated(t, "orders", 0)

	var installed mcpInstalled
	c.call("dif_flow_install", map[string]any{"id": "orders", "source": string(doc)}, &installed)
	var steps []string
	for _, st := range installed.Steps {
		steps = append(steps, st.ID+":"+st.Kind)
	}
	if installed.ID != "orders" || installed.State != "started" || strings.Join(steps, " ") != "source:source action:action sink:sink" {
		t.Errorf("install = %+v", installed)
	}
	ticking(t, count)

	var status mcpStatus
	c.call("dif_runtime_status", nil, &status)
	if len(status.Flows) != 1 || status.Flows[0].ID != "orders" || status.Flows[0].State != "started" {
		t.Errorf("status = %+v", status)
	}
	var flow mcpFlow
	c.call("dif_flow_get", map[string]any{"id": "orders"}, &flow)
	if flow.State != "started" || len(flow.Steps) != 3 {
		t.Errorf("flow = %+v", flow)
	}

	for _, tc := range []struct {
		action string
		want   engine.State
	}{
		{"pause", engine.Paused}, {"resume", engine.Started}, {"stop", engine.Stopped}, {"start", engine.Started}, {"restart", engine.Started},
	} {
		var got mcpControlled
		c.call("dif_flow_control", map[string]any{"id": "orders", "action": tc.action, "stopTimeoutMs": 500}, &got)
		if got != (mcpControlled{ID: "orders", Action: tc.action, State: string(tc.want)}) || stateOf(f, "orders").State != tc.want {
			t.Errorf("%s: %+v, registry %s, want %s", tc.action, got, stateOf(f, "orders").State, tc.want)
		}
		if tc.want == engine.Stopped {
			// An action the state does not allow is refused with the reason.
			if text, isError := c.call("dif_flow_control", map[string]any{"id": "orders", "action": "pause"}, nil); !isError || text != "cannot pause: flow is stopped" {
				t.Errorf("pause of a stopped flow: %v %q", isError, text)
			}
		}
	}
	ticking(t, count)

	var removed mcpUninstalled
	c.call("dif_flow_uninstall", map[string]any{"id": "orders"}, &removed)
	if removed.ID != "orders" || !removed.Uninstalled || removed.Warnings != nil {
		t.Errorf("uninstall = %+v", removed)
	}
	if _, ok := f.Get("orders"); ok {
		t.Error("the flow is still installed")
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}

	out := logs.String()
	if !strings.Contains(out, `"msg":"mcp endpoint installs, controls and uninstalls flows"`) {
		t.Errorf("startup does not say the endpoint operates:\n%s", out)
	}
	for _, action := range []string{"install", "pause", "resume", "stop", "start", "restart", "uninstall"} {
		if !strings.Contains(out, `"msg":"mcp flow call","via":"mcp","action":"`+action+`","flow":"orders","outcome":"ok","duration_ms":`) {
			t.Errorf("no audit line of %s:\n%s", action, out)
		}
	}
	if !strings.Contains(out, `"msg":"mcp flow call","via":"mcp","action":"pause","flow":"orders","outcome":"failed"`) {
		t.Errorf("no audit line of the refused pause:\n%s", out)
	}
	var source struct {
		DIL struct {
			Integrations struct {
				Integration struct {
					Flows struct {
						Flow struct {
							Steps struct {
								Step []struct{ URI string }
							}
						}
					}
				}
			}
		}
	}
	if err := json.Unmarshal(doc, &source); err != nil {
		t.Fatal(err)
	}
	for _, st := range source.DIL.Integrations.Integration.Flows.Flow.Steps.Step {
		if strings.Contains(out, st.URI) {
			t.Errorf("the log shows the step uri %q", st.URI)
		}
	}
	noSecrets(t, out, testMCPToken)
}

func TestMCPInstallFailures(t *testing.T) {
	mcpEnv(t, testMCPToken)
	logs := &lockedBuffer{}
	s, f, stop := startGateway(t, logs, nil, "--mcp-address", "127.0.0.1:0")
	c := newMCPClient(t, s)
	doc, count := operated(t, "orders", 0)
	c.call("dif_flow_install", map[string]any{"id": "orders", "source": string(doc)}, nil)
	ticking(t, count)

	// A document that does not validate changes nothing: the version
	// installed before still runs.
	invalid := flowDoc(t, 1, "orders", "message:manual", nil, []map[string]any{step("bad", "nosuchstep", nil)})
	var failure mcpInstallFailure
	c.failed("dif_flow_install", map[string]any{"id": "orders", "source": string(invalid)}, &failure)
	if failure.Stage != "resolve" || len(failure.Diagnostics) != 1 || failure.Diagnostics[0].Code != "unknown-step" || failure.Diagnostics[0].Step != "bad" ||
		failure.Diagnostics[0].Flow != "orders" || !strings.Contains(failure.InstalledNow, `the version installed before still runs under "orders" (started)`) {
		t.Errorf("invalid document: %+v", failure)
	}
	if stateOf(f, "orders").State != engine.Started {
		t.Error("the installed version does not run any more")
	}
	ticking(t, count)

	// A document whose flow has another id than the call.
	other, _ := operated(t, "payments", 0)
	failure = mcpInstallFailure{}
	c.failed("dif_flow_install", map[string]any{"id": "orders", "source": string(other)}, &failure)
	if failure.Stage != "resolve" || !strings.Contains(failure.Error, `configured flow id "orders" does not match flow id "payments"`) || !strings.Contains(failure.InstalledNow, "still runs") {
		t.Errorf("another id: %+v", failure)
	}
	if _, ok := f.Get("payments"); ok {
		t.Error("the flow of another id is installed")
	}

	// A new version that does not start leaves nothing installed.
	failing := register(t, stepdef.Source, controlledSource{startupError: true})
	failure = mcpInstallFailure{}
	c.failed("dif_flow_install", map[string]any{"id": "orders", "source": string(flowDoc(t, 2, "orders", failing, nil, nil))}, &failure)
	if failure.Stage != "start" || failure.Step != "source" || !strings.Contains(failure.InstalledNow, `nothing is installed under "orders" any more`) {
		t.Errorf("start failure: %+v", failure)
	}
	if _, ok := f.Get("orders"); ok {
		t.Error("a flow that did not start is installed")
	}

	// Uninstall and control of ids that are not installed name the ids that
	// look like them.
	c.call("dif_flow_install", map[string]any{"id": "orders-in", "source": string(flowDoc(t, 0, "orders-in", "message:manual", nil, nil))}, nil)
	if text, isError := c.call("dif_flow_uninstall", map[string]any{"id": "orders"}, nil); !isError || text != `flow "orders" is not installed in this service; did you mean orders-in?` {
		t.Errorf("uninstall of an id not installed: %v %q", isError, text)
	}
	if text, isError := c.call("dif_flow_control", map[string]any{"id": "payments", "action": "start"}, nil); !isError || !strings.HasSuffix(text, "dif_runtime_status lists the flows") {
		t.Errorf("control of an id not installed: %v %q", isError, text)
	}
	if text, isError := c.call("dif_flow_install", map[string]any{"id": "orders", "source": "x", "stopTimeoutMs": 60001}, nil); !isError || !strings.Contains(text, "between 0 and 60000") {
		t.Errorf("a stop timeout out of range: %v %q", isError, text)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	for _, want := range []string{
		`"action":"install","flow":"orders","outcome":"failed","stage":"resolve"`,
		`"action":"install","flow":"orders","outcome":"failed","stage":"start"`,
		`"action":"uninstall","flow":"orders","outcome":"not_installed"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %s:\n%s", want, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, `"mcp flow call"`) && (strings.Contains(line, "nosuchstep") || strings.Contains(line, "unknown") || strings.Contains(line, "error")) {
			t.Errorf("the audit line shows the document or a diagnostic: %s", line)
		}
	}
}

func TestMCPInstallOutsidePolicy(t *testing.T) {
	mcpEnv(t, testMCPToken)
	s, f, stop := startGateway(t, nil, nil, "--mcp-address", "127.0.0.1:0", "--sandbox")
	c := newMCPClient(t, s)
	writer := flowDoc(t, 0, "writer", "message:manual", nil, []map[string]any{action("file:"+filepath.Join(t.TempDir(), "outbox"), nil)})
	var failure mcpInstallFailure
	c.failed("dif_flow_install", map[string]any{"id": "writer", "source": string(writer)}, &failure)
	if failure.Stage != "policy" || len(failure.Diagnostics) != 1 || failure.Diagnostics[0].Code != "not-permitted" || failure.Diagnostics[0].Step != "action" ||
		failure.InstalledNow != `Nothing changed: nothing is installed under "writer".` {
		t.Errorf("outside the policy: %+v", failure)
	}
	if _, ok := f.Get("writer"); ok {
		t.Error("a flow outside the policy is installed")
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestMCPInstallsSideBySide(t *testing.T) {
	mcpEnv(t, testMCPToken)
	s, f, stop := startGateway(t, nil, nil, "--mcp-address", "127.0.0.1:0")
	c := newMCPClient(t, s)
	const n = 6
	docs := make([][]byte, n)
	for i := range n {
		docs[i], _ = operated(t, fmt.Sprintf("flow-%d", i), 0)
	}
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Go(func() {
			id := fmt.Sprintf("flow-%d", i)
			res, rpcErr, err := c.callResult("dif_flow_install", map[string]any{"id": id, "source": string(docs[i])})
			switch {
			case err != nil:
				errs <- err
			case rpcErr != nil || res.IsError:
				errs <- fmt.Errorf("%s: %+v %+v", id, rpcErr, res)
			}
			if _, _, err := c.callResult("dif_flow_control", map[string]any{"id": id, "action": "restart"}); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if ids := f.ids(); len(ids) != n {
		t.Errorf("installed %v, want %d flows", ids, n)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestMCPUninstallStillStored(t *testing.T) {
	mcpEnv(t, testMCPToken)
	s, f, stop := startGateway(t, nil, nil, "--mcp-address", "127.0.0.1:0")
	store := &memoryStore{flows: map[string][]byte{}}
	f.store = store // before any operation, from the goroutine that makes them
	c := newMCPClient(t, s)
	doc, _ := operated(t, "kept", 0)
	c.call("dif_flow_install", map[string]any{"id": "kept", "source": string(doc)}, nil)
	store.fail(nil, errors.New("read-only"))
	var removed mcpUninstalled
	c.call("dif_flow_uninstall", map[string]any{"id": "kept"}, &removed)
	if !removed.Uninstalled || len(removed.Warnings) != 1 || !strings.Contains(removed.Warnings[0], "uninstalled now, but it could not be deleted from the install store: it returns at the next restart: read-only") {
		t.Errorf("partial uninstall: %+v", removed)
	}
	if _, ok := f.Get("kept"); ok || !store.has("kept") {
		t.Error("the flow is still installed, or no longer stored")
	}
	text, isError := c.call("dif_flow_uninstall", map[string]any{"id": "kept"}, nil)
	if !isError || !strings.Contains(text, `flow "kept" is not installed in this service; its stored version could not be deleted, so it returns at the next restart: read-only`) {
		t.Errorf("uninstall of a stored id: %v %q", isError, text)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestMCPInstallSurvivesRestart(t *testing.T) {
	mcpEnv(t, testMCPToken)
	dir := t.TempDir()
	doc, _ := operated(t, "durable", 0)
	run := func(call func(c *mcpClient)) {
		t.Helper()
		s, _, stop := startGateway(t, nil, nil, "--mcp-address", "127.0.0.1:0", "--install-dir", dir)
		call(newMCPClient(t, s))
		if err := stop(); err != nil {
			t.Fatal(err)
		}
	}
	flows := func(c *mcpClient) []string {
		var status mcpStatus
		c.call("dif_runtime_status", nil, &status)
		var ids []string
		for _, fl := range status.Flows {
			ids = append(ids, fl.ID+":"+fl.State)
		}
		return ids
	}
	run(func(c *mcpClient) {
		c.call("dif_flow_install", map[string]any{"id": "durable", "source": string(doc)}, nil)
		c.call("dif_flow_control", map[string]any{"id": "durable", "action": "stop"}, nil)
	})
	run(func(c *mcpClient) {
		if got := flows(c); !slices.Equal(got, []string{"durable:started"}) {
			t.Errorf("after a restart: %v, want the flow back, started", got)
		}
		c.call("dif_flow_uninstall", map[string]any{"id": "durable"}, nil)
	})
	run(func(c *mcpClient) {
		if got := flows(c); len(got) != 0 {
			t.Errorf("after an uninstall and a restart: %v, want none", got)
		}
	})
}

func TestMCPReadOnlyEndpoints(t *testing.T) {
	mcpEnv(t, testMCPToken)
	t.Run("gateway with --mcp-read-only", func(t *testing.T) {
		logs := &lockedBuffer{}
		s, f, stop := startGateway(t, logs, nil, "--mcp-address", "127.0.0.1:0", "--mcp-read-only")
		c := newMCPClient(t, s)
		if got, want := c.tools(), withTools("dif_runtime_status", "dif_flow_get", "dif_errors"); !slices.Equal(got, want) {
			t.Errorf("tools = %v, want %v", got, want)
		}
		doc, _ := operated(t, "orders", 0)
		c.unknownTool("dif_flow_install", map[string]any{"id": "orders", "source": string(doc)})
		install(t, f, "orders", doc)
		c.unknownTool("dif_flow_control", map[string]any{"id": "orders", "action": "stop"})
		c.unknownTool("dif_flow_uninstall", map[string]any{"id": "orders"})
		if stateOf(f, "orders").State != engine.Started {
			t.Error("a read-only endpoint changed a flow")
		}
		if err := stop(); err != nil {
			t.Fatal(err)
		}
		if out := logs.String(); !strings.Contains(out, `"msg":"mcp endpoint is read-only: --mcp-read-only"`) || strings.Contains(out, "mcp flow call") {
			t.Errorf("log:\n%s", out)
		}
	})
	t.Run("file mode", func(t *testing.T) {
		var started atomic.Bool
		source := register(t, stepdef.Source, startedSource{&started})
		path := writeFlow(t, t.TempDir(), "flow.json", "flow", source, nil, nil)
		logs := &lockedBuffer{}
		s := New(options(t, "--file", path, "--mcp-address", "127.0.0.1:0", "--shutdown-timeout=2s"), logs)
		cancel, done := startService(t, s)
		await(t, func() bool { ready, _, _, _ := s.snapshot(); return ready })
		c := newMCPClient(t, s)
		if got, want := c.tools(), withTools("dif_runtime_status", "dif_flow_get", "dif_errors"); !slices.Equal(got, want) {
			t.Errorf("tools = %v, want %v", got, want)
		}
		for _, name := range operateTools {
			c.unknownTool(name, map[string]any{"id": "flow", "action": "stop"})
		}
		cancel()
		if err := finish(t, done); err != nil {
			t.Fatal(err)
		}
		if out := logs.String(); !strings.Contains(out, `"msg":"mcp endpoint is read-only: only a gateway installs flows"`) {
			t.Errorf("log:\n%s", out)
		}
	})
}
