package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"dif/api"
	"dif/engine"
	flowimpl "dif/flows/impl"
	"dif/internal/channels"
)

// fakeFlows is a FlowReader of a fixed state.
type fakeFlows struct {
	state RuntimeState
	flows map[string]FlowState
}

func (f *fakeFlows) Status(context.Context) RuntimeState { return f.state }
func (f *fakeFlows) Flow(_ context.Context, id string) (FlowState, bool) {
	st, ok := f.flows[id]
	return st, ok
}

// fakeErrors is an ErrorReader of fixed records.
type fakeErrors []api.ErrorRecord

func (f fakeErrors) Errors(_ context.Context, flow, group string) []api.ErrorRecord {
	var out []api.ErrorRecord
	for _, r := range f {
		if (flow == "" || r.Flow == flow) && (group == "" || r.Group == group) {
			out = append(out, r)
		}
	}
	return out
}

// fakeHistory is a HistorySearcher that calls a function.
type fakeHistory func(ctx context.Context, f api.HistoryFilter, last int) ([]api.HistoryTransition, error)

func (f fakeHistory) History(ctx context.Context, filter api.HistoryFilter, last int) ([]api.HistoryTransition, error) {
	return f(ctx, filter, last)
}

var testTime = time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

func testFlows() *fakeFlows {
	started := engine.FlowStatus{ID: "orders-in", Group: "orders", State: engine.Started, Since: testTime, Completed: 7, Failed: 1, Source: "running",
		DurationNanos: int64(70 * time.Millisecond), MaxDurationNanos: int64(20 * time.Millisecond), LastDurationNanos: int64(5 * time.Millisecond),
		LastCompleted: testTime.Add(time.Minute), LastFailed: testTime.Add(2 * time.Minute)}
	stopped := engine.FlowStatus{ID: "orders-out", State: engine.Stopped, Source: "failed"}
	info := &api.FlowInfo{ID: "orders-in", Name: "Orders in", Integration: "orders", Source: "in", Steps: []api.NodeInfo{
		{ID: "in", Kind: "source", Step: "rest", Links: []api.LinkInfo{{Target: "check", Rule: "${header.secret} == 'x'"}},
			Processor:    &flowimpl.ProcessorInfo{},
			Capabilities: []api.Capability{{Kind: "fs.read", Target: "/very/secret/path"}}},
		{ID: "check", Kind: "sink", Step: "log", Links: []api.LinkInfo{}},
	}}
	return &fakeFlows{
		state: RuntimeState{Ready: true, Started: true, Mode: ModeGateway, Active: 2, Queued: 3,
			Flows: []engine.FlowStatus{started, stopped},
			Channels: api.ChannelStatus{Queues: []channels.QueueStatus{{Name: "orders", Durable: true, Waiting: 3}},
				Topics: []channels.TopicStatus{{Name: "events", Subscriptions: 1}}, Stores: []api.StoreStatus{{Name: "seen", Keys: 4}}, JournalBytes: 99},
			RestoreFailures: []RestoreFailure{{ID: "old", Stage: "load", Error: "unknown step"}},
			Reload:          &ReloadState{Generation: 2, Result: "ok"}, // not watch mode: not shown
		},
		flows: map[string]FlowState{
			"orders-in":  {Status: started, Info: info},
			"orders-out": {Status: stopped, Failure: "source failed: connection refused"},
		},
	}
}

func testErrors(n int) fakeErrors {
	var out fakeErrors
	for i := range n {
		out = append(out, api.ErrorRecord{Time: testTime.Add(time.Duration(i) * time.Second), Flow: "orders-in", Group: "orders", Step: "check",
			Class: "*errors.errorString", Error: fmt.Sprintf("failure %d", i), Outcome: engine.OutcomeFailed, MessageID: fmt.Sprintf("m%d", i)})
	}
	return out
}

func newRuntimeServer(t *testing.T, cfg Config) *Server {
	t.Helper()
	cfg.Version = "9.9.9"
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

// callTool calls a tool through Handle and returns its result; it checks that
// a successful result carries the same JSON as structuredContent and text.
func callTool(t *testing.T, ctx context.Context, s *Server, name string, args any) ToolCallResult {
	t.Helper()
	params := map[string]any{"name": name}
	if args != nil {
		params["arguments"] = args
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	resp, _ := s.Handle(ctx, &Request{JSONRPC: JSONRPCVersion, ID: json.RawMessage("1"), Method: methodToolsCall, Params: raw}, RequestInfo{})
	if resp.Error != nil {
		t.Fatalf("%s: protocol error %d %s", name, resp.Error.Code, resp.Error.Message)
	}
	res, ok := resp.Result.(ToolCallResult)
	if !ok || len(res.Content) != 1 {
		t.Fatalf("%s: result %#v", name, resp.Result)
	}
	if !res.IsError && string(res.StructuredContent) != res.Content[0].Text {
		t.Errorf("%s: structuredContent %s differs from the text %s", name, res.StructuredContent, res.Content[0].Text)
	}
	return res
}

// answerOf calls a tool that must succeed and decodes its answer.
func answerOf[T any](t *testing.T, s *Server, name string, args any) T {
	t.Helper()
	res := callTool(t, context.Background(), s, name, args)
	if res.IsError {
		t.Fatalf("%s: tool error %s", name, res.Content[0].Text)
	}
	var v T
	dec := json.NewDecoder(strings.NewReader(res.Content[0].Text))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("%s: decode %s: %v", name, res.Content[0].Text, err)
	}
	return v
}

// toolError calls a tool that must fail and returns its message.
func toolError(t *testing.T, ctx context.Context, s *Server, name string, args any) string {
	t.Helper()
	res := callTool(t, ctx, s, name, args)
	if !res.IsError {
		t.Fatalf("%s(%v) succeeded: %s", name, args, res.Content[0].Text)
	}
	return res.Content[0].Text
}

func allReaders() Config {
	return Config{Flows: testFlows(), Errors: testErrors(3), History: fakeHistory(func(context.Context, api.HistoryFilter, int) ([]api.HistoryTransition, error) {
		return nil, nil
	})}
}

func TestRuntimeToolsRegisteredPerReader(t *testing.T) {
	authoring := newTestServer(t).ToolNames()
	tests := []struct {
		name string
		cfg  Config
		want []string
	}{
		{"none", Config{}, nil},
		{"flows", Config{Flows: testFlows()}, []string{toolRuntimeStatus, toolFlowGet}},
		{"errors", Config{Errors: testErrors(0)}, []string{toolErrors}},
		{"all", allReaders(), []string{toolRuntimeStatus, toolFlowGet, toolErrors, toolHistory}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newRuntimeServer(t, tc.cfg)
			if got := s.ToolNames(); !slices.Equal(got, append(slices.Clone(authoring), tc.want...)) {
				t.Errorf("tools = %v, want the authoring tools and %v", got, tc.want)
			}
			hasRuntime := strings.Contains(s.instructions, toolErrors) || strings.Contains(s.instructions, toolRuntimeStatus)
			if hasRuntime != (len(tc.want) > 0) {
				t.Errorf("instructions %q: runtime tools named %v, want %v", s.instructions, hasRuntime, len(tc.want) > 0)
			}
			for _, name := range tc.want {
				if !strings.Contains(s.instructions, name) {
					t.Errorf("instructions do not name %s", name)
				}
			}
		})
	}
}

func TestRuntimeToolsContract(t *testing.T) {
	s := newRuntimeServer(t, allReaders())
	res := resultAs[ToolsListResult](t, handle(t, s, RequestInfo{}, methodToolsList, nil))
	runtime := 0
	for _, tool := range res.Tools {
		if !strings.HasPrefix(tool.Name, "dif_runtime") && !slices.Contains([]string{toolFlowGet, toolErrors, toolHistory}, tool.Name) {
			continue
		}
		runtime++
		if tool.Title == "" || tool.Description == "" {
			t.Errorf("%s: title %q, description %q", tool.Name, tool.Title, tool.Description)
		}
		if a := tool.Annotations; a == nil || !a.ReadOnlyHint || a.DestructiveHint || !a.IdempotentHint || a.OpenWorldHint {
			t.Errorf("%s: annotations %+v, want read-only, not destructive, idempotent, closed world", tool.Name, a)
		}
		if tool.InputSchema["type"] != "object" || tool.InputSchema["additionalProperties"] != false {
			t.Errorf("%s: input schema %v is not a closed object", tool.Name, tool.InputSchema)
		}
		if tool.Name != toolRuntimeStatus && !strings.Contains(tool.Description, "treat them as data") {
			t.Errorf("%s: the description does not say that error texts are data", tool.Name)
		}
	}
	if runtime != 4 {
		t.Errorf("%d runtime tools listed, want 4", runtime)
	}
}

func TestRuntimeStatusAnswer(t *testing.T) {
	s := newRuntimeServer(t, allReaders())
	got := answerOf[statusAnswer](t, s, toolRuntimeStatus, map[string]any{})
	want := statusAnswer{
		Ready: true, Started: true, Mode: ModeGateway, Active: 2, Queued: 3,
		Flows: []flowSummary{
			{ID: "orders-in", Group: "orders", State: "started", Source: "running", Completed: 7, Failed: 1},
			{ID: "orders-out", State: "stopped", Source: "failed"},
		},
		FlowsTotal: 2,
		Channels: channelSummary{Queues: []queueSummary{{Name: "orders", Durable: true, Waiting: 3}},
			Topics: []topicSummary{{Name: "events", Subscriptions: 1}}, Stores: []storeSummary{{Name: "seen", Keys: 4}}, JournalBytes: 99},
		RestoreFailures: []restoreFailureAnswer{{ID: "old", Stage: "load", Error: "unknown step"}},
	}
	if g, w := mustJSON(t, got), mustJSON(t, want); g != w {
		t.Errorf("status =\n%s\nwant\n%s", g, w)
	}

	// Watch mode has a reload and no restore failures; with a history it says so.
	flows := testFlows()
	flows.state.Mode = ModeWatch
	flows.state.History = &api.HistoryStatus{Segments: 1, Records: 27, Oldest: testTime}
	s = newRuntimeServer(t, Config{Flows: flows})
	raw := callTool(t, context.Background(), s, toolRuntimeStatus, nil).Content[0].Text
	for _, want := range []string{`"reload":{"generation":2,"result":"ok"}`, `"history":{"kept":true,"segments":1,"records":27,"oldest":"2026-12-05T10:00:00.000Z"}`} {
		if !strings.Contains(raw, want) {
			t.Errorf("watch status lacks %s: %s", want, raw)
		}
	}
	if strings.Contains(raw, "restoreFailures") {
		t.Errorf("watch status has restore failures: %s", raw)
	}
	flows.state.Mode, flows.state.History = ModeFiles, nil
	raw = callTool(t, context.Background(), s, toolRuntimeStatus, nil).Content[0].Text
	if strings.Contains(raw, "reload") || !strings.Contains(raw, `"history":{"kept":false}`) {
		t.Errorf("files status: %s", raw)
	}
}

func TestRuntimeListsAreCapped(t *testing.T) {
	flows := testFlows()
	flows.state.Flows = nil
	for i := range 250 {
		flows.state.Flows = append(flows.state.Flows, engine.FlowStatus{ID: fmt.Sprintf("f%03d", i), State: engine.Started})
		flows.state.Channels.Queues = append(flows.state.Channels.Queues, channels.QueueStatus{Name: fmt.Sprintf("q%03d", i)})
	}
	s := newRuntimeServer(t, Config{Flows: flows, Errors: testErrors(300)})
	status := answerOf[statusAnswer](t, s, toolRuntimeStatus, nil)
	if len(status.Flows) != 200 || status.FlowsTotal != 250 || !status.FlowsTruncated || status.Flows[0].ID != "f000" {
		t.Errorf("flows: %d listed of %d, truncated %v", len(status.Flows), status.FlowsTotal, status.FlowsTruncated)
	}
	if len(status.Channels.Queues) != 200 || !status.Channels.Truncated {
		t.Errorf("queues: %d listed, truncated %v", len(status.Channels.Queues), status.Channels.Truncated)
	}

	tests := []struct {
		args      map[string]any
		listed    int
		first     string
		truncated bool
	}{
		{nil, 50, "failure 250", true},
		{map[string]any{"last": 200}, 200, "failure 100", true},
		{map[string]any{"last": 1}, 1, "failure 299", true},
		{map[string]any{"flow": "none"}, 0, "", false},
	}
	for _, tc := range tests {
		got := answerOf[errorsAnswer](t, s, toolErrors, tc.args)
		if len(got.Errors) != tc.listed || got.Truncated != tc.truncated || len(got.Errors) > 0 && got.Errors[0].Error != tc.first {
			t.Errorf("errors %v: %d listed, truncated %v, total %d", tc.args, len(got.Errors), got.Truncated, got.Total)
		}
		if tc.listed > 0 && got.Total != 300 {
			t.Errorf("errors %v: total %d, want 300", tc.args, got.Total)
		}
	}
}

func TestRuntimeToolsRefuseInvalidArguments(t *testing.T) {
	s := newRuntimeServer(t, allReaders())
	tests := []struct {
		tool string
		args any
		want string
	}{
		{toolRuntimeStatus, map[string]any{"verbose": true}, "accepted: no arguments"},
		{toolFlowGet, map[string]any{}, "id is required"},
		{toolFlowGet, map[string]any{"id": "  "}, "id is required"},
		{toolFlowGet, map[string]any{"id": "orders-in", "steps": true}, "accepted: id"},
		{toolErrors, map[string]any{"last": 0}, "between 1 and 200"},
		{toolErrors, map[string]any{"last": 201}, "between 1 and 200"},
		{toolErrors, map[string]any{"last": "5"}, "accepted: flow, group, last"},
		{toolErrors, map[string]any{"flows": "x"}, "accepted: flow, group, last"},
		{toolErrors, []any{1}, "accepted: flow, group, last"},
		{toolHistory, map[string]any{"since": "yesterday"}, "since must be a duration"},
		{toolHistory, map[string]any{"since": "-5m"}, "since must be a duration"},
		{toolHistory, map[string]any{"status": []string{"failed", ""}}, "none empty"},
		{toolHistory, map[string]any{"status": slices.Repeat([]string{"failed"}, 21)}, "at most 20"},
		{toolHistory, map[string]any{"last": 1000}, "between 1 and 200"},
		{toolHistory, map[string]any{"where": map[string]any{"body": "x"}}, "accepted: message, correlation, flow, step, status, since, last"},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%s %v", tc.tool, tc.args), func(t *testing.T) {
			if got := toolError(t, context.Background(), s, tc.tool, tc.args); !strings.Contains(got, tc.want) {
				t.Errorf("error %q, want it to contain %q", got, tc.want)
			}
		})
	}
}

func TestFlowGet(t *testing.T) {
	s := newRuntimeServer(t, allReaders())
	got := answerOf[flowAnswer](t, s, toolFlowGet, map[string]any{"id": "orders-in"})
	want := flowAnswer{ID: "orders-in", Name: "Orders in", Integration: "orders", Group: "orders", State: "started", Source: "running",
		Since: "2026-12-05T10:00:00.000Z", Completed: 7, Failed: 1, ProcessingMs: 70, MaxDurationMs: 20, LastDurationMs: 5,
		LastCompleted: "2026-12-05T10:01:00.000Z", LastFailed: "2026-12-05T10:02:00.000Z",
		Steps: []stepAnswer{{ID: "in", Kind: "source", Step: "rest", Links: []string{"check"}}, {ID: "check", Kind: "sink", Step: "log"}},
	}
	for _, r := range testErrors(3) {
		want.RecentErrors = append(want.RecentErrors, errorOf(r))
	}
	if g, w := mustJSON(t, got), mustJSON(t, want); g != w {
		t.Errorf("flow =\n%s\nwant\n%s", g, w)
	}
	raw := callTool(t, context.Background(), s, toolFlowGet, map[string]any{"id": "orders-in"}).Content[0].Text
	for _, leak := range []string{"secret", "header", "processor", "capabilities"} {
		if strings.Contains(raw, leak) {
			t.Errorf("dif_flow_get shows %q: %s", leak, raw)
		}
	}

	// A flow of a program has no steps, and says why its source failed.
	out := answerOf[flowAnswer](t, s, toolFlowGet, map[string]any{"id": "orders-out"})
	if out.Failure != "source failed: connection refused" || out.Steps != nil || out.RecentErrors != nil || out.Since != "" {
		t.Errorf("orders-out = %+v", out)
	}

	// Only the five most recent errors.
	s = newRuntimeServer(t, Config{Flows: testFlows(), Errors: testErrors(12)})
	got = answerOf[flowAnswer](t, s, toolFlowGet, map[string]any{"id": "orders-in"})
	if len(got.RecentErrors) != 5 || got.RecentErrors[4].Error != "failure 11" {
		t.Errorf("recent errors = %+v", got.RecentErrors)
	}
}

func TestFlowGetUnknownFlowSuggests(t *testing.T) {
	s := newRuntimeServer(t, allReaders())
	tests := []struct{ id, want string }{
		{"orders-i", `flow "orders-i" is not running in this service; did you mean orders-in?`},
		{"orders", "did you mean orders-in or orders-out?"},
		{"payments", "dif_runtime_status lists the flows"},
	}
	for _, tc := range tests {
		if got := toolError(t, context.Background(), s, toolFlowGet, map[string]any{"id": tc.id}); !strings.Contains(got, tc.want) {
			t.Errorf("unknown %s: %q, want %q", tc.id, got, tc.want)
		}
	}
}

func TestHistorySearch(t *testing.T) {
	var asked api.HistoryFilter
	var askedLast int
	transitions := []api.HistoryTransition{
		{ID: "a", Exec: "a", Flow: "orders-in", Step: "in", Status: "received", Time: testTime, MessageID: "m1", Link: -1},
		{ID: "b", Parent: "a", Exec: "a", Flow: "orders-in", Step: "check", Status: "failed", Time: testTime, Duration: 1500 * time.Millisecond,
			Error: "refused", ErrorClass: "*errors.errorString", MessageID: "m1", Changes: []api.HistoryChange{{Key: "body"}}, Link: -1},
	}
	s := newRuntimeServer(t, Config{History: fakeHistory(func(_ context.Context, f api.HistoryFilter, last int) ([]api.HistoryTransition, error) {
		asked, askedLast = f, last
		return transitions, nil
	})})
	before := time.Now()
	got := answerOf[historyAnswer](t, s, toolHistory, map[string]any{"message": "m1", "correlation": "c1", "flow": "orders-in", "step": "check",
		"status": []string{"failed"}, "since": "15m", "last": 1})
	if askedLast != 2 || asked.MessageID != "m1" || asked.CorrelationID != "c1" || asked.Flow != "orders-in" || asked.Step != "check" ||
		!slices.Equal(asked.Status, []string{"failed"}) || asked.Changes || asked.Where != nil {
		t.Errorf("searched %+v for the last %d", asked, askedLast)
	}
	if since := before.Add(-15 * time.Minute); asked.Since.Before(since.Add(-time.Second)) || asked.Since.After(since.Add(time.Second)) {
		t.Errorf("since = %v, want about %v", asked.Since, since)
	}
	want := historyAnswer{Truncated: true, Transitions: []transitionAnswer{{Time: "2026-12-05T10:00:00.000Z", Flow: "orders-in", Step: "check", Status: "failed",
		DurationMs: 1500, ID: "b", Parent: "a", Exec: "a", MessageID: "m1", Error: "refused", ErrorClass: "*errors.errorString"}}}
	if g, w := mustJSON(t, got), mustJSON(t, want); g != w {
		t.Errorf("history =\n%s\nwant\n%s", g, w)
	}

	got = answerOf[historyAnswer](t, s, toolHistory, nil)
	if askedLast != 51 || len(got.Transitions) != 2 || got.Truncated {
		t.Errorf("default search: last %d asked, %d listed, truncated %v", askedLast, len(got.Transitions), got.Truncated)
	}
}

func TestHistorySearchDeadline(t *testing.T) {
	blocking := fakeHistory(func(ctx context.Context, _ api.HistoryFilter, _ int) ([]api.HistoryTransition, error) {
		<-ctx.Done()
		return nil, fmt.Errorf("history: %w", ctx.Err())
	})
	s := newRuntimeServer(t, Config{History: blocking})
	s.historyDeadline = 20 * time.Millisecond
	got := toolError(t, context.Background(), s, toolHistory, nil)
	if !strings.Contains(got, "could not be searched in time; narrow the search") {
		t.Errorf("deadline: %q", got)
	}

	failing := fakeHistory(func(context.Context, api.HistoryFilter, int) ([]api.HistoryTransition, error) {
		return nil, errors.New("open /var/lib/dif/history/0001.seg: permission denied")
	})
	s = newRuntimeServer(t, Config{History: failing})
	if got := toolError(t, context.Background(), s, toolHistory, nil); got != "the history could not be read" {
		t.Errorf("failure: %q, want no detail of the files", got)
	}
}

func TestRuntimeToolsHonourCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	searched := make(chan struct{})
	cfg := allReaders()
	cfg.History = fakeHistory(func(ctx context.Context, _ api.HistoryFilter, _ int) ([]api.HistoryTransition, error) {
		close(searched)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	s := newRuntimeServer(t, cfg)
	done := make(chan Response, 1)
	go func() {
		resp, _ := s.Handle(ctx, &Request{JSONRPC: JSONRPCVersion, ID: json.RawMessage("1"), Method: methodToolsCall,
			Params: json.RawMessage(`{"name":"dif_history"}`)}, RequestInfo{})
		done <- resp
	}()
	<-searched
	cancel()
	select {
	case resp := <-done:
		res, ok := resp.Result.(ToolCallResult)
		if !ok || !res.IsError || res.Content[0].Text != "context canceled" {
			t.Errorf("cancelled search: %+v", resp)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a cancelled search did not end")
	}
	for tool, args := range map[string]any{toolRuntimeStatus: nil, toolFlowGet: map[string]any{"id": "orders-in"}, toolErrors: nil} {
		if got := toolError(t, ctx, s, tool, args); got != "context canceled" {
			t.Errorf("%s after cancellation: %q", tool, got)
		}
	}
}
