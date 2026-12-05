package engine

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

type rbAction func(context.Context, message.Message) (message.Message, error)

func (f rbAction) Process(ctx context.Context, m message.Message) (message.Message, error) {
	return f(ctx, m)
}

type rbSink func(context.Context, message.Message) error

func (f rbSink) Consume(ctx context.Context, m message.Message) error { return f(ctx, m) }

type rbRecorder struct {
	mu      sync.Mutex
	seq     int
	records []Transition
}

func (r *rbRecorder) Record(t Transition) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	id := "1." + string(rune('a'+r.seq-1)) + ".0"
	r.records = append(r.records, t)
	return id
}

func TestAutoRollbackReverseOrderWithExactSnapshots(t *testing.T) {
	var order []string
	var seenReserve, seenCharge message.Message

	releaseNode := &flowdef.Node{
		ID:   "release-warehouse",
		Kind: flowdef.Sink,
		URI:  "mock:release",
		Processor: rbSink(func(_ context.Context, m message.Message) error {
			order = append(order, "release-warehouse")
			seenReserve = snapshotValue(m).(message.Message)
			return nil
		}),
	}
	refundNode := &flowdef.Node{
		ID:   "refund-payment",
		Kind: flowdef.Sink,
		URI:  "mock:refund",
		Processor: rbSink(func(_ context.Context, m message.Message) error {
			order = append(order, "refund-payment")
			seenCharge = snapshotValue(m).(message.Message)
			return nil
		}),
	}

	ship := &flowdef.Node{
		ID:   "ship",
		Kind: flowdef.Sink,
		URI:  "mock:ship",
		Processor: rbSink(func(_ context.Context, m message.Message) error {
			m["shipAttempted"] = "yes"
			return errors.New("shipping unavailable")
		}),
	}
	charge := &flowdef.Node{
		ID:   "charge",
		Kind: flowdef.Action,
		URI:  "mock:charge",
		Next: []*flowdef.Node{ship},
		Compensate: &flowdef.Compensation{
			ID:    "undo-charge",
			Route: refundNode,
		},
		Processor: rbAction(func(_ context.Context, m message.Message) (message.Message, error) {
			m["chargeId"] = "CHG-42"
			m["stage"] = "charged"
			return m, nil
		}),
	}
	reserve := &flowdef.Node{
		ID:   "reserve",
		Kind: flowdef.Action,
		URI:  "mock:reserve",
		Next: []*flowdef.Node{charge},
		Compensate: &flowdef.Compensation{
			ID:    "undo-reserve",
			Route: releaseNode,
		},
		Processor: rbAction(func(_ context.Context, m message.Message) (message.Message, error) {
			m["reservationId"] = "RES-88"
			m["stage"] = "reserved"
			return m, nil
		}),
	}
	src := &flowdef.Node{ID: "in", Kind: flowdef.Source, URI: "message", Next: []*flowdef.Node{reserve}}
	flow := &flowdef.Flow{ID: "checkout", Source: src}

	rec := &rbRecorder{}
	r := NewRunner(flow, nil)
	r.SetRecorder(rec)
	if err := r.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer r.Stop()

	msg := message.New("order-1")
	_, err := r.Request(context.Background(), msg)
	if err == nil || !errors.Is(err, err) {
		t.Fatalf("expected failure from ship, got nil")
	}

	// Strict LIFO order: charge compensated before reserve.
	if !slices.Equal(order, []string{"refund-payment", "release-warehouse"}) {
		t.Fatalf("compensation order = %v, want [refund-payment release-warehouse]", order)
	}

	// Reserve's compensation must see exact post-reserve state (no chargeId, stage=="reserved").
	if seenReserve["reservationId"] != "RES-88" || seenReserve["stage"] != "reserved" {
		t.Errorf("reserve comp saw wrong state: reservationId=%v stage=%v", seenReserve["reservationId"], seenReserve["stage"])
	}
	if _, leaked := seenReserve["chargeId"]; leaked {
		t.Errorf("reserve comp should not see chargeId set by later step")
	}
	if seenReserve[RollbackStep] != "reserve" || seenReserve[RollbackFailedStep] != "ship" ||
		seenReserve[RollbackMode] != RollbackModeAuto || seenReserve[RollbackError] != "shipping unavailable" ||
		seenReserve[RollbackTargetState] == "" {
		t.Errorf("reserve comp headers wrong: step=%v failed=%v mode=%v err=%v target=%v",
			seenReserve[RollbackStep], seenReserve[RollbackFailedStep], seenReserve[RollbackMode],
			seenReserve[RollbackError], seenReserve[RollbackTargetState])
	}

	// Charge's compensation must see post-charge state (both reservationId and chargeId, no shipAttempted).
	if seenCharge["chargeId"] != "CHG-42" || seenCharge["reservationId"] != "RES-88" || seenCharge["stage"] != "charged" {
		t.Errorf("charge comp saw wrong state: %+v", seenCharge)
	}
	if _, leaked := seenCharge["shipAttempted"]; leaked {
		t.Errorf("charge comp should not see shipAttempted from failed step")
	}

	// Verify history transitions recorded compensating, compensated, and exchange.rolled_back.
	rec.mu.Lock()
	records := slices.Clone(rec.records)
	rec.mu.Unlock()
	var statuses []string
	for _, tr := range records {
		statuses = append(statuses, tr.Status)
		if tr.Status == StatusCompensating || tr.Status == StatusCompensated {
			if len(tr.Joins) != 1 || tr.Joins[0] == "" {
				t.Errorf("%s transition for %s missing target state in Joins: %+v", tr.Status, tr.Step, tr.Joins)
			}
		}
	}
	if !slices.Contains(statuses, StatusCompensating) || !slices.Contains(statuses, StatusCompensated) {
		t.Fatalf("missing compensating/compensated transitions: %v", statuses)
	}
	if statuses[len(statuses)-1] != StatusExchangeRolledBack {
		t.Fatalf("final status = %q, want %q (all: %v)", statuses[len(statuses)-1], StatusExchangeRolledBack, statuses)
	}
}

func TestManualRollbackSkipsAutoRollback(t *testing.T) {
	compensated := false
	undoNode := &flowdef.Node{
		ID:   "undo",
		Kind: flowdef.Sink,
		URI:  "mock:undo",
		Processor: rbSink(func(_ context.Context, _ message.Message) error {
			compensated = true
			return nil
		}),
	}
	fail := &flowdef.Node{
		ID:   "fail",
		Kind: flowdef.Sink,
		URI:  "mock:fail",
		Processor: rbSink(func(_ context.Context, _ message.Message) error {
			return errors.New("boom")
		}),
	}
	step1 := &flowdef.Node{
		ID:         "step1",
		Kind:       flowdef.Action,
		URI:        "mock:step1",
		Next:       []*flowdef.Node{fail},
		Compensate: &flowdef.Compensation{ID: "c1", Route: undoNode},
		Processor:  rbAction(func(_ context.Context, m message.Message) (message.Message, error) { return m, nil }),
	}
	src := &flowdef.Node{ID: "in", Kind: flowdef.Source, URI: "message", Next: []*flowdef.Node{step1}}
	flow := &flowdef.Flow{ID: "manual-flow", Source: src, Rollback: RollbackModeManual}

	_, err := Run(context.Background(), flow, message.New("hi"))
	if err == nil {
		t.Fatalf("expected error")
	}
	if compensated {
		t.Fatalf("manual mode must not auto-compensate on failure")
	}
}

func TestHandledErrorDoesNotAutoRollback(t *testing.T) {
	compensated := false
	undoNode := &flowdef.Node{
		ID:   "undo",
		Kind: flowdef.Sink,
		URI:  "mock:undo",
		Processor: rbSink(func(_ context.Context, _ message.Message) error {
			compensated = true
			return nil
		}),
	}
	errSink := &flowdef.Node{
		ID:        "err-sink",
		Kind:      flowdef.Sink,
		URI:       "mock:err",
		Processor: rbSink(func(_ context.Context, _ message.Message) error { return nil }),
	}
	fail := &flowdef.Node{
		ID:   "fail",
		Kind: flowdef.Sink,
		URI:  "mock:fail",
		Processor: rbSink(func(_ context.Context, _ message.Message) error {
			return errors.New("handled failure")
		}),
	}
	step1 := &flowdef.Node{
		ID:         "step1",
		Kind:       flowdef.Action,
		URI:        "mock:step1",
		Next:       []*flowdef.Node{fail},
		Compensate: &flowdef.Compensation{ID: "c1", Route: undoNode},
		Processor:  rbAction(func(_ context.Context, m message.Message) (message.Message, error) { return m, nil }),
	}
	src := &flowdef.Node{ID: "in", Kind: flowdef.Source, URI: "message", Next: []*flowdef.Node{step1}}
	flow := &flowdef.Flow{
		ID:     "handled-flow",
		Source: src,
		Error:  &flowdef.ErrorHandler{ID: "err-1", Route: errSink},
	}

	res, err := Run(context.Background(), flow, message.New("hi"))
	if err != nil {
		t.Fatalf("expected handled error, got %v", err)
	}
	if res.Rollback != nil || compensated {
		t.Fatalf("handled failure should not trigger auto rollback")
	}
}

func TestCompensationRetryAndBestEffortUnwind(t *testing.T) {
	var comp2Tries atomic.Int32
	var comp1Ran atomic.Bool

	// comp2 fails all attempts; comp1 fails once then succeeds on retry.
	var comp1Tries atomic.Int32
	undo1 := &flowdef.Node{
		ID:   "undo1",
		Kind: flowdef.Sink,
		URI:  "mock:undo1",
		Processor: rbSink(func(_ context.Context, _ message.Message) error {
			if comp1Tries.Add(1) == 1 {
				return errors.New("transient undo1 error")
			}
			comp1Ran.Store(true)
			return nil
		}),
	}
	undo2 := &flowdef.Node{
		ID:   "undo2",
		Kind: flowdef.Sink,
		URI:  "mock:undo2",
		Processor: rbSink(func(_ context.Context, _ message.Message) error {
			comp2Tries.Add(1)
			return errors.New("permanent undo2 error")
		}),
	}
	fail := &flowdef.Node{
		ID:        "step3",
		Kind:      flowdef.Sink,
		URI:       "mock:step3",
		Processor: rbSink(func(_ context.Context, _ message.Message) error { return errors.New("step3 failed") }),
	}
	step2 := &flowdef.Node{
		ID:   "step2",
		Kind: flowdef.Action,
		URI:  "mock:step2",
		Next: []*flowdef.Node{fail},
		Compensate: &flowdef.Compensation{
			ID:              "c2",
			Route:           undo2,
			Redeliveries:    1,
			RedeliveryDelay: time.Millisecond,
		},
		Processor: rbAction(func(_ context.Context, m message.Message) (message.Message, error) { return m, nil }),
	}
	step1 := &flowdef.Node{
		ID:   "step1",
		Kind: flowdef.Action,
		URI:  "mock:step1",
		Next: []*flowdef.Node{step2},
		Compensate: &flowdef.Compensation{
			ID:              "c1",
			Route:           undo1,
			Redeliveries:    2,
			RedeliveryDelay: time.Millisecond,
			Backoff:         2,
			MaxDelay:        5 * time.Millisecond,
		},
		Processor: rbAction(func(_ context.Context, m message.Message) (message.Message, error) { return m, nil }),
	}
	src := &flowdef.Node{ID: "in", Kind: flowdef.Source, URI: "message", Next: []*flowdef.Node{step1}}
	flow := &flowdef.Flow{ID: "best-effort", Source: src}

	rec := &rbRecorder{}
	r := NewRunner(flow, nil)
	r.SetRecorder(rec)
	if err := r.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer r.Stop()

	_, err := r.Request(context.Background(), message.New("x"))
	if err == nil {
		t.Fatalf("expected error")
	}
	if comp2Tries.Load() != 2 {
		t.Errorf("comp2 tries = %d, want 2 (1 initial + 1 retry)", comp2Tries.Load())
	}
	if !comp1Ran.Load() || comp1Tries.Load() != 2 {
		t.Errorf("comp1 should still run and succeed on retry: ran=%v tries=%d", comp1Ran.Load(), comp1Tries.Load())
	}

	rec.mu.Lock()
	records := slices.Clone(rec.records)
	rec.mu.Unlock()
	last := records[len(records)-1]
	if last.Status != StatusExchangeRollbackFailed {
		t.Fatalf("final status = %q, want %q", last.Status, StatusExchangeRollbackFailed)
	}
}

func TestLocalUndoHookInterleavedWithCompensate(t *testing.T) {
	var order []string
	undo2 := &flowdef.Node{
		ID:   "undo2",
		Kind: flowdef.Sink,
		URI:  "mock:undo2",
		Processor: rbSink(func(_ context.Context, _ message.Message) error {
			order = append(order, "route:step2")
			return nil
		}),
	}
	fail := &flowdef.Node{
		ID:        "step3",
		Kind:      flowdef.Sink,
		URI:       "mock:step3",
		Processor: rbSink(func(_ context.Context, _ message.Message) error { return errors.New("fail") }),
	}
	step2 := &flowdef.Node{
		ID:         "step2",
		Kind:       flowdef.Action,
		URI:        "mock:step2",
		Next:       []*flowdef.Node{fail},
		Compensate: &flowdef.Compensation{ID: "c2", Route: undo2},
		Processor:  rbAction(func(_ context.Context, m message.Message) (message.Message, error) { return m, nil }),
	}
	step1 := &flowdef.Node{
		ID:   "step1",
		Kind: flowdef.Action,
		URI:  "mock:step1",
		Next: []*flowdef.Node{step2},
		Processor: rbAction(func(ctx context.Context, m message.Message) (message.Message, error) {
			if !stepdef.RegisterUndo(ctx, func(context.Context) error {
				order = append(order, "undo:step1")
				return nil
			}) {
				t.Errorf("RegisterUndo returned false")
			}
			return m, nil
		}),
	}
	src := &flowdef.Node{ID: "in", Kind: flowdef.Source, URI: "message", Next: []*flowdef.Node{step1}}
	flow := &flowdef.Flow{ID: "local-undo", Source: src}

	res, err := Run(context.Background(), flow, message.New("x"))
	if err == nil {
		t.Fatalf("expected error")
	}
	if res == nil || res.Rollback == nil || res.Rollback.Compensated != 2 {
		t.Fatalf("unexpected rollback outcome: %+v", res)
	}
	if !slices.Equal(order, []string{"route:step2", "undo:step1"}) {
		t.Fatalf("undo order = %v, want [route:step2 undo:step1]", order)
	}
}

func TestRunnerManualRollbackAndLocate(t *testing.T) {
	var seen []string
	var seenMode string
	undo1 := &flowdef.Node{
		ID:   "undo-1",
		Kind: flowdef.Sink,
		URI:  "mock:undo1",
		Processor: rbSink(func(_ context.Context, m message.Message) error {
			seen = append(seen, "undo-1:"+m["tok"].(string))
			seenMode, _ = m[RollbackMode].(string)
			return nil
		}),
	}
	step1 := &flowdef.Node{
		ID:         "step1",
		Kind:       flowdef.Sink,
		URI:        "mock:step1",
		Compensate: &flowdef.Compensation{ID: "comp-1", Route: undo1},
		Processor:  rbSink(func(_ context.Context, _ message.Message) error { return nil }),
	}
	src := &flowdef.Node{ID: "in", Kind: flowdef.Source, URI: "message", Next: []*flowdef.Node{step1}}
	flow := &flowdef.Flow{ID: "manual-rb", Source: src, Rollback: RollbackModeManual}

	pos, err := Locate(flow, "undo-1")
	if err != nil {
		t.Fatalf("Locate undo-1: %v", err)
	}
	if pos.Compensate != "comp-1" {
		t.Fatalf("Locate undo-1 Compensate = %q, want comp-1", pos.Compensate)
	}

	rec := &rbRecorder{}
	r := NewRunner(flow, nil)
	r.SetRecorder(rec)
	if err := r.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer r.Stop()

	m := message.New("payload")
	m["tok"] = "T-99"
	out, err := r.Rollback(context.Background(), []RollbackFrame{
		{Step: "step1", StateID: "1.0.0", Message: m},
	}, RollbackOptions{ParentState: "1.1.0", Cause: "operator rollback"})
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if out.Mode != RollbackModeManual || out.Compensated != 1 || out.Failed != 0 || out.LastState == "" {
		t.Fatalf("unexpected rollback outcome: %+v", out)
	}
	if !slices.Equal(seen, []string{"undo-1:T-99"}) || seenMode != RollbackModeManual {
		t.Fatalf("seen=%v mode=%q", seen, seenMode)
	}
	rec.mu.Lock()
	last := rec.records[len(rec.records)-1]
	rec.mu.Unlock()
	if last.Status != StatusExchangeRolledBack {
		t.Fatalf("last recorded status = %q, want %q", last.Status, StatusExchangeRolledBack)
	}
}

// TestPermanentCompensationFailureIsNotRetried: a compensation route whose
// step fails transiently is tried 1 + Redeliveries times; one whose step fails
// permanently is tried once.
func TestPermanentCompensationFailureIsNotRetried(t *testing.T) {
	tests := []struct {
		name  string
		err   error
		tries int32
	}{
		{"transient", errors.New("undo failed"), 4},
		{"permanent", stepdef.Permanent(errors.New("undo failed")), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var tries atomic.Int32
			undo := &flowdef.Node{ID: "undo", Kind: flowdef.Sink, URI: "mock:undo",
				Processor: rbSink(func(context.Context, message.Message) error {
					tries.Add(1)
					return tt.err
				})}
			fail := &flowdef.Node{ID: "fail", Kind: flowdef.Sink, URI: "mock:fail",
				Processor: rbSink(func(context.Context, message.Message) error { return errors.New("failed") })}
			step := &flowdef.Node{ID: "step", Kind: flowdef.Action, URI: "mock:step", Next: []*flowdef.Node{fail},
				Compensate: &flowdef.Compensation{ID: "c", Route: undo, Redeliveries: 3, RedeliveryDelay: time.Millisecond},
				Processor:  rbAction(func(_ context.Context, m message.Message) (message.Message, error) { return m, nil })}
			src := &flowdef.Node{ID: "in", Kind: flowdef.Source, URI: "message", Next: []*flowdef.Node{step}}

			r := NewRunner(&flowdef.Flow{ID: "comp", Source: src}, nil)
			r.SetRecorder(&rbRecorder{})
			if err := r.Start(); err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer r.Stop()
			if _, err := r.Request(context.Background(), message.New("x")); err == nil {
				t.Fatal("want an error")
			}
			if got := tries.Load(); got != tt.tries {
				t.Errorf("compensation tries = %d, want %d", got, tt.tries)
			}
		})
	}
}
