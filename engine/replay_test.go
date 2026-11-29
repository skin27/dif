package engine

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

// chain builds source in -> action b -> action c -> sink d; step failing (if
// any) fails with boom.
func chain(ran *[]string, failing string) *flowdef.Flow {
	fail := func(id string) error {
		if id == failing {
			return errors.New("boom")
		}
		return nil
	}
	d := &flowdef.Node{ID: "d", Kind: flowdef.Sink, Processor: sinkStub{stub{ran, "d", fail("d")}}}
	c := &flowdef.Node{ID: "c", Kind: flowdef.Action, Processor: stub{ran, "c", fail("c")}, Next: []*flowdef.Node{d}}
	b := &flowdef.Node{ID: "b", Kind: flowdef.Action, Processor: stub{ran, "b", fail("b")}, Next: []*flowdef.Node{c}}
	return &flowdef.Flow{ID: "chain", Version: "3", Source: &flowdef.Node{ID: "in", Kind: flowdef.Source, Next: []*flowdef.Node{b}}}
}

func TestRunFromEntersAtOrAfterAStep(t *testing.T) {
	tests := []struct {
		name  string
		at    EntryPoint
		ran   string
		trail string
	}{
		{"at a step", EntryPoint{Step: "c"}, "c d", "replay:c action:c sink:d"},
		{"after a step", EntryPoint{Step: "b", After: true}, "c d", "replay:b action:c sink:d"},
		{"after the source", EntryPoint{Step: "in", After: true}, "b c d", "replay:in action:b action:c sink:d"},
		{"at the last step", EntryPoint{Step: "d"}, "d", "replay:d sink:d"},
		{"after the last step", EntryPoint{Step: "d", After: true}, "", "replay:d"},
		{"at the source", EntryPoint{Step: "in"}, "b c d", "replay:in action:b action:c sink:d"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var ran []string
			in := message.New("x")
			in[message.Trail] = "flow:chain source:in action:b"
			res, err := RunFrom(context.Background(), chain(&ran, ""), tc.at, in, ReplayOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(ran, " "); got != tc.ran {
				t.Errorf("ran %q, want %q", got, tc.ran)
			}
			if got := strings.Join(res.Trail, " "); got != tc.trail {
				t.Errorf("trail of the result = %q, want %q", got, tc.trail)
			}
			if trail, _ := res.Message[message.Trail].(string); !strings.HasPrefix(trail, "flow:chain source:in action:b replay:"+tc.at.Step) {
				t.Errorf("the trail of the message does not go on: %q", trail)
			}
			if res.Message[message.MessageID] != in[message.MessageID] || res.Message[message.Body] != "x" {
				t.Errorf("it is not the same message: %v", res.Message)
			}
		})
	}
}

// TestRunFromKeepsWhatTheFlowHadMade: the variables and the original body of
// the message are those of the state it continues from, and the flow does not
// receive it again: no input contract, no new "flow:" in its trail.
func TestRunFromKeepsWhatTheFlowHadMade(t *testing.T) {
	var ran []string
	f := chain(&ran, "")
	inputs := 0
	f.Contract = &flowdef.Contract{Name: "svc", ValidateInput: func(context.Context, message.Message, bool) error {
		inputs++
		return errors.New("refused")
	}}
	in := message.New("now")
	in[message.OriginalBody] = "as received"
	in[message.WireHeaders] = true
	in[message.ExchangePattern] = message.InOnly
	in[message.Redelivery] = 2
	in.SetVar("customer", "C042")
	res, err := RunFrom(context.Background(), f, EntryPoint{Step: "c"}, in, ReplayOptions{})
	if err != nil {
		t.Fatal(err)
	}
	m := res.Message
	if v, _ := m.Var("customer"); v != "C042" || m[message.OriginalBody] != "as received" {
		t.Errorf("vars %v and original body %v did not survive", m[message.Vars], m[message.OriginalBody])
	}
	if inputs != 0 || strings.Contains(m[message.Trail].(string), "flow:") {
		t.Errorf("the flow received the message again: %d input checks, trail %q", inputs, m[message.Trail])
	}
	for _, key := range []string{message.WireHeaders, message.ExchangePattern, message.Redelivery} {
		if _, ok := m[key]; ok {
			t.Errorf("%s is still on the message", key)
		}
	}

	// At the source it is received as any other message.
	ran = nil
	res, err = RunFrom(context.Background(), f, EntryPoint{Step: "in"}, in, ReplayOptions{})
	if err == nil || inputs != 1 || len(ran) != 0 {
		t.Errorf("at the source: err %v, %d input checks, ran %v; want the input contract to refuse it", err, inputs, ran)
	}
	_ = res
}

// TestRunFromErrorRouteGetsTheOriginalMessage: an error handler with
// UseOriginalMessage restores what ReplayOptions.Original says the flow once
// received, not the message the replay enters with.
func TestRunFromErrorRouteGetsTheOriginalMessage(t *testing.T) {
	var ran []string
	f := chain(&ran, "c")
	var got message.Message
	f.Error = &flowdef.ErrorHandler{ID: "err", UseOriginalMessage: true, Route: &flowdef.Node{ID: "dlq", Kind: flowdef.Action,
		Processor: actionFn(func(_ context.Context, m message.Message) (message.Message, error) { got = m.Copy(); return m, nil })}}
	original := message.Message{message.Body: "as received", "X-Req": "r1"}
	in := message.New("changed by b")
	in["X-Req"], in["X-Added"] = "changed", "by b"
	res, err := RunFrom(context.Background(), f, EntryPoint{Step: "c"}, in, ReplayOptions{Original: original})
	if err != nil || res.Err == nil {
		t.Fatalf("err %v, handled %v; want the error route to handle the failure", err, res)
	}
	if got[message.Body] != "as received" || got["X-Req"] != "r1" || got["X-Added"] != nil || got[ErrorStep] != "c" {
		t.Errorf("the error route got %v", got)
	}
	if strings.Join(res.Trail, " ") != "replay:c error:err action:dlq" {
		t.Errorf("trail = %v", res.Trail)
	}

	// Without Original: the message as the replay entered.
	in = message.New("changed by b")
	if _, err := RunFrom(context.Background(), f, EntryPoint{Step: "c"}, in, ReplayOptions{}); err != nil || got[message.Body] != "changed by b" {
		t.Errorf("without Original the error route got %v (%v)", got[message.Body], err)
	}
}

// TestRunFromInABranchRunsThatBranchOnly: a step in a branch of a router runs
// to the end of that branch; the router and its other branches do not run.
func TestRunFromInABranchRunsThatBranchOnly(t *testing.T) {
	var ran []string
	f := routed(&ran, nil, func(m message.Message) []stepdef.Route {
		return []stepdef.Route{{Next: 0, Message: m.Copy()}, {Next: 1, Message: m}}
	})
	res, err := RunFrom(context.Background(), f, EntryPoint{Step: "x"}, message.New("-"), ReplayOptions{})
	if err != nil || strings.Join(ran, " ") != "x y" || res.Message[message.Body] != "-x" {
		t.Errorf("ran %v, body %v, err %v; want the branch x y only", ran, res, err)
	}
	if _, err := RunFrom(context.Background(), f, EntryPoint{Step: "r", After: true}, message.New("-"), ReplayOptions{}); err == nil || !strings.Contains(err.Error(), "2 outbound links") {
		t.Errorf("after a router with two links: %v", err)
	}
	if _, err := RunFrom(context.Background(), f, EntryPoint{Step: "q"}, message.New("-"), ReplayOptions{}); err == nil {
		t.Error("an unknown step was entered")
	}
}

// TestRunFromInAnErrorRoute: a failure in an error route is the outcome; no
// handler takes it a second time.
func TestRunFromInAnErrorRoute(t *testing.T) {
	var ran []string
	f := chain(&ran, "")
	second := &flowdef.Node{ID: "notify", Kind: flowdef.Sink, Processor: sinkStub{stub{&ran, "notify", errors.New("down")}}}
	first := &flowdef.Node{ID: "park", Kind: flowdef.Action, Processor: stub{&ran, "park", nil}, Next: []*flowdef.Node{second}}
	f.Error = &flowdef.ErrorHandler{ID: "err", Route: first}
	_, err := RunFrom(context.Background(), f, EntryPoint{Step: "park"}, message.New("x"), ReplayOptions{})
	var se *StepError
	if !errors.As(err, &se) || se.Step != "notify" || strings.Join(ran, " ") != "park notify" {
		t.Errorf("err %v, ran %v; want the failure of notify, once", err, ran)
	}
}

func TestRunFromChecksTheLinkAndTheOutputContract(t *testing.T) {
	var ran []string
	f := chain(&ran, "")
	b := f.Source.Next[0]
	b.LinkValidators = []func(context.Context, message.Message) error{func(_ context.Context, m message.Message) error {
		if m[message.Body] == "bad" {
			return errors.New("not what c takes")
		}
		return nil
	}}
	_, err := RunFrom(context.Background(), f, EntryPoint{Step: "c"}, message.New("bad"), ReplayOptions{})
	var se *StepError
	if !errors.As(err, &se) || se.Step != "b" || len(ran) != 0 {
		t.Errorf("a message the link refuses: err %v, ran %v; want a failure of b and no step", err, ran)
	}

	f.Contract = &flowdef.Contract{Name: "svc", ExchangePattern: message.InOut, ValidateOutput: func(context.Context, message.Message) error { return errors.New("no reply body") }}
	_, err = RunFrom(context.Background(), f, EntryPoint{Step: "c"}, message.New("good"), ReplayOptions{})
	var ce *flowdef.ContractError
	if !errors.As(err, &ce) || ce.Kind != "output" {
		t.Errorf("err = %v, want the breach of the output contract", err)
	}
}

func TestLocate(t *testing.T) {
	// in -> a -> route --0--> x -> y
	//                  \-1--> gather --0--> g
	// a has an after chain (audit -> audit2) and an onError chain (alarm);
	// error handler "err" routes to park -> notify.
	var ran []string
	g := &flowdef.Node{ID: "g", Kind: flowdef.Action}
	gather := &flowdef.Node{ID: "gather", Kind: flowdef.Router, Processor: gatherStub{}, Next: []*flowdef.Node{g}}
	y := &flowdef.Node{ID: "y", Kind: flowdef.Sink}
	x := &flowdef.Node{ID: "x", Kind: flowdef.Action, Next: []*flowdef.Node{y}}
	route := &flowdef.Node{ID: "route", Kind: flowdef.Router, Next: []*flowdef.Node{x, gather}}
	audit2 := &flowdef.Node{ID: "audit2", Kind: flowdef.Sink}
	audit := &flowdef.Node{ID: "audit", Kind: flowdef.Action, Next: []*flowdef.Node{audit2}}
	alarm := &flowdef.Node{ID: "alarm", Kind: flowdef.Sink}
	a := &flowdef.Node{ID: "a", Kind: flowdef.Action, Next: []*flowdef.Node{route}, After: []*flowdef.Node{audit}, OnError: []*flowdef.Node{alarm}}
	notify := &flowdef.Node{ID: "notify", Kind: flowdef.Sink, Processor: sinkStub{stub{&ran, "notify", nil}}}
	park := &flowdef.Node{ID: "park", Kind: flowdef.Action, Next: []*flowdef.Node{notify}}
	f := &flowdef.Flow{ID: "orders", Source: &flowdef.Node{ID: "in", Kind: flowdef.Source, Next: []*flowdef.Node{a}},
		Error: &flowdef.ErrorHandler{ID: "err", Route: park}}

	tests := []struct {
		step, via  string
		link       int
		routers    string
		gathered   bool
		errorRoute string
		detached   bool
	}{
		{step: "in"},
		{step: "a", via: "in"},
		{step: "route", via: "a"},
		{step: "x", via: "route", routers: "route"},
		{step: "y", via: "x", routers: "route"},
		{step: "gather", via: "route", link: 1, routers: "route"},
		{step: "g", via: "gather", routers: "route gather", gathered: true},
		{step: "audit", detached: true},
		{step: "audit2", via: "audit", detached: true},
		{step: "alarm", detached: true},
		{step: "park", errorRoute: "err"},
		{step: "notify", via: "park", errorRoute: "err"},
	}
	for _, tc := range tests {
		pos, err := Locate(f, tc.step)
		if err != nil {
			t.Errorf("%s: %v", tc.step, err)
			continue
		}
		via := ""
		if pos.Via != nil {
			via = pos.Via.ID
		}
		if pos.Node.ID != tc.step || via != tc.via || pos.ViaLink != tc.link || strings.Join(pos.Routers, " ") != tc.routers ||
			pos.Gathered != tc.gathered || pos.ErrorRoute != tc.errorRoute || pos.Detached != tc.detached {
			t.Errorf("%s: via %q link %d routers %v gathered %t error route %q detached %t; want %+v",
				tc.step, via, pos.ViaLink, pos.Routers, pos.Gathered, pos.ErrorRoute, pos.Detached, tc)
		}
	}

	_, err := Locate(f, "gahter")
	var nf *StepNotFoundError
	if !errors.As(err, &nf) || nf.Flow != "orders" || len(nf.Suggestions) != 1 || nf.Suggestions[0] != "gather" {
		t.Errorf("unknown step: %v (%+v)", err, nf)
	}
	if want := "step gahter not found in flow orders. Do you mean: gather?"; err.Error() != want {
		t.Errorf("error = %q, want %q", err, want)
	}
	if _, err := Locate(f, "zzz"); err == nil || strings.Contains(err.Error(), "Do you mean") {
		t.Errorf("a step nothing looks like: %v", err)
	}
	if _, err := Locate(nil, "a"); err == nil {
		t.Error("a nil flow was located in")
	}
	if (EntryPoint{Step: "a"}).String() != "at a" || (EntryPoint{Step: "a", After: true}).String() != "after a" {
		t.Error("EntryPoint.String")
	}
}

func replayRunner(f *flowdef.Flow) (*Runner, chan result) {
	results := make(chan result, 10)
	return NewRunner(f, func(res *Result, err error) { results <- result{res, err} }), results
}

func TestRunnerReplayNeedsAStartedFlow(t *testing.T) {
	var ran []string
	r, results := replayRunner(chain(&ran, ""))
	ctx := context.Background()
	if _, err := r.Replay(ctx, EntryPoint{Step: "c"}, message.New("x"), ReplayOptions{}); err == nil || err.Error() != "cannot replay: flow is stopped" {
		t.Errorf("a stopped flow: %v", err)
	}
	must(t, r.Start())
	must(t, r.Pause())
	if _, err := r.Replay(ctx, EntryPoint{Step: "c"}, message.New("x"), ReplayOptions{}); err == nil || err.Error() != "cannot replay: flow is paused" {
		t.Errorf("a paused flow: %v", err)
	}
	must(t, r.Resume())
	var nf *StepNotFoundError
	var refused *ReplayRefused
	if _, err := r.Replay(ctx, EntryPoint{Step: "nope"}, message.New("x"), ReplayOptions{}); !errors.As(err, &nf) || !errors.As(err, &refused) {
		t.Errorf("an unknown step: %v", err)
	}
	if len(ran) != 0 {
		t.Fatalf("a refused replay ran %v", ran)
	}

	res, err := r.Replay(ctx, EntryPoint{Step: "b", After: true}, message.New("x"), ReplayOptions{})
	if err != nil || strings.Join(ran, " ") != "c d" || strings.Join(res.Trail, " ") != "replay:b action:c sink:d" {
		t.Fatalf("replay = %v, %v; ran %v", res, err, ran)
	}
	// It is a message of the flow as any other: counted and reported.
	if s := r.Status(); s.Completed != 1 || s.Failed != 0 || s.InFlight != 0 {
		t.Errorf("status after the replay = %+v", s)
	}
	if got := next(t, results); got.err != nil || got.res != res {
		t.Errorf("onResult got %+v", got)
	}
	if pos, err := r.Locate("c"); err != nil || pos.Via.ID != "b" || r.Version() != "3" {
		t.Errorf("Locate = %+v, %v; version %q", pos, err, r.Version())
	}
	must(t, r.Stop())
}

func TestRunnerReplayPendingWhenTheCallerGivesUp(t *testing.T) {
	var ran []string
	f := chain(&ran, "")
	release := make(waitFor)
	f.Source.Next[0].Next[0].Processor = release // step c blocks
	r, results := replayRunner(f)
	must(t, r.Start())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := r.Replay(ctx, EntryPoint{Step: "c"}, message.New("x"), ReplayOptions{})
	if !errors.Is(err, ErrReplayPending) {
		t.Fatalf("err = %v, want ErrReplayPending", err)
	}

	// The flow is busy with it: a second replay is not taken, and says so.
	busy, cancelBusy := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancelBusy()
	var refused *ReplayRefused
	if _, err := r.Replay(busy, EntryPoint{Step: "d"}, message.New("y"), ReplayOptions{}); !errors.As(err, &refused) || errors.Is(err, ErrReplayPending) || !strings.HasPrefix(err.Error(), "cannot replay: ") {
		t.Errorf("a replay the flow did not take: %v", err)
	}

	// Stop waits for the replay that is in progress.
	stopped := make(chan struct{})
	go func() { r.Stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("stop returned before the replay completed")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	<-stopped
	if got := next(t, results); got.err != nil || strings.Join(ran, " ") != "d" {
		t.Errorf("the pending replay ended as %+v, ran %v", got, ran)
	}
}

func TestForceStopAbortsAReplay(t *testing.T) {
	var ran []string
	f := chain(&ran, "")
	started := make(chan struct{})
	f.Source.Next[0].Next[0].Processor = untilCancelled{started}
	r, _ := replayRunner(f)
	must(t, r.Start())
	done := make(chan error, 1)
	go func() {
		_, err := r.Replay(context.Background(), EntryPoint{Step: "c"}, message.New("x"), ReplayOptions{})
		done <- err
	}()
	<-started
	must(t, r.ForceStop())
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "aborted by forced stop") {
			t.Errorf("err = %v, want the replay aborted", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Replay did not return after a forced stop")
	}
	if s := r.Status(); s.Failed != 1 {
		t.Errorf("status = %+v, want the replay counted as failed", s)
	}
}

// TestRunnerReplayWithConcurrency: replays go through the workers of a
// concurrent and of a partitioned flow as other messages do.
func TestRunnerReplayWithConcurrency(t *testing.T) {
	for _, partitioned := range []bool{false, true} {
		var count atomic.Int32
		var key func(context.Context, message.Message) (string, error)
		if partitioned {
			key = func(_ context.Context, m message.Message) (string, error) {
				s, _ := m[message.Body].(string)
				return s, nil
			}
		}
		f := makeConcurrencyFlow("conc", 4, key, actionFn(func(_ context.Context, m message.Message) (message.Message, error) {
			count.Add(1)
			return m, nil
		}))
		r := NewRunner(f, nil)
		must(t, r.Start())
		errs := make(chan error, 16)
		for i := 0; i < 16; i++ {
			go func() {
				_, err := r.Replay(context.Background(), EntryPoint{Step: "act"}, message.New(strings.Repeat("k", i%3)), ReplayOptions{})
				errs <- err
			}()
		}
		for i := 0; i < 16; i++ {
			if err := <-errs; err != nil {
				t.Errorf("partitioned %t: %v", partitioned, err)
			}
		}
		must(t, r.Stop())
		if count.Load() != 16 || r.Status().Completed != 16 {
			t.Errorf("partitioned %t: %d steps ran, status %+v", partitioned, count.Load(), r.Status())
		}
	}
}

// TestHistoryOfAReplay: a replay is a new execution whose first transition
// has the state the message carried as its parent, and it ends as any other.
func TestHistoryOfAReplay(t *testing.T) {
	var ran []string
	r, _ := replayRunner(chain(&ran, ""))
	mem := &memRecorder{}
	r.SetRecorder(mem)
	must(t, r.Start())
	defer r.Stop()

	in := message.New("x")
	in[message.State] = "9.9f.3" // the state the message was put together from
	res, err := r.Replay(context.Background(), EntryPoint{Step: "c"}, in, ReplayOptions{Cause: "replay of a failure at c", Note: "set approved"})
	if err != nil {
		t.Fatal(err)
	}
	mem.check(t,
		"s1 replayed c <9.9f.3 full",
		"s2 completed c <s1",
		"s3 completed d <s2",
		"s4 exchange.completed  <s3",
	)
	first, end := mem.list[0], mem.list[3]
	if first.Note != "replay of a failure at c; set approved" || first.Link != -1 || first.Exec != "" || first.Kind != flowdef.Action {
		t.Errorf("first transition = %+v", first)
	}
	if end.Exec != "s1" || end.MessageID != in[message.MessageID] {
		t.Errorf("end = %+v", end)
	}
	if res.Message[message.State] != "s3" {
		t.Errorf("the message ends in state %v", res.Message[message.State])
	}

	// After a step, resumed: link 0 says that the message continues after it.
	mem.list, mem.states = nil, nil
	in = message.New("y")
	in[message.State] = "9.a0.1"
	if _, err := r.Replay(context.Background(), EntryPoint{Step: "c", After: true}, in, ReplayOptions{Resumed: true, Cause: "delivery 2"}); err != nil {
		t.Fatal(err)
	}
	mem.check(t,
		"s1 resumed c <9.a0.1 link=0 full",
		"s2 completed d <s1",
		"s3 exchange.completed  <s2",
	)
	if mem.list[0].Note != "delivery 2" || !strings.HasSuffix(mem.list[0].After[message.Trail].(string), "resume:c") {
		t.Errorf("resumed transition = %+v", mem.list[0])
	}

	// A failure is recorded and ends the execution as failed.
	mem.list, mem.states = nil, nil
	r2, _ := replayRunner(chain(&ran, "d"))
	r2.SetRecorder(mem)
	must(t, r2.Start())
	defer r2.Stop()
	if _, err := r2.Replay(context.Background(), EntryPoint{Step: "d"}, message.New("z"), ReplayOptions{}); err == nil {
		t.Fatal("the replay did not fail")
	}
	mem.check(t,
		"s1 replayed d < full",
		"s2 failed d <s1",
		"s3 exchange.failed d <s2",
	)

	// At the source: received as any other message, but recorded as replayed.
	mem.list, mem.states = nil, nil
	if _, err := r.Replay(context.Background(), EntryPoint{Step: "in"}, message.New("w"), ReplayOptions{}); err != nil {
		t.Fatal(err)
	}
	mem.check(t,
		"s1 replayed in < full",
		"s2 completed b <s1",
		"s3 completed c <s2",
		"s4 completed d <s3",
		"s5 exchange.completed  <s4",
	)
}

// TestRunFromIsNotRecorded: as Run, RunFrom never records.
func TestRunFromIsNotRecorded(t *testing.T) {
	var ran []string
	res, err := RunFrom(context.Background(), chain(&ran, ""), EntryPoint{Step: "c"}, message.New("x"), ReplayOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := res.Message[message.State]; ok {
		t.Errorf("a state without a history: %v", res.Message[message.State])
	}
}
