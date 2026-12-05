package engine

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
)

// stuckFlow returns a started flow id whose only step blocks until the
// returned release is closed, whatever its context says, and waits until a
// message is in that step.
func stuckFlow(t *testing.T, e *Engine, id string) (release chan struct{}) {
	t.Helper()
	s := stubbornAction{make(chan struct{}), make(chan struct{})}
	f := flow(nil)
	f.ID = id
	f.Source.Next[0].Processor = s
	r := NewRunner(f, nil)
	must(t, e.Add(r))
	must(t, r.Start())
	must(t, r.Send(message.New("work")))
	<-s.entered
	return s.release
}

func TestShutdownContext(t *testing.T) {
	tests := []struct {
		name    string
		flows   []string // registered flows
		started []string // flows started before the shutdown
		paused  []string // started flows paused before the shutdown
	}{
		{"no flows", nil, nil, nil},
		{"no running flow", []string{"flow1", "flow2"}, nil, nil},
		{"running flows", []string{"flow1", "flow2", "flow3"}, []string{"flow1", "flow2"}, []string{"flow2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := New()
			for _, id := range tt.flows {
				must(t, e.Add(newFlow(id, nil)))
			}
			for _, id := range tt.started {
				must(t, e.StartFlow(id))
			}
			for _, id := range tt.paused {
				must(t, e.PauseFlow(id))
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for call := 1; call <= 2; call++ { // a second call finds nothing to stop
				must(t, e.ShutdownContext(ctx))
				if got, all := len(e.ListFlows(Stopped)), len(e.ListFlows("")); got != all {
					t.Fatalf("call %d: %d of %d flows stopped, want all", call, got, all)
				}
			}
		})
	}
}

func TestShutdownContextBoundsAStuckFlow(t *testing.T) {
	e := New()
	for _, id := range []string{"flow1", "flow2"} {
		must(t, e.Add(newFlow(id, nil)))
		must(t, e.StartFlow(id))
	}
	release := stuckFlow(t, e, "stuck")

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	began := time.Now()
	err := e.ShutdownContext(ctx)
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("shutdown took %s with a 100ms deadline", took)
	}
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "flow stuck:") {
		t.Fatalf("shutdown: err = %v, want flow stuck: context deadline exceeded", err)
	}
	if strings.Contains(err.Error(), "flow1") || strings.Contains(err.Error(), "flow2") {
		t.Errorf("shutdown: err = %v, names a flow that stopped in time", err)
	}
	wantFlow(t, e, "flow1", Stopped)
	wantFlow(t, e, "flow2", Stopped)
	wantFlow(t, e, "stuck", Started) // cancelled, but its step has not returned yet

	// A second call past the deadline returns at once with the same verdict.
	if err := e.ShutdownContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second shutdown: err = %v, want context deadline exceeded", err)
	}

	close(release)
	again, cancelAgain := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelAgain()
	must(t, e.ShutdownContext(again))
	wantFlow(t, e, "stuck", Stopped)
}

// TestStopContextGivesStopHooksItsDeadline checks that a stop hook which
// honours its context is told to stop by the caller's deadline, not only by
// the runner's own (here: an hour) bound.
func TestStopContextGivesStopHooksItsDeadline(t *testing.T) {
	s := &stuck{honour: true, release: make(chan struct{}), returned: make(chan struct{})}
	f := &flowdef.Flow{ID: "flow", Source: &flowdef.Node{ID: "s", Kind: flowdef.Source,
		Next: []*flowdef.Node{{ID: "stuck", Kind: flowdef.Action, Processor: s}}}}
	r := NewRunner(f, nil)
	r.SetLogger(slog.New(slog.DiscardHandler))
	r.stopTimeout = time.Hour
	must(t, r.Start())

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_ = r.StopContext(ctx) // nil or the deadline, whichever comes first
	select {
	case <-s.returned:
	case <-time.After(5 * time.Second):
		t.Fatal("the stop hook did not get the deadline of StopContext")
	}
	must(t, r.Wait())
	wantState(t, r, Stopped)
}
