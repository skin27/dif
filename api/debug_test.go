package api

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"dif/engine"
	"dif/internal/dilsyntax"
	"dif/message"
)

type testDebugger struct {
	before  func(context.Context, StepEvent) DebugAction
	onError func(context.Context, StepErrorEvent) DebugAction
}

func (d *testDebugger) BeforeStep(ctx context.Context, ev StepEvent) DebugAction {
	if d.before != nil {
		return d.before(ctx, ev)
	}
	return DebugAction{Kind: DebugStepNext}
}

func (d *testDebugger) OnStepError(ctx context.Context, ev StepErrorEvent) DebugAction {
	if d.onError != nil {
		return d.onError(ctx, ev)
	}
	return DebugAction{Kind: DebugStepNext}
}

func TestTraceFlowWithOptionsTestAndMocks(t *testing.T) {
	path := filepath.Join("testdata", "testing", "orders_test.dil")
	prepared, err := PrepareProgram(context.Background(), []ProgramSource{{Name: path, Path: path}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("PrepareProgram failed: %v", err)
	}

	// 1. Trace using declarative test name (selects flow "orders", uses its input + mocks hermetically).
	flowID, res, tr, err := prepared.TraceFlowWithOptions(context.Background(), TraceOptions{
		TestName: "approves charged order",
	})
	if err != nil {
		t.Fatalf("TraceFlowWithOptions(--test) failed: %v", err)
	}
	if flowID != "orders" {
		t.Fatalf("flowID = %q, want orders", flowID)
	}
	if res.Message[Body] != "order ORD-100: APPROVED" || res.Message["receipt"] != "rcpt-42" {
		t.Fatalf("unexpected result message: %+v", res.Message)
	}
	if len(tr.Snapshot()) == 0 {
		t.Fatal("expected non-empty step trace")
	}

	// 2. Override body + mock on top of test.
	_, res, _, err = prepared.TraceFlowWithOptions(context.Background(), TraceOptions{
		TestName: "approves charged order",
		Body:     `{"id":"ORD-999","amount":10}`,
		HasBody:  true,
		Mocks:    []DebugMock{{Step: "chargePayment", Body: "OVERRIDE", HasBody: true}},
	})
	if err != nil {
		t.Fatalf("TraceFlowWithOptions override failed: %v", err)
	}
	if res.Message[Body] != "order ORD-999: OVERRIDE" {
		t.Fatalf("body = %v, want order ORD-999: OVERRIDE", res.Message[Body])
	}

	// 3. Explicit error mock triggers error route cleanly without touching network.
	_, res, _, err = prepared.TraceFlowWithOptions(context.Background(), TraceOptions{
		FlowID:  "orders",
		Body:    `{"id":"ORD-777"}`,
		HasBody: true,
		Mocks:   []DebugMock{{Step: "chargePayment", Error: "simulated timeout"}},
	})
	if err != nil {
		t.Fatalf("expected error route to handle mock error, got %v", err)
	}
	if res.Err == nil || !strings.Contains(res.Err.Error(), "simulated timeout") {
		t.Fatalf("expected handled error with simulated timeout, got %v", res.Err)
	}
	if res.Message[Body] != "order ORD-777 failed: simulated timeout" {
		t.Fatalf("unexpected error route body: %v", res.Message[Body])
	}

	// 4. Unknown test name lists available tests.
	if _, _, _, err := prepared.TraceFlowWithOptions(context.Background(), TraceOptions{TestName: "missing"}); err == nil || !strings.Contains(err.Error(), "approves charged order") {
		t.Fatalf("expected helpful unknown-test error, got %v", err)
	}
}

func TestDebugFlowHermeticAndInteractive(t *testing.T) {
	path := filepath.Join("testdata", "testing", "orders_test.dil")
	prepared, err := PrepareProgram(context.Background(), []ProgramSource{{Name: path, Path: path}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("PrepareProgram failed: %v", err)
	}

	// Unmocked external https step is rejected before construction.
	if _, _, _, err := prepared.DebugFlow(context.Background(), DebugOptions{FlowID: "orders"}, &testDebugger{}); err == nil || !strings.Contains(err.Error(), "chargePayment") || !strings.Contains(err.Error(), "net.connect") {
		t.Fatalf("expected unmocked capability error for chargePayment, got %v", err)
	}

	// Hermetic debug with --test and message mutation before formatReply.
	var seen []string
	dbg := &testDebugger{
		before: func(_ context.Context, ev StepEvent) DebugAction {
			seen = append(seen, ev.StepID)
			if ev.StepID == "formatReply" {
				m := ev.Message.Copy()
				m[Body] = "MANUALLY-APPROVED"
				return DebugAction{Kind: DebugContinue, Message: m}
			}
			return DebugAction{Kind: DebugStepNext}
		},
	}
	flowID, res, tr, err := prepared.DebugFlow(context.Background(), DebugOptions{
		TestName: "approves charged order",
	}, dbg)
	if err != nil {
		t.Fatalf("DebugFlow failed: %v", err)
	}
	if flowID != "orders" {
		t.Fatalf("flowID = %q, want orders", flowID)
	}
	if res.Message[Body] != "order ORD-100: MANUALLY-APPROVED" {
		t.Fatalf("body = %v, want order ORD-100: MANUALLY-APPROVED", res.Message[Body])
	}
	if !slices.Equal(seen, []string{"extractId", "chargePayment", "markProcessed", "formatReply", "done"}) {
		t.Fatalf("seen = %v", seen)
	}
	if len(tr.Snapshot()) != 5 {
		t.Fatalf("expected 5 trace steps, got %d", len(tr.Snapshot()))
	}

	// Error mock fires OnStepError before entering error route.
	var sawErrorStep string
	errDbg := &testDebugger{
		onError: func(_ context.Context, ev StepErrorEvent) DebugAction {
			sawErrorStep = ev.StepID
			return DebugAction{Kind: DebugContinue}
		},
	}
	_, res, _, err = prepared.DebugFlow(context.Background(), DebugOptions{
		TestName: "handles payment gateway timeout",
	}, errDbg)
	if err != nil {
		t.Fatalf("DebugFlow error-route test failed: %v", err)
	}
	if sawErrorStep != "chargePayment" {
		t.Fatalf("sawErrorStep = %q, want chargePayment", sawErrorStep)
	}
	if res.Message["fallback"] != "true" {
		t.Fatalf("expected fallback header true, got %+v", res.Message)
	}
}

func TestStepSourceContext(t *testing.T) {
	path := filepath.Join("testdata", "testing", "orders_test.dil")
	prepared, err := PrepareProgram(context.Background(), []ProgramSource{{Name: path, Path: path}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("PrepareProgram failed: %v", err)
	}

	sc, ok := prepared.StepSourceContext("orders", "chargePayment", 2)
	if !ok {
		t.Fatal("expected StepSourceContext to find chargePayment in imported orders.dil")
	}
	if !strings.HasSuffix(filepath.ToSlash(sc.File), "orders.dil") {
		t.Fatalf("unexpected file %q", sc.File)
	}
	if sc.Line != 9 {
		t.Fatalf("line = %d, want 9", sc.Line)
	}
	if len(sc.Lines) != 5 {
		t.Fatalf("expected 5 context lines (7..11), got %d: %+v", len(sc.Lines), sc.Lines)
	}
	foundTarget := false
	for _, ln := range sc.Lines {
		if ln.Number == sc.Line && strings.Contains(ln.Text, "chargePayment") {
			foundTarget = true
		}
	}
	if !foundTarget {
		t.Fatalf("target line missing chargePayment: %+v", sc.Lines)
	}

	// Unknown step returns false.
	if _, ok := prepared.StepSourceContext("orders", "noSuchStep", 2); ok {
		t.Fatal("expected false for unknown step")
	}

	// DIL JSON has no source context.
	dilSrc := `flow plain {
  message:plain as src
  -> passthrough as done
}`
	jsonData, err := dilsyntax.Compile("plain.dil", []byte(dilSrc))
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	jsonProg, err := PrepareProgram(context.Background(), []ProgramSource{{Name: "plain.json", Data: jsonData}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("PrepareProgram(json) failed: %v", err)
	}
	if _, ok := jsonProg.StepSourceContext("plain", "done", 2); ok {
		t.Fatal("expected false for DIL JSON flow")
	}
}

func TestFlowDebugMethod(t *testing.T) {
	src := `flow greet {
  message:greet as src
  -> setbody(language: "simple", expression: "${uppercase(${body})}") as upper
  -> passthrough as done
}`
	f, err := LoadBytes([]byte(src), nil)
	if err != nil {
		t.Fatalf("LoadBytes failed: %v", err)
	}
	var steps []string
	res, tr, err := f.Debug(context.Background(), message.New("hi"), &testDebugger{
		before: func(_ context.Context, ev StepEvent) DebugAction {
			steps = append(steps, ev.StepID)
			return DebugAction{Kind: DebugStepNext}
		},
	})
	if err != nil {
		t.Fatalf("Flow.Debug failed: %v", err)
	}
	if res.Message[Body] != "HI" || !slices.Equal(steps, []string{"upper", "done"}) || len(tr.Snapshot()) != 2 {
		t.Fatalf("unexpected Flow.Debug output: body=%v steps=%v trace=%d", res.Message[Body], steps, len(tr.Snapshot()))
	}

	// Abort propagates ErrDebugAborted.
	_, _, err = f.Debug(context.Background(), message.New("hi"), &testDebugger{
		before: func(_ context.Context, _ StepEvent) DebugAction {
			return DebugAction{Kind: DebugAbort}
		},
	})
	if !errors.Is(err, engine.ErrDebugAborted) {
		t.Fatalf("expected ErrDebugAborted, got %v", err)
	}
}
