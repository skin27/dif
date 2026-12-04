package engine

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

// stopper is an action with a stop hook. It counts the calls of the hook and
// notes whether a message was being processed when the hook ran.
type stopper struct {
	stops    atomic.Int32
	active   atomic.Int32  // messages in Process
	overlap  atomic.Bool   // the hook ran while a message was in Process
	err      error         // what Stop returns
	gate     chan struct{} // non-nil: Process waits until it is closed
	entered  chan struct{} // non-nil: Process signals here when it starts
	ctxState chan string   // non-nil: Stop reports what its context looked like
}

func (s *stopper) Process(_ context.Context, m message.Message) (message.Message, error) {
	s.active.Add(1)
	defer s.active.Add(-1)
	if s.entered != nil {
		s.entered <- struct{}{}
	}
	if s.gate != nil {
		<-s.gate
	}
	return m, nil
}

func (s *stopper) Stop(ctx context.Context) error {
	if s.active.Load() != 0 {
		s.overlap.Store(true)
	}
	if s.ctxState != nil {
		_, deadline := ctx.Deadline()
		state := "live"
		if ctx.Err() != nil {
			state = "done"
		}
		if !deadline {
			state += ", no deadline"
		}
		s.ctxState <- state
	}
	s.stops.Add(1)
	return s.err
}

// stopperFlow builds source -> s -> failOn sink; src may be nil.
func stopperFlow(src stepdef.SourceProcessor, s *stopper) *flowdef.Flow {
	sink := &flowdef.Node{ID: "f", Kind: flowdef.Sink, Processor: failOn{}}
	act := &flowdef.Node{ID: "a", Kind: flowdef.Action, Processor: s, Next: []*flowdef.Node{sink}}
	return &flowdef.Flow{ID: "stopflow", Source: &flowdef.Node{ID: "s", Kind: flowdef.Source, Processor: src, Next: []*flowdef.Node{act}}}
}

// doneSource ends at once, without an error.
type doneSource struct{}

func (doneSource) Run(context.Context, stepdef.Emit) error { return nil }

func TestStopHookRunsOnceWhenTheRunEnds(t *testing.T) {
	tests := []struct {
		name string
		src  func() stepdef.SourceProcessor
		end  func(*Runner) error
	}{
		{"Stop", func() stepdef.SourceProcessor { return make(chanSource) }, (*Runner).Stop},
		{"ForceStop", func() stepdef.SourceProcessor { return make(chanSource) }, (*Runner).ForceStop},
		{"Cancel", func() stepdef.SourceProcessor { return make(chanSource) }, func(r *Runner) error { r.Cancel(); return r.Wait() }},
		{"StopContext", func() stepdef.SourceProcessor { return make(chanSource) }, func(r *Runner) error { return r.StopContext(context.Background()) }},
		{"no source", func() stepdef.SourceProcessor { return nil }, (*Runner).Stop},
		{"source completed", func() stepdef.SourceProcessor { return doneSource{} }, (*Runner).Stop},
		{"source failed", func() stepdef.SourceProcessor { return failingSource{} }, func(r *Runner) error { _ = r.Stop(); return nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &stopper{ctxState: make(chan string, 1)}
			src := tt.src()
			r := NewRunner(stopperFlow(src, s), nil)
			r.SetLogger(log.New(&bytes.Buffer{}, "", 0))
			must(t, r.Start())
			if _, ok := src.(failingSource); ok || src == (doneSource{}) {
				<-r.SourceDone() // the source has ended on its own; the flow goes on
				wantState(t, r, Started)
			}
			if n := s.stops.Load(); n != 0 {
				t.Fatalf("stops = %d while the flow runs, want 0", n)
			}
			must(t, tt.end(r))
			wantState(t, r, Stopped)
			if n := s.stops.Load(); n != 1 {
				t.Fatalf("stops = %d, want 1", n)
			}
			select {
			case got := <-s.ctxState:
				if got != "live" {
					t.Errorf("context of Stop = %s, want live with a deadline", got)
				}
			default:
				t.Error("Stop did not report its context")
			}
		})
	}
}

func TestStopHookWaitsForTheMessageInFlight(t *testing.T) {
	for _, force := range []bool{false, true} {
		name := "Stop"
		if force {
			name = "ForceStop"
		}
		t.Run(name, func(t *testing.T) {
			s := &stopper{gate: make(chan struct{}), entered: make(chan struct{}, 1)}
			src := make(chanSource)
			r := NewRunner(stopperFlow(src, s), nil)
			must(t, r.Start())
			src <- message.New("a")
			<-s.entered // the message is in Process

			stopped := make(chan error, 1)
			go func() {
				if force {
					stopped <- r.ForceStop()
				} else {
					stopped <- r.Stop()
				}
			}()
			select {
			case <-stopped:
				t.Fatal("the flow stopped with a message in Process")
			case <-time.After(50 * time.Millisecond):
			}
			if n := s.stops.Load(); n != 0 {
				t.Fatalf("stops = %d with a message in Process, want 0", n)
			}
			close(s.gate)
			must(t, <-stopped)
			if n := s.stops.Load(); n != 1 || s.overlap.Load() {
				t.Errorf("stops = %d, overlap = %v; want 1 call, after the message", n, s.overlap.Load())
			}
		})
	}
}

func TestStopHookConcurrentWorkers(t *testing.T) {
	for _, partitioned := range []bool{false, true} {
		s := &stopper{}
		f := stopperFlow(nil, s)
		f.Concurrency = 4
		if partitioned {
			f.PartitionKey = func(_ context.Context, m message.Message) (string, error) { return m[message.Body].(string), nil }
		}
		results := make(chan result, 20)
		r := NewRunner(f, func(res *Result, err error) { results <- result{res, err} })
		must(t, r.Start())
		for _, b := range []string{"a", "b", "c", "d", "e", "f"} {
			must(t, r.Send(message.New(b)))
		}
		for range 6 {
			next(t, results)
		}
		must(t, r.Stop())
		if n := s.stops.Load(); n != 1 || s.overlap.Load() {
			t.Errorf("partitioned %v: stops = %d, overlap = %v; want 1 call, after the messages", partitioned, n, s.overlap.Load())
		}
	}
}

func TestStopHookReachesEveryRoute(t *testing.T) {
	stops := map[string]*stopper{}
	node := func(id string) *flowdef.Node {
		s := &stopper{}
		stops[id] = s
		return &flowdef.Node{ID: id, Kind: flowdef.Action, Processor: s}
	}
	shared := &stopper{}
	main, after, onErr, undo, handler, matched := node("main"), node("after"), node("onError"), node("undo"), node("handler"), node("matched")
	main.After = []*flowdef.Node{after}
	main.OnError = []*flowdef.Node{onErr}
	main.Compensate = &flowdef.Compensation{ID: "c", Route: undo}
	one := &flowdef.Node{ID: "one", Kind: flowdef.Action, Processor: shared}
	two := &flowdef.Node{ID: "two", Kind: flowdef.Action, Processor: shared}
	main.Next = []*flowdef.Node{one}
	one.Next = []*flowdef.Node{two}
	f := &flowdef.Flow{
		Source:   &flowdef.Node{ID: "s", Kind: flowdef.Source, Next: []*flowdef.Node{main}},
		Error:    &flowdef.ErrorHandler{ID: "e", Route: handler},
		Handlers: []*flowdef.ErrorHandler{{ID: "m", Route: matched}},
	}

	r := NewRunner(f, nil)
	for run := 1; run <= 2; run++ {
		must(t, r.Start())
		must(t, r.Stop())
		for id, s := range stops {
			if n := s.stops.Load(); n != int32(run) {
				t.Errorf("run %d: stops of %s = %d, want %d", run, id, n, run)
			}
		}
		if n := shared.stops.Load(); n != int32(run) {
			t.Errorf("run %d: stops of the processor two steps share = %d, want %d", run, n, run)
		}
	}
}

func TestStopHookNotCalledByOneShotRuns(t *testing.T) {
	s := &stopper{}
	f := stopperFlow(nil, s)
	if _, err := Run(context.Background(), f, message.New("a")); err != nil {
		t.Fatal(err)
	}
	r := NewRunner(f, nil)
	if _, _, err := r.Trace(context.Background(), message.New("a")); err != nil {
		t.Fatal(err)
	}
	if n := s.stops.Load(); n != 0 {
		t.Errorf("stops = %d after one-shot runs, want 0", n)
	}
}

func TestStopHookAfterRestart(t *testing.T) {
	s := &stopper{}
	src := make(chanSource)
	results := make(chan result, 10)
	r := NewRunner(stopperFlow(src, s), func(res *Result, err error) { results <- result{res, err} })
	for run := 1; run <= 2; run++ {
		must(t, r.Start())
		src <- message.New("a")
		if got := next(t, results); got.err != nil {
			t.Fatalf("run %d: %v", run, got.err)
		}
		must(t, r.Stop())
		if n := s.stops.Load(); n != int32(run) {
			t.Fatalf("after run %d: stops = %d, want %d", run, n, run)
		}
	}
}

func TestStopHookErrorIsLoggedAndOthersRun(t *testing.T) {
	failing := &stopper{err: errors.New("close: broken pipe")}
	fine := &stopper{}
	sink := &flowdef.Node{ID: "fine", Kind: flowdef.Sink, Processor: fine}
	act := &flowdef.Node{ID: "failing", Kind: flowdef.Action, Processor: failing, Next: []*flowdef.Node{sink}}
	f := &flowdef.Flow{ID: "flow", Source: &flowdef.Node{ID: "s", Kind: flowdef.Source, Next: []*flowdef.Node{act}}}

	var buf bytes.Buffer
	r := NewRunner(f, nil)
	r.SetLogger(log.New(&buf, "", 0))
	must(t, r.Start())
	must(t, r.Stop())
	must(t, r.Wait()) // a failing hook does not make the run fail
	if failing.stops.Load() != 1 || fine.stops.Load() != 1 {
		t.Errorf("stops = %d and %d, want both hooks called once", failing.stops.Load(), fine.stops.Load())
	}
	if want := "step failing did not stop cleanly: close: broken pipe"; !strings.Contains(buf.String(), want) {
		t.Errorf("log = %q, want %q", buf.String(), want)
	}
}

// stuck is a stop hook that does not return until release is closed, whatever
// its context says, or, with honour, until its context is done.
type stuck struct {
	honour   bool
	release  chan struct{}
	returned chan struct{}
}

func (*stuck) Process(_ context.Context, m message.Message) (message.Message, error) { return m, nil }

func (s *stuck) Stop(ctx context.Context) error {
	defer close(s.returned)
	if s.honour {
		<-ctx.Done()
		return ctx.Err()
	}
	<-s.release
	return errors.New("too late")
}

func TestStopHookIsBounded(t *testing.T) {
	for _, honour := range []bool{false, true} {
		s := &stuck{honour: honour, release: make(chan struct{}), returned: make(chan struct{})}
		fine := &stopper{}
		sink := &flowdef.Node{ID: "fine", Kind: flowdef.Sink, Processor: fine}
		act := &flowdef.Node{ID: "stuck", Kind: flowdef.Action, Processor: s, Next: []*flowdef.Node{sink}}
		f := &flowdef.Flow{ID: "flow", Source: &flowdef.Node{ID: "s", Kind: flowdef.Source, Next: []*flowdef.Node{act}}}

		var mu sync.Mutex
		var buf bytes.Buffer
		r := NewRunner(f, nil)
		r.SetLogger(log.New(lockedWriter{&mu, &buf}, "", 0))
		r.stopTimeout = 50 * time.Millisecond
		must(t, r.Start())
		stopped := make(chan error, 1)
		go func() { stopped <- r.Stop() }()
		select {
		case err := <-stopped:
			must(t, err)
		case <-time.After(5 * time.Second):
			t.Fatalf("honour %v: Stop hangs on a stop hook", honour)
		}
		wantState(t, r, Stopped)
		if fine.stops.Load() != 1 {
			t.Errorf("honour %v: the other hook was not called", honour)
		}
		close(s.release)
		select {
		case <-s.returned: // the hook left behind ends once it returns
		case <-time.After(5 * time.Second):
			t.Fatalf("honour %v: the stop hook was never called", honour)
		}
		mu.Lock()
		logged := buf.String()
		mu.Unlock()
		if !honour && !strings.Contains(logged, "flow flow: processors did not stop within 50ms") {
			t.Errorf("log = %q, want the hook that did not stop in time", logged)
		}
		if strings.Contains(logged, "too late") {
			t.Errorf("log = %q: a hook left behind logged after Stop returned", logged)
		}
	}
}

// lockedWriter lets the test read what a logger wrote while hooks may still write.
type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func TestStoppersVisitsEachProcessorOnce(t *testing.T) {
	shared := &stopper{}
	value := sinkLikeValue{}
	a := &flowdef.Node{ID: "a", Processor: shared}
	b := &flowdef.Node{ID: "b", Processor: shared}
	c := &flowdef.Node{ID: "c", Processor: value}
	d := &flowdef.Node{ID: "d", Processor: failOn{}}
	a.Next = []*flowdef.Node{b}
	b.Next = []*flowdef.Node{c}
	c.Next = []*flowdef.Node{d}
	got := stoppers(&flowdef.Flow{Source: a})
	if len(got) != 2 || got[0].step != "a" || got[1].step != "c" {
		t.Errorf("stoppers = %+v, want a (shared with b) and c", got)
	}
}

// sinkLikeValue is a stop hook on a value that is not comparable.
type sinkLikeValue struct{ held []int }

func (sinkLikeValue) Stop(context.Context) error { return nil }
