package engine_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"dif/engine"
	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

type funcAction func(context.Context, message.Message) (message.Message, error)

func (f funcAction) Process(ctx context.Context, m message.Message) (message.Message, error) {
	return f(ctx, m)
}

type funcSink func(context.Context, message.Message) error

func (f funcSink) Consume(ctx context.Context, m message.Message) error {
	return f(ctx, m)
}

type parallelFanOut struct {
	count int
}

func (p parallelFanOut) Route(_ context.Context, m message.Message) ([]stepdef.Route, error) {
	routes := make([]stepdef.Route, p.count)
	for i := range p.count {
		c := m.Copy()
		c["branch"] = i
		routes[i] = stepdef.Route{Next: i, Message: c}
	}
	return routes, nil
}

func (parallelFanOut) ParallelPolicy() stepdef.ParallelPolicy {
	return stepdef.ParallelPolicy{Parallel: true, MaxConcurrency: 4}
}

type recordDebugger struct {
	before  func(context.Context, engine.StepEvent) engine.DebugAction
	onError func(context.Context, engine.StepErrorEvent) engine.DebugAction
}

func (d *recordDebugger) BeforeStep(ctx context.Context, ev engine.StepEvent) engine.DebugAction {
	if d.before != nil {
		return d.before(ctx, ev)
	}
	return engine.DebugAction{Kind: engine.DebugStepNext}
}

func (d *recordDebugger) OnStepError(ctx context.Context, ev engine.StepErrorEvent) engine.DebugAction {
	if d.onError != nil {
		return d.onError(ctx, ev)
	}
	return engine.DebugAction{Kind: engine.DebugStepNext}
}

func TestWithDebuggerAndFrom(t *testing.T) {
	if engine.DebuggerFrom(nil) != nil {
		t.Fatal("expected nil debugger from nil context")
	}
	if engine.DebuggerFrom(context.Background()) != nil {
		t.Fatal("expected nil debugger from plain context")
	}
	dbg := &recordDebugger{}
	if engine.WithDebugger(context.Background(), nil) == nil {
		t.Fatal("WithDebugger(ctx, nil) returned nil")
	}
	ctx := engine.WithDebugger(nil, dbg)
	if engine.DebuggerFrom(ctx) != dbg {
		t.Fatal("DebuggerFrom did not return attached debugger")
	}
}

func TestDebuggerBeforeStepAndMessageReplacement(t *testing.T) {
	var sinkBody any
	sink := &flowdef.Node{
		ID:   "sink1",
		Kind: flowdef.Sink,
		URI:  "sink:out",
		Processor: funcSink(func(_ context.Context, m message.Message) error {
			sinkBody = m[message.Body]
			return nil
		}),
	}
	act := &flowdef.Node{
		ID:   "act1",
		Kind: flowdef.Action,
		URI:  "action:append",
		Processor: funcAction(func(_ context.Context, m message.Message) (message.Message, error) {
			m[message.Body] = m[message.Body].(string) + "-processed"
			return m, nil
		}),
		Next: []*flowdef.Node{sink},
	}
	src := &flowdef.Node{
		ID:   "src1",
		Kind: flowdef.Source,
		URI:  "message:in",
		Next: []*flowdef.Node{act},
	}
	flow := &flowdef.Flow{ID: "demo", Source: src}

	var seen []string
	var seenFlowID string
	var seenTrails [][]string
	dbg := &recordDebugger{
		before: func(_ context.Context, ev engine.StepEvent) engine.DebugAction {
			seen = append(seen, ev.StepID)
			seenFlowID = ev.FlowID
			seenTrails = append(seenTrails, slices.Clone(ev.Trail))
			if ev.StepID == "act1" {
				// Replace body before act1 runs.
				m := ev.Message.Copy()
				m[message.Body] = "injected"
				return engine.DebugAction{Kind: engine.DebugStepNext, Message: m}
			}
			return engine.DebugAction{Kind: engine.DebugContinue}
		},
	}

	res, err := engine.Run(engine.WithDebugger(context.Background(), dbg), flow, message.New("orig"))
	if err != nil {
		t.Fatalf("engine.Run failed: %v", err)
	}
	if seenFlowID != "demo" {
		t.Fatalf("FlowID = %q, want demo", seenFlowID)
	}
	if !slices.Equal(seen, []string{"act1", "sink1"}) {
		t.Fatalf("seen steps = %v, want [act1 sink1]", seen)
	}
	if !slices.Equal(seenTrails[0], []string{"source:src1"}) || !slices.Equal(seenTrails[1], []string{"source:src1", "action:act1"}) {
		t.Fatalf("unexpected trails: %v", seenTrails)
	}
	if res.Message[message.Body] != "injected-processed" || sinkBody != "injected-processed" {
		t.Fatalf("body = %v (sink=%v), want injected-processed", res.Message[message.Body], sinkBody)
	}
}

func TestDebuggerAbortStopsBeforeExecution(t *testing.T) {
	executed := false
	act := &flowdef.Node{
		ID:   "act1",
		Kind: flowdef.Action,
		URI:  "action:never",
		Processor: funcAction(func(_ context.Context, m message.Message) (message.Message, error) {
			executed = true
			return m, nil
		}),
	}
	errRouteRan := false
	errNode := &flowdef.Node{
		ID:   "errStep",
		Kind: flowdef.Action,
		URI:  "action:err",
		Processor: funcAction(func(_ context.Context, m message.Message) (message.Message, error) {
			errRouteRan = true
			return m, nil
		}),
	}
	flow := &flowdef.Flow{
		ID:     "abort-demo",
		Source: &flowdef.Node{ID: "src", Kind: flowdef.Source, URI: "message:in", Next: []*flowdef.Node{act}},
		Error:  &flowdef.ErrorHandler{ID: "eh", Route: errNode},
	}

	dbg := &recordDebugger{
		before: func(_ context.Context, _ engine.StepEvent) engine.DebugAction {
			return engine.DebugAction{Kind: engine.DebugAbort}
		},
	}

	_, err := engine.Run(engine.WithDebugger(context.Background(), dbg), flow, message.New("hi"))
	if !errors.Is(err, engine.ErrDebugAborted) || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected ErrDebugAborted / context.Canceled, got %v", err)
	}
	if executed {
		t.Fatal("step should not execute after DebugAbort")
	}
	if errRouteRan {
		t.Fatal("error route should not run on DebugAbort")
	}
}

func TestDebuggerOnStepErrorAfterRetriesAndErrorRoute(t *testing.T) {
	var calls int
	failNode := &flowdef.Node{
		ID:   "flaky",
		Kind: flowdef.Action,
		URI:  "action:flaky",
		Processor: funcAction(func(_ context.Context, _ message.Message) (message.Message, error) {
			calls++
			return nil, errors.New("boom")
		}),
	}
	errStep := &flowdef.Node{
		ID:   "recover",
		Kind: flowdef.Action,
		URI:  "action:recover",
		Processor: funcAction(func(_ context.Context, m message.Message) (message.Message, error) {
			m[message.Body] = "recovered:" + m[message.Body].(string)
			return m, nil
		}),
	}
	flow := &flowdef.Flow{
		ID:     "err-demo",
		Source: &flowdef.Node{ID: "src", Kind: flowdef.Source, URI: "message:in", Next: []*flowdef.Node{failNode}},
		Error:  &flowdef.ErrorHandler{ID: "eh", Redeliveries: 2, Route: errStep},
	}

	var events []string
	var errEvent engine.StepErrorEvent
	dbg := &recordDebugger{
		before: func(_ context.Context, ev engine.StepEvent) engine.DebugAction {
			events = append(events, "before:"+ev.StepID)
			return engine.DebugAction{Kind: engine.DebugStepNext}
		},
		onError: func(_ context.Context, ev engine.StepErrorEvent) engine.DebugAction {
			events = append(events, "error:"+ev.StepID)
			errEvent = ev
			m := ev.Message.Copy()
			m[message.Body] = "patched"
			return engine.DebugAction{Kind: engine.DebugStepNext, Message: m}
		},
	}

	res, err := engine.Run(engine.WithDebugger(context.Background(), dbg), flow, message.New("init"))
	if err != nil {
		t.Fatalf("expected handled error, got %v", err)
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3 (1 + 2 redeliveries)", calls)
	}
	if errEvent.StepID != "flaky" || errEvent.Attempts != 3 || errEvent.Err == nil || errEvent.Err.Error() != "boom" {
		t.Fatalf("unexpected StepErrorEvent: %+v", errEvent)
	}
	if !slices.Equal(events, []string{"before:flaky", "error:flaky", "before:recover"}) {
		t.Fatalf("events = %v, want [before:flaky error:flaky before:recover]", events)
	}
	if res.Message[message.Body] != "recovered:patched" {
		t.Fatalf("final body = %v, want recovered:patched", res.Message[message.Body])
	}
}

func TestDebuggerAbortOnStepErrorSkipsErrorRoute(t *testing.T) {
	errRouteRan := false
	failNode := &flowdef.Node{
		ID:   "bad",
		Kind: flowdef.Action,
		URI:  "action:bad",
		Processor: funcAction(func(_ context.Context, _ message.Message) (message.Message, error) {
			return nil, errors.New("kaput")
		}),
	}
	errStep := &flowdef.Node{
		ID:   "recover",
		Kind: flowdef.Action,
		URI:  "action:recover",
		Processor: funcAction(func(_ context.Context, m message.Message) (message.Message, error) {
			errRouteRan = true
			return m, nil
		}),
	}
	flow := &flowdef.Flow{
		ID:     "err-abort",
		Source: &flowdef.Node{ID: "src", Kind: flowdef.Source, URI: "message:in", Next: []*flowdef.Node{failNode}},
		Error:  &flowdef.ErrorHandler{ID: "eh", Route: errStep},
	}
	dbg := &recordDebugger{
		onError: func(_ context.Context, _ engine.StepErrorEvent) engine.DebugAction {
			return engine.DebugAction{Kind: engine.DebugAbort}
		},
	}
	_, err := engine.Run(engine.WithDebugger(context.Background(), dbg), flow, message.New("x"))
	if !errors.Is(err, engine.ErrDebugAborted) {
		t.Fatalf("expected ErrDebugAborted, got %v", err)
	}
	if errRouteRan {
		t.Fatal("error route must not run when OnStepError aborts")
	}
}

func TestDebuggerParallelRouterSerializationAndAbort(t *testing.T) {
	makeBranch := func(id string) *flowdef.Node {
		return &flowdef.Node{
			ID:   id,
			Kind: flowdef.Action,
			URI:  "action:" + id,
			Processor: funcAction(func(_ context.Context, m message.Message) (message.Message, error) {
				return m, nil
			}),
		}
	}
	router := &flowdef.Node{
		ID:        "fanout",
		Kind:      flowdef.Router,
		URI:       "router:parallel",
		Processor: parallelFanOut{count: 4},
		Next:      []*flowdef.Node{makeBranch("b0"), makeBranch("b1"), makeBranch("b2"), makeBranch("b3")},
	}
	flow := &flowdef.Flow{
		ID:     "par",
		Source: &flowdef.Node{ID: "src", Kind: flowdef.Source, URI: "message:in", Next: []*flowdef.Node{router}},
	}

	var active atomic.Int32
	var maxActive atomic.Int32
	var calls atomic.Int32
	dbg := &recordDebugger{
		before: func(_ context.Context, _ engine.StepEvent) engine.DebugAction {
			cur := active.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			calls.Add(1)
			active.Add(-1)
			return engine.DebugAction{Kind: engine.DebugContinue}
		},
	}

	if _, err := engine.Run(engine.WithDebugger(context.Background(), dbg), flow, message.New("go")); err != nil {
		t.Fatalf("parallel run failed: %v", err)
	}
	if maxActive.Load() > 1 {
		t.Fatalf("concurrent debugger callbacks detected: maxActive=%d", maxActive.Load())
	}
	if calls.Load() != 5 { // fanout + 4 branches
		t.Fatalf("calls = %d, want 5", calls.Load())
	}

	// Abort from one parallel branch stops execution cleanly.
	abortDbg := &recordDebugger{
		before: func(_ context.Context, ev engine.StepEvent) engine.DebugAction {
			if ev.StepID == "b1" {
				return engine.DebugAction{Kind: engine.DebugAbort}
			}
			return engine.DebugAction{Kind: engine.DebugContinue}
		},
	}
	if _, err := engine.Run(engine.WithDebugger(context.Background(), abortDbg), flow, message.New("go")); !errors.Is(err, engine.ErrDebugAborted) {
		t.Fatalf("expected ErrDebugAborted from parallel branch, got %v", err)
	}
}

func TestRunnerDebug(t *testing.T) {
	act := &flowdef.Node{
		ID:   "step1",
		Kind: flowdef.Action,
		URI:  "action:echo",
		Processor: funcAction(func(_ context.Context, m message.Message) (message.Message, error) {
			m[message.Body] = "ok:" + m[message.Body].(string)
			return m, nil
		}),
	}
	flow := &flowdef.Flow{
		ID:     "runner-debug",
		Source: &flowdef.Node{ID: "src", Kind: flowdef.Source, URI: "message:in", Next: []*flowdef.Node{act}},
	}
	r := engine.NewRunner(flow, nil)
	var visited []string
	dbg := &recordDebugger{
		before: func(_ context.Context, ev engine.StepEvent) engine.DebugAction {
			visited = append(visited, ev.StepID)
			return engine.DebugAction{Kind: engine.DebugStepNext}
		},
	}
	res, tr, err := r.Debug(context.Background(), message.New("hello"), dbg)
	if err != nil {
		t.Fatalf("Runner.Debug failed: %v", err)
	}
	if res.Message[message.Body] != "ok:hello" {
		t.Fatalf("body = %v, want ok:hello", res.Message[message.Body])
	}
	if !slices.Equal(visited, []string{"step1"}) || len(tr.Snapshot()) != 1 {
		t.Fatalf("visited=%v trace=%+v", visited, tr.Snapshot())
	}
}
