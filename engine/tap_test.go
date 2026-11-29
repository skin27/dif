package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

// memTap is a Tap that keeps what it is told. only, if set, are the steps it
// wants; else it wants every step.
type memTap struct {
	mu    sync.Mutex
	only  map[string]bool
	asked atomic.Int64
	list  []tapped
}

type tapped struct {
	flow, step, kind, status string
	link                     int
	state                    string
	msg                      message.Message // a copy
	err                      error
}

func (m *memTap) Wants(_, step string) bool {
	m.asked.Add(1)
	return m.only == nil || m.only[step]
}

func (m *memTap) Emit(f *flowdef.Flow, n *flowdef.Node, status string, link int, msg message.Message, err error, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if at.IsZero() {
		panic("a tap emission without a time")
	}
	m.list = append(m.list, tapped{f.ID, n.ID, n.Kind, status, link, stateOf(msg), msg.Copy(), err})
}

func (m *memTap) lines() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, e := range m.list {
		s := e.status + " " + e.step
		if e.link >= 0 {
			s += fmt.Sprintf(" link=%d", e.link)
		}
		out = append(out, s)
	}
	return out
}

// tappedRun runs msg through f as a Runner with a tap does, and with rec (if
// not nil) as one with a recorder as well.
func tappedRun(f *flowdef.Flow, msg message.Message, tap Tap, rec Recorder) (*Result, error) {
	var hist *recording
	if rec != nil {
		hist = &recording{rec: rec, flow: f}
	}
	started := time.Now()
	res, err := executeWith(context.Background(), f, msg, nil, nil, hist, &tapRef{tap: tap, flow: f})
	hist.end(res, err, started)
	return res, err
}

// tapFlows are flows of every shape the engine runs, by name.
func tapFlows() map[string]func() *flowdef.Flow {
	boom := errors.New("boom")
	reject := func(context.Context, message.Message) error { return errors.New("not json") }
	return map[string]func() *flowdef.Flow{
		"linear":  func() *flowdef.Flow { return linear(new([]string), nil) },
		"failure": func() *flowdef.Flow { return linear(new([]string), boom) },
		"error route": func() *flowdef.Flow {
			ran := new([]string)
			return withError(ran, tagger{ran, "x", boom}, 1)
		},
		"failing error route": func() *flowdef.Flow {
			ran := new([]string)
			f := withError(ran, tagger{ran, "x", boom}, 0)
			f.Error.Route.Processor = tagger{ran, "z", errors.New("worse")}
			return f
		},
		"router": func() *flowdef.Flow {
			return routed(new([]string), nil, func(m message.Message) []stepdef.Route {
				return []stepdef.Route{{Next: 0, Message: m.Copy()}, {Next: 1, Message: m}}
			})
		},
		"router with a detached route": func() *flowdef.Flow {
			return routed(new([]string), boom, func(m message.Message) []stepdef.Route {
				return []stepdef.Route{{Next: 1, Message: m.Child("part")}, {Next: 0, Message: m.Copy(), Detached: true}}
			})
		},
		"router without routes": func() *flowdef.Flow {
			return routed(new([]string), nil, func(message.Message) []stepdef.Route { return nil })
		},
		"router as an action": func() *flowdef.Flow {
			f := routed(new([]string), nil, func(m message.Message) []stepdef.Route { return []stepdef.Route{{Next: 0, Message: m}} })
			f.Source.Next[0].Kind = flowdef.Action // as a wastebin router under an action step
			return f
		},
		"parallel branches": func() *flowdef.Flow {
			var mu sync.Mutex
			tag := func(id string) actionFn {
				return func(_ context.Context, m message.Message) (message.Message, error) {
					mu.Lock()
					defer mu.Unlock()
					m["by"] = id
					if id == "b1-end" {
						return nil, boom
					}
					return m, nil
				}
			}
			var branches []*flowdef.Node
			for _, id := range []string{"b0", "b1", "b2"} {
				end := &flowdef.Node{ID: id + "-end", Kind: flowdef.Action, Processor: tag(id + "-end")}
				branches = append(branches, &flowdef.Node{ID: id, Kind: flowdef.Action, Processor: tag(id), Next: []*flowdef.Node{end}})
			}
			router := &flowdef.Node{ID: "r", Kind: flowdef.Router, Next: branches, Processor: testParallelRouter{
				policy: stepdef.ParallelPolicy{Parallel: true},
				route: func(_ context.Context, m message.Message) ([]stepdef.Route, error) {
					return []stepdef.Route{{Next: 0, Message: m.Copy()}, {Next: 1, Message: m.Copy()}, {Next: 2, Message: m.Copy()}}, nil
				}}}
			return &flowdef.Flow{Source: &flowdef.Node{ID: "a", Kind: flowdef.Source, Next: []*flowdef.Node{router}}}
		},
		"gatherer": func() *flowdef.Flow {
			return gathered(new([]string), nil, new([]stepdef.Outcome), func(m message.Message, o []stepdef.Outcome) ([]stepdef.Route, error) {
				return []stepdef.Route{{Next: 1, Message: m}}, nil
			})
		},
		"failing gatherer": func() *flowdef.Flow {
			return gathered(new([]string), boom, new([]stepdef.Outcome), func(message.Message, []stepdef.Outcome) ([]stepdef.Route, error) {
				return nil, errors.New("cannot merge")
			})
		},
		"looper": func() *flowdef.Flow {
			f := routed(new([]string), nil, nil)
			f.Source.Next[0].Processor = looperStub{rounds: 2, failAt: -1, ins: new([]string)}
			return f
		},
		"failing looper": func() *flowdef.Flow {
			f := routed(new([]string), nil, nil)
			f.Source.Next[0].Processor = looperStub{rounds: 3, failAt: 1, ins: new([]string)}
			return f
		},
		"after chain": func() *flowdef.Flow {
			ran := new([]string)
			f := linear(ran, nil)
			seen := &flowdef.Node{ID: "seen", Kind: flowdef.Action, Processor: tagger{ran, "!", nil}}
			f.Source.Next[0].After = []*flowdef.Node{{ID: "obs", Kind: flowdef.Action, Processor: stub{ran, "obs", nil}, Next: []*flowdef.Node{seen}}}
			return f
		},
		"onError chain": func() *flowdef.Flow {
			ran := new([]string)
			f := linear(ran, boom)
			f.Source.Next[0].OnError = []*flowdef.Node{{ID: "alarm", Kind: flowdef.Sink, Processor: sinkStub{stub{ran, "alarm", nil}}}}
			return f
		},
		"invalid link at the source": func() *flowdef.Flow {
			f := linear(new([]string), nil)
			f.Source.LinkValidators = []func(context.Context, message.Message) error{reject}
			return f
		},
		"invalid link after a step": func() *flowdef.Flow {
			f := linear(new([]string), nil)
			f.Source.Next[0].LinkValidators = []func(context.Context, message.Message) error{reject}
			return f
		},
		"invalid link of a route": func() *flowdef.Flow {
			f := routed(new([]string), nil, func(m message.Message) []stepdef.Route { return []stepdef.Route{{Next: 1, Message: m}} })
			f.Source.Next[0].LinkValidators = []func(context.Context, message.Message) error{nil, reject}
			return f
		},
	}
}

// wantTapped is what a tap is to hear of the transitions a history holds:
// the outputs, as history.Transition.Output defines them, and the failures.
func wantTapped(t Transition) bool {
	switch t.Status {
	case StatusReceived, StatusReleased, StatusRouted, StatusFailed:
		return true
	case StatusCompleted:
		return t.Kind != stepdef.Router
	}
	return false
}

// TestTapAgreesWithTheHistory: for flows of every shape, the tap is told
// exactly the transitions the history records as an output or a failure of a
// step, each with the message in the state of that transition.
func TestTapAgreesWithTheHistory(t *testing.T) {
	for name, build := range tapFlows() {
		t.Run(name, func(t *testing.T) {
			f := build()
			mem, tap := &memRecorder{}, &memTap{}
			tappedRun(f, message.New("-"), tap, mem)
			for _, p := range mem.problems {
				t.Error(p)
			}
			want := map[string]string{} // by state: what the history holds
			for i, tr := range mem.list {
				if wantTapped(tr) {
					want[fmt.Sprintf("s%d", i+1)] = fmt.Sprintf("%s %s %d %s", tr.Status, tr.Step, tr.Link, tr.Error)
				}
			}
			got := map[string]string{}
			for _, e := range tap.list {
				text := ""
				if e.err != nil {
					text = e.err.Error()
				}
				if e.status != StatusRouted && e.link != -1 {
					t.Errorf("%s %s has link %d", e.status, e.step, e.link)
				}
				if _, twice := got[e.state]; twice || e.state == "" {
					t.Errorf("%s %s was emitted in state %q: want the state of its own transition, once", e.status, e.step, e.state)
				}
				got[e.state] = fmt.Sprintf("%s %s %d %s", e.status, e.step, e.link, text)
				if !sameContent(e.msg, mem.states[e.state]) {
					t.Errorf("%s %s: the tap got\n%v\nthe history holds\n%v", e.status, e.step, e.msg, mem.states[e.state])
				}
			}
			if len(want) == 0 || fmt.Sprint(sortedPairs(got)) != fmt.Sprint(sortedPairs(want)) {
				t.Errorf("the tap heard\n%s\nthe history has\n%s\nall transitions:\n%s", strings.Join(sortedPairs(got), "\n"), strings.Join(sortedPairs(want), "\n"), strings.Join(mem.lines(), "\n"))
			}

			// Without a history the tap hears the same, of messages without a state.
			alone := &memTap{}
			tappedRun(build(), message.New("-"), alone, nil)
			a, b := alone.lines(), tap.lines()
			sort.Strings(a)
			sort.Strings(b)
			if strings.Join(a, "\n") != strings.Join(b, "\n") {
				t.Errorf("without a history the tap heard\n%s\nwith one\n%s", strings.Join(a, "\n"), strings.Join(b, "\n"))
			}
			for _, e := range alone.list {
				if e.state != "" {
					t.Errorf("%s %s carries state %q without a history", e.status, e.step, e.state)
				}
			}
		})
	}
}

func sortedPairs(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+" "+v)
	}
	sort.Strings(out)
	return out
}

// TestTapOrderAndContent spells out what a tap hears of the common shapes.
func TestTapOrderAndContent(t *testing.T) {
	flows := tapFlows()
	for _, tt := range []struct {
		flow string
		want []string
	}{
		{"linear", []string{"received a", "completed b", "completed c"}},
		{"failure", []string{"received a", "failed b"}},
		{"error route", []string{"received a", "failed x", "completed z"}},
		{"router", []string{"received a", "routed r link=0", "routed r link=1", "completed x", "completed y", "completed z"}},
		{"router without routes", []string{"received a"}},
		{"router as an action", []string{"received a", "completed r", "routed r link=0", "completed x", "completed y"}},
		{"looper", []string{"received a", "routed r link=0", "completed x", "completed y", "routed r link=0", "completed x", "completed y", "routed r link=1", "completed z"}},
		{"failing looper", []string{"received a", "routed r link=0", "completed x", "completed y", "failed r"}},
		{"gatherer", []string{"received a", "routed r link=0", "routed r link=1", "completed x", "completed y", "completed z", "routed r link=1", "completed z"}},
		{"after chain", []string{"received a", "completed b", "completed obs", "completed seen", "completed c"}},
		{"onError chain", []string{"received a", "failed b", "completed alarm"}},
		{"invalid link at the source", []string{"received a", "failed a"}},
		{"invalid link of a route", []string{"received a", "routed r link=1", "failed r"}},
	} {
		tap := &memTap{}
		tappedRun(flows[tt.flow](), message.New("-"), tap, nil)
		if got := tap.lines(); strings.Join(got, ", ") != strings.Join(tt.want, ", ") {
			t.Errorf("%s: the tap heard %s; want %s", tt.flow, strings.Join(got, ", "), strings.Join(tt.want, ", "))
		}
	}

	// The message is the one that left the step, and a failure comes with its error.
	tap := &memTap{}
	ran := new([]string)
	in := message.New("-")
	in.SetVar("v", 1)
	tappedRun(withError(ran, tagger{ran, "x", errors.New("boom")}, 0), in, tap, nil)
	failed, route := tap.list[1], tap.list[2]
	if failed.err == nil || failed.err.Error() != "boom" || failed.msg[message.Body] != "-x" || failed.msg[ErrorMessage] != nil {
		t.Errorf("failed x = %v (%v): want the message as it was when the step failed, before the error route", failed.msg, failed.err)
	}
	if route.msg[message.Body] != "-xz" || route.msg[ErrorMessage] != "boom" || route.err != nil {
		t.Errorf("completed z = %v: want the message as it left the error route", route.msg)
	}
	if tap.list[0].msg[message.Body] != "-" || tap.list[0].kind != flowdef.Source {
		t.Errorf("received = %+v", tap.list[0])
	}
}

// TestTapWantsDecides: the tap is asked at every step, and told only of the
// steps it wants.
func TestTapWantsDecides(t *testing.T) {
	tap := &memTap{only: map[string]bool{"c": true}}
	if _, err := tappedRun(linear(new([]string), nil), message.New("-"), tap, nil); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(tap.lines(), ", "); got != "completed c" || tap.asked.Load() != 3 {
		t.Errorf("heard %q after %d questions; want completed c after 3", got, tap.asked.Load())
	}
	none := &memTap{only: map[string]bool{}}
	tappedRun(tapFlows()["router"](), message.New("-"), none, nil)
	if len(none.list) != 0 || none.asked.Load() == 0 {
		t.Errorf("a tap that wants nothing heard %v", none.lines())
	}
}

// TestRunnerTap: a runner tells its tap of the messages it takes, also of
// those a step released and of the steps a replay or a resume runs, from the
// moment the tap is set until it is taken away. Run is never tapped.
func TestRunnerTap(t *testing.T) {
	r, src, results := setup()
	must(t, r.Start())
	defer r.Stop()
	src <- message.New("before")
	next(t, results)

	tap := &memTap{}
	r.SetTap(tap) // while the flow runs
	src <- message.New("ok")
	next(t, results)
	src <- message.New("fail")
	next(t, results)
	if got := strings.Join(tap.lines(), ", "); got != "received s, completed f, received s, failed f" {
		t.Errorf("the tap heard %s", got)
	}
	r.SetTap(nil)
	src <- message.New("after")
	next(t, results)
	if len(tap.lines()) != 4 {
		t.Errorf("the tap heard of a message after it was taken away: %v", tap.lines())
	}
	if _, err := Run(context.Background(), flow(nil), message.New("x")); err != nil {
		t.Fatal(err)
	}

	// Released by a step.
	h := &holder{out: make(chan message.Message)}
	rr, released := releaserRunner(h, true)
	tap = &memTap{}
	rr.SetTap(tap)
	must(t, rr.Start())
	defer rr.Stop()
	h.out <- message.New("one")
	next(t, released)
	h.out <- message.New("fail")
	next(t, released)
	if got := strings.Join(tap.lines(), ", "); got != "released h, completed f, released h, failed f, completed r" {
		t.Errorf("of released messages the tap heard %s", got)
	}

	// Replayed and resumed: the steps that run, not the message being put back.
	var ran []string
	rp, _ := replayRunner(chain(&ran, ""))
	tap, mem := &memTap{}, &memRecorder{}
	rp.SetTap(tap)
	rp.SetRecorder(mem)
	must(t, rp.Start())
	defer rp.Stop()
	in := message.New("x")
	in[message.State] = "9.9f.3"
	if _, err := rp.Replay(context.Background(), EntryPoint{Step: "c"}, in, ReplayOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := rp.Replay(context.Background(), EntryPoint{Step: "c", After: true}, message.New("y"), ReplayOptions{Resumed: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := rp.Replay(context.Background(), EntryPoint{Step: "in"}, message.New("z"), ReplayOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(tap.lines(), ", "); got != "completed c, completed d, completed d, completed b, completed c, completed d" {
		t.Errorf("of replays the tap heard %s", got)
	}
	if first := tap.list[0]; first.flow != "chain" || first.state != "s2" {
		t.Errorf("the replayed step was emitted as %+v: want flow chain in the state of its own transition", first)
	}
}

// TestTapOffAllocatesNothing: without a tap, and with one that wants nothing,
// the engine's side of the tap allocates nothing and copies no message.
func TestTapOffAllocatesNothing(t *testing.T) {
	n := &flowdef.Node{ID: "n", Kind: flowdef.Action}
	m := message.New("x")
	routes := []stepdef.Route{{Message: m}}
	err := errors.New("boom")
	f := &flowdef.Flow{ID: "f"}
	none := &memTap{only: map[string]bool{}}
	for name, ref := range map[string]*tapRef{"no tap": nil, "a tap that wants nothing": {tap: none, flow: f}} {
		allocs := testing.AllocsPerRun(100, func() {
			ref.left(n, StatusReceived, m, nil)
			ref.left(n, StatusFailed, m, err)
			ref.completed(n, m)
			ref.routed(n, routes)
		})
		if allocs != 0 {
			t.Errorf("%s: %v allocations per run, want 0", name, allocs)
		}
	}
	if len(none.list) != 0 {
		t.Error("a tap that wants nothing was told something")
	}

	// A whole message through six steps costs the same with such a tap as without.
	bf := benchFlow()
	ctx := context.Background()
	path := func(ref *tapRef) float64 {
		return testing.AllocsPerRun(200, func() {
			if _, err := executeWith(ctx, bf, benchMessage(), nil, nil, nil, ref); err != nil {
				t.Fatal(err)
			}
		})
	}
	if off, quiet := path(nil), path(&tapRef{tap: none, flow: bf}); off != quiet {
		t.Errorf("a message costs %v allocations without a tap and %v with one that wants nothing", off, quiet)
	}
}

// quietTap wants nothing, as the tap of a runtime without subscriptions: one
// atomic load.
type quietTap struct {
	subscribed atomic.Pointer[map[string]bool]
}

func (q *quietTap) Wants(_, step string) bool {
	s := q.subscribed.Load()
	return s != nil && (*s)[step]
}

func (q *quietTap) Emit(_ *flowdef.Flow, _ *flowdef.Node, _ string, _ int, m message.Message, _ error, _ time.Time) {
	_ = m.Copy() // what a subscription does: a copy for the subscriber
}

// BenchmarkPathTapOff is the message of BenchmarkPathHistoryOff in a flow
// whose tap nobody subscribed to: what a flow of a service pays.
func BenchmarkPathTapOff(b *testing.B) {
	f := benchFlow()
	ctx := context.Background()
	ref := &tapRef{tap: &quietTap{}, flow: f}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := executeWith(ctx, f, benchMessage(), nil, nil, nil, ref); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPathTapOn is the same message with one subscriber on one of the
// six steps: one copy of the message per message.
func BenchmarkPathTapOn(b *testing.B) {
	f := benchFlow()
	ctx := context.Background()
	q := &quietTap{}
	q.subscribed.Store(&map[string]bool{"s3": true})
	ref := &tapRef{tap: q, flow: f}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := executeWith(ctx, f, benchMessage(), nil, nil, nil, ref); err != nil {
			b.Fatal(err)
		}
	}
}
