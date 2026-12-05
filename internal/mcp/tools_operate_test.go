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
)

// fakeOperator is a FlowOperator of fixed answers that records its calls.
type fakeOperator struct {
	outcome      InstallOutcome
	state        engine.State
	controlErr   error
	warnings     []string
	uninstallErr error
	calls        []string
}

func (f *fakeOperator) Install(_ context.Context, id string, dil []byte, timeout time.Duration) InstallOutcome {
	f.calls = append(f.calls, fmt.Sprintf("install %s %dms %s", id, timeout.Milliseconds(), dil))
	return f.outcome
}

func (f *fakeOperator) Control(_ context.Context, id string, action FlowAction, timeout time.Duration) (engine.State, error) {
	f.calls = append(f.calls, fmt.Sprintf("%s %s %dms", action, id, timeout.Milliseconds()))
	return f.state, f.controlErr
}

func (f *fakeOperator) Uninstall(_ context.Context, id string, timeout time.Duration) ([]string, error) {
	f.calls = append(f.calls, fmt.Sprintf("uninstall %s %dms", id, timeout.Milliseconds()))
	return f.warnings, f.uninstallErr
}

// installedInfo is the flow of a successful install.
func installedInfo() *api.FlowInfo {
	return &api.FlowInfo{ID: "orders", Name: "Orders", Source: "in", Steps: []api.NodeInfo{
		{ID: "in", Kind: "source", Step: "rest", Links: []api.LinkInfo{{Target: "out", Rule: "${header.secret} == 'x'"}},
			Capabilities: []api.Capability{{Kind: "net.listen", Target: "0.0.0.0:9000"}}},
		{ID: "out", Kind: "sink", Step: "log"},
	}}
}

func operatorServer(t *testing.T, op *fakeOperator) *Server {
	t.Helper()
	cfg := allReaders()
	cfg.Operator = op
	return newRuntimeServer(t, cfg)
}

// failure calls a tool that must fail with a structured answer and decodes it.
func failure[T any](t *testing.T, s *Server, name string, args any) T {
	t.Helper()
	res := callTool(t, context.Background(), s, name, args)
	if !res.IsError {
		t.Fatalf("%s succeeded: %s", name, res.Content[0].Text)
	}
	if string(res.StructuredContent) != res.Content[0].Text {
		t.Fatalf("%s: structuredContent %s differs from the text %s", name, res.StructuredContent, res.Content[0].Text)
	}
	var v T
	dec := json.NewDecoder(strings.NewReader(res.Content[0].Text))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("%s: decode %s: %v", name, res.Content[0].Text, err)
	}
	return v
}

func TestOperateToolsRegisteredWithOperator(t *testing.T) {
	operate := []string{toolFlowInstall, toolFlowControl, toolFlowUninstall}
	authoring := newTestServer(t).ToolNames()

	without := newRuntimeServer(t, allReaders())
	for _, name := range operate {
		if slices.Contains(without.ToolNames(), name) || strings.Contains(without.instructions, name) {
			t.Errorf("without an operator, %s is listed or named", name)
		}
	}
	for _, word := range []string{"install", "confirm"} {
		if strings.Contains(without.instructions, word) {
			t.Errorf("without an operator the instructions say %q: %s", word, without.instructions)
		}
	}

	s := operatorServer(t, &fakeOperator{})
	want := slices.Concat(authoring, []string{toolRuntimeStatus, toolFlowGet, toolErrors, toolHistory}, operate)
	if got := s.ToolNames(); !slices.Equal(got, want) {
		t.Errorf("tools = %v, want %v", got, want)
	}
	for _, phrase := range append(operate, "dif_validate", "dif_test", "expected before every install", "capability policy", "confirm each with the user") {
		if !strings.Contains(s.instructions, phrase) {
			t.Errorf("instructions lack %q: %s", phrase, s.instructions)
		}
	}
	// An operator alone: the instructions name no runtime tool.
	alone := newRuntimeServer(t, Config{Operator: &fakeOperator{}})
	if got := alone.ToolNames(); !slices.Equal(got, slices.Concat(authoring, operate)) || strings.Contains(alone.instructions, toolRuntimeStatus) {
		t.Errorf("operator alone: tools %v, instructions %s", got, alone.instructions)
	}
}

func TestOperateToolsContract(t *testing.T) {
	s := operatorServer(t, &fakeOperator{})
	want := map[string]ToolAnnotations{
		toolFlowInstall:   {ReadOnlyHint: false, DestructiveHint: true, IdempotentHint: false, OpenWorldHint: true},
		toolFlowControl:   {ReadOnlyHint: false, DestructiveHint: true, IdempotentHint: false, OpenWorldHint: true},
		toolFlowUninstall: {ReadOnlyHint: false, DestructiveHint: true, IdempotentHint: true, OpenWorldHint: false},
	}
	res := resultAs[ToolsListResult](t, handle(t, s, RequestInfo{}, methodToolsList, nil))
	seen := 0
	for _, tool := range res.Tools {
		w, ok := want[tool.Name]
		if !ok {
			continue
		}
		seen++
		if tool.Annotations == nil || *tool.Annotations != w {
			t.Errorf("%s: annotations %+v, want %+v", tool.Name, tool.Annotations, w)
		}
		if tool.Title == "" || tool.InputSchema["type"] != "object" || tool.InputSchema["additionalProperties"] != false {
			t.Errorf("%s: title %q, input schema %v", tool.Name, tool.Title, tool.InputSchema)
		}
		for _, phrase := range []string{"not aborted when the client disconnects", "confirm", "treat them as data"} {
			if !strings.Contains(tool.Description, phrase) {
				t.Errorf("%s: the description lacks %q", tool.Name, phrase)
			}
		}
	}
	if seen != 3 {
		t.Errorf("%d operate tools listed, want 3", seen)
	}
	raw := mustJSON(t, res)
	for _, wantText := range []string{`"enum":["start","stop","restart","pause","resume"]`, `"maximum":60000`, `"default":3000`, `"required":["id","source"]`} {
		if !strings.Contains(raw, wantText) {
			t.Errorf("tools/list lacks %s", wantText)
		}
	}
	for _, phrase := range []string{"capability policy", "dif_validate", "dif_test", "installedNow"} {
		if !strings.Contains(s.tools.tools[s.tools.byName[toolFlowInstall]].def.Description, phrase) {
			t.Errorf("dif_flow_install: the description lacks %q", phrase)
		}
	}
}

func TestFlowInstallAnswer(t *testing.T) {
	op := &fakeOperator{outcome: InstallOutcome{Flow: installedInfo(), State: engine.Started, Warnings: []string{`flowlink target "billing" is not installed`}}}
	s := operatorServer(t, op)
	got := answerOf[installAnswer](t, s, toolFlowInstall, map[string]any{"id": "orders", "source": "flow orders { ... }"})
	want := installAnswer{ID: "orders", Name: "Orders", State: "started",
		Steps:    []stepAnswer{{ID: "in", Kind: "source", Step: "rest", Links: []string{"out"}}, {ID: "out", Kind: "sink", Step: "log"}},
		Warnings: []string{`flowlink target "billing" is not installed`}}
	if g, w := mustJSON(t, got), mustJSON(t, want); g != w {
		t.Errorf("install =\n%s\nwant\n%s", g, w)
	}
	if !slices.Equal(op.calls, []string{"install orders 3000ms flow orders { ... }"}) {
		t.Errorf("calls = %q", op.calls)
	}
	raw := callTool(t, context.Background(), s, toolFlowInstall, map[string]any{"id": "orders", "source": "x"}).Content[0].Text
	for _, leak := range []string{"secret", "9000", "capabilities"} {
		if strings.Contains(raw, leak) {
			t.Errorf("the install answer shows %q: %s", leak, raw)
		}
	}
}

func TestFlowInstallFailurePerStage(t *testing.T) {
	diagnostic := api.Diagnostic{Code: "unknown-option", Severity: api.SeverityError, Flow: "orders", Step: "in", Option: "prot", Message: `unknown option "prot"`}
	tests := []struct {
		stage   string
		state   engine.State
		ds      []api.Diagnostic
		step    string
		wantNow string
	}{
		{StageResolve, "", []api.Diagnostic{diagnostic}, "", `Nothing changed: nothing is installed under "orders".`},
		{StageResolve, engine.Started, []api.Diagnostic{diagnostic}, "", `Nothing changed: the version installed before still runs under "orders" (started).`},
		{StagePolicy, engine.Paused, []api.Diagnostic{{Code: "capability-denied", Severity: api.SeverityError, Flow: "orders", Step: "in", Message: "net.listen 0.0.0.0:9000 is not granted"}}, "", `still runs under "orders" (paused)`},
		{StageLoad, "", nil, "", `Nothing changed: nothing is installed under "orders".`},
		{StageStop, engine.Started, nil, "", `did not stop in time; it stays installed under "orders" (started)`},
		{StageStart, "", nil, "in", `nothing is installed under "orders" any more`},
		{StageStore, "", nil, "", `could not be stored, so it was stopped and nothing is installed under "orders" any more`},
	}
	for _, tc := range tests {
		t.Run(tc.stage+" "+string(tc.state), func(t *testing.T) {
			op := &fakeOperator{outcome: InstallOutcome{Flow: installedInfo(), State: tc.state, Stage: tc.stage, Diagnostics: tc.ds, Step: tc.step,
				Warnings: []string{"a warning"}, Err: errors.New("it failed")}}
			got := failure[installFailure](t, operatorServer(t, op), toolFlowInstall, map[string]any{"id": "orders", "source": "x"})
			if got.ID != "orders" || got.Stage != tc.stage || got.Error != "it failed" || got.Step != tc.step || !strings.Contains(got.InstalledNow, tc.wantNow) ||
				!slices.Equal(got.Warnings, []string{"a warning"}) {
				t.Errorf("failure = %+v", got)
			}
			if mustJSON(t, got.Diagnostics) != mustJSON(t, cmpOr(tc.ds, []api.Diagnostic{})) {
				t.Errorf("diagnostics = %+v, want %+v", got.Diagnostics, tc.ds)
			}
		})
	}
	// The diagnostics are those of dif_validate, field for field.
	op := &fakeOperator{outcome: InstallOutcome{Stage: StageResolve, Diagnostics: []api.Diagnostic{diagnostic}, Err: errors.New("static validation failed")}}
	raw := callTool(t, context.Background(), operatorServer(t, op), toolFlowInstall, map[string]any{"id": "orders", "source": "x"}).Content[0].Text
	if want := `"diagnostics":[` + mustJSON(t, diagnostic) + `]`; !strings.Contains(raw, want) {
		t.Errorf("answer %s lacks %s", raw, want)
	}
	// Many diagnostics are capped.
	op.outcome.Diagnostics = slices.Repeat([]api.Diagnostic{diagnostic}, 250)
	got := failure[installFailure](t, operatorServer(t, op), toolFlowInstall, map[string]any{"id": "orders", "source": "x"})
	if len(got.Diagnostics) != 200 || !got.DiagnosticsTruncated {
		t.Errorf("%d diagnostics, truncated %v", len(got.Diagnostics), got.DiagnosticsTruncated)
	}
}

func cmpOr[T any](list, empty []T) []T {
	if len(list) == 0 {
		return empty
	}
	return list
}

func TestFlowControlActions(t *testing.T) {
	for _, action := range flowActions {
		t.Run(string(action), func(t *testing.T) {
			op := &fakeOperator{state: engine.Paused}
			got := answerOf[controlAnswer](t, operatorServer(t, op), toolFlowControl, map[string]any{"id": "orders", "action": action, "stopTimeoutMs": 250})
			if got != (controlAnswer{ID: "orders", Action: string(action), State: "paused"}) {
				t.Errorf("answer = %+v", got)
			}
			if want := fmt.Sprintf("%s orders 250ms", action); !slices.Equal(op.calls, []string{want}) {
				t.Errorf("calls = %q, want %q", op.calls, want)
			}
		})
	}
	op := &fakeOperator{controlErr: errors.New("cannot pause: flow is stopped")}
	if got := toolError(t, context.Background(), operatorServer(t, op), toolFlowControl, map[string]any{"id": "orders", "action": "pause"}); got != "cannot pause: flow is stopped" {
		t.Errorf("refused action: %q", got)
	}
}

func TestFlowUninstallAnswer(t *testing.T) {
	op := &fakeOperator{}
	got := answerOf[uninstallAnswer](t, operatorServer(t, op), toolFlowUninstall, map[string]any{"id": "orders"})
	if mustJSON(t, got) != `{"id":"orders","uninstalled":true}` || !slices.Equal(op.calls, []string{"uninstall orders 3000ms"}) {
		t.Errorf("answer %+v, calls %q", got, op.calls)
	}
	partial := `flow "orders" is uninstalled now, but it could not be deleted from the install store: it returns at the next restart: read-only`
	op = &fakeOperator{warnings: []string{partial}}
	got = answerOf[uninstallAnswer](t, operatorServer(t, op), toolFlowUninstall, map[string]any{"id": "orders"})
	if !got.Uninstalled || !slices.Equal(got.Warnings, []string{partial}) {
		t.Errorf("partial uninstall: %+v", got)
	}
	op = &fakeOperator{uninstallErr: errors.New(`flow "orders" did not stop; it stays installed`)}
	if got := toolError(t, context.Background(), operatorServer(t, op), toolFlowUninstall, map[string]any{"id": "orders"}); !strings.Contains(got, "stays installed") {
		t.Errorf("failed uninstall: %q", got)
	}
}

func TestOperateToolsTypedErrors(t *testing.T) {
	notInstalled := &NotInstalledError{ID: "order", Similar: []string{"orders", "orders-out"}}
	stored := &NotInstalledError{ID: "gone", Note: "its stored version could not be deleted, so it returns at the next restart: read-only"}
	tests := []struct {
		name string
		op   *fakeOperator
		tool string
		args map[string]any
		want string
	}{
		{"control of an unknown id", &fakeOperator{controlErr: notInstalled}, toolFlowControl, map[string]any{"id": "order", "action": "start"},
			`flow "order" is not installed in this service; did you mean orders or orders-out?`},
		{"uninstall of an unknown id", &fakeOperator{uninstallErr: notInstalled}, toolFlowUninstall, map[string]any{"id": "order"}, "did you mean orders or orders-out?"},
		{"nothing like it", &fakeOperator{uninstallErr: &NotInstalledError{ID: "x"}}, toolFlowUninstall, map[string]any{"id": "x"},
			`flow "x" is not installed in this service; dif_runtime_status lists the flows`},
		{"still stored", &fakeOperator{uninstallErr: stored}, toolFlowUninstall, map[string]any{"id": "gone"}, "not installed in this service; its stored version could not be deleted, so it returns at the next restart"},
		{"control while stopping", &fakeOperator{controlErr: ErrServiceStopping}, toolFlowControl, map[string]any{"id": "orders", "action": "stop"}, "the service is stopping"},
		{"uninstall while stopping", &fakeOperator{uninstallErr: fmt.Errorf("x: %w", ErrServiceStopping)}, toolFlowUninstall, map[string]any{"id": "orders"}, "the service is stopping"},
		{"install while stopping", &fakeOperator{outcome: InstallOutcome{Err: ErrServiceStopping}}, toolFlowInstall, map[string]any{"id": "orders", "source": "x"}, "the service is stopping"},
		{"install while stopping, at load", &fakeOperator{outcome: InstallOutcome{Stage: StageLoad, Err: ErrServiceStopping}}, toolFlowInstall, map[string]any{"id": "orders", "source": "x"}, "the service is stopping"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := callTool(t, context.Background(), operatorServer(t, tc.op), tc.tool, tc.args)
			if !res.IsError || res.StructuredContent != nil || !strings.Contains(res.Content[0].Text, tc.want) {
				t.Errorf("result %+v, want a plain tool error with %q", res, tc.want)
			}
		})
	}
}

func TestOperateToolsRefuseInvalidArguments(t *testing.T) {
	tests := []struct {
		tool string
		args any
		want string
	}{
		{toolFlowInstall, map[string]any{"source": "x"}, "id is required"},
		{toolFlowInstall, map[string]any{"id": " ", "source": "x"}, "id is required"},
		{toolFlowInstall, map[string]any{"id": "orders"}, "source is required"},
		{toolFlowInstall, map[string]any{"id": "orders", "source": " \n "}, "source is required"},
		{toolFlowInstall, map[string]any{"id": "orders", "source": "x", "path": "orders.dil"}, "accepted: id, source, stopTimeoutMs"},
		{toolFlowInstall, map[string]any{"id": "orders", "source": "x", "stopTimeoutMs": -1}, "between 0 and 60000 milliseconds"},
		{toolFlowInstall, map[string]any{"id": "orders", "source": "x", "stopTimeoutMs": 60001}, "between 0 and 60000 milliseconds"},
		{toolFlowInstall, map[string]any{"id": "orders", "source": "x", "stopTimeoutMs": 1.5}, "accepted: id, source, stopTimeoutMs"},
		{toolFlowControl, map[string]any{"id": "orders"}, "action must be start, stop, restart, pause or resume"},
		{toolFlowControl, map[string]any{"id": "orders", "action": "kill"}, "action must be start, stop, restart, pause or resume"},
		{toolFlowControl, map[string]any{"action": "start"}, "id is required"},
		{toolFlowControl, map[string]any{"id": "orders", "action": "stop", "stopTimeoutMs": "3s"}, "accepted: id, action, stopTimeoutMs"},
		{toolFlowControl, map[string]any{"id": "orders", "action": "stop", "force": true}, "accepted: id, action, stopTimeoutMs"},
		{toolFlowUninstall, map[string]any{}, "id is required"},
		{toolFlowUninstall, map[string]any{"id": "orders", "stopTimeoutMs": 70000}, "between 0 and 60000 milliseconds"},
		{toolFlowUninstall, []any{"orders"}, "accepted: id, stopTimeoutMs"},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%s %v", tc.tool, tc.args), func(t *testing.T) {
			op := &fakeOperator{}
			if got := toolError(t, context.Background(), operatorServer(t, op), tc.tool, tc.args); !strings.Contains(got, tc.want) {
				t.Errorf("error %q, want it to contain %q", got, tc.want)
			}
			if len(op.calls) > 0 {
				t.Errorf("the operator was called: %q", op.calls)
			}
		})
	}
}

func TestOperateStopTimeoutBounds(t *testing.T) {
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"id": "orders"}, "uninstall orders 3000ms"},
		{map[string]any{"id": "orders", "stopTimeoutMs": 0}, "uninstall orders 0ms"},
		{map[string]any{"id": "orders", "stopTimeoutMs": 60000}, "uninstall orders 60000ms"},
	} {
		op := &fakeOperator{}
		answerOf[uninstallAnswer](t, operatorServer(t, op), toolFlowUninstall, tc.args)
		if !slices.Equal(op.calls, []string{tc.want}) {
			t.Errorf("%v: calls %q, want %q", tc.args, op.calls, tc.want)
		}
	}
}

func TestOperateToolsHonourCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	op := &fakeOperator{}
	s := operatorServer(t, op)
	for tool, args := range map[string]any{
		toolFlowInstall:   map[string]any{"id": "orders", "source": "x"},
		toolFlowControl:   map[string]any{"id": "orders", "action": "restart"},
		toolFlowUninstall: map[string]any{"id": "orders"},
	} {
		if got := toolError(t, ctx, s, tool, args); got != "context canceled" {
			t.Errorf("%s after cancellation: %q", tool, got)
		}
	}
	if len(op.calls) > 0 {
		t.Errorf("a cancelled call reached the operator: %q", op.calls)
	}
}
