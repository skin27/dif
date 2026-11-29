package engine

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

// memRecorder is a Recorder that keeps the transitions it gets and checks,
// for each, what a history relies on: the image a transition was compared
// with is the message as it was recorded in the parent state.
type memRecorder struct {
	mu       sync.Mutex
	list     []Transition               // Before and After are copies
	states   map[string]message.Message // the message in every state
	problems []string
	off      bool // stores nothing
}

func (m *memRecorder) Record(t Transition) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.off {
		return ""
	}
	if m.states == nil {
		m.states = map[string]message.Message{}
	}
	id := fmt.Sprintf("s%d", len(m.list)+1)
	problem := func(format string, args ...any) {
		m.problems = append(m.problems, fmt.Sprintf("%s %s %s: ", id, t.Status, t.Step)+fmt.Sprintf(format, args...))
	}
	parent, known := m.states[t.Parent]
	switch {
	case t.Parent != "" && !known:
		if !t.Full {
			problem("parent %q was never recorded", t.Parent)
		}
	case t.Before != nil && !t.Full:
		if stateOf(t.Before) != t.Parent {
			problem("parent %q is not the state of the image, %q", t.Parent, stateOf(t.Before))
		}
		if !sameContent(t.Before, parent) {
			problem("the image differs from the message in parent state %s:\n image %v\nparent %v", t.Parent, t.Before, parent)
		}
	case t.Before == nil && !t.Full && t.After != nil:
		if !sameContent(t.After, parent) {
			problem("recorded as unchanged, but differs from parent state %s:\n   now %v\nparent %v", t.Parent, t.After, parent)
		}
	}
	if t.Exec == "" && len(m.list) > 0 && !t.Full {
		problem("no execution")
	}
	now := parent
	if t.After != nil {
		now = t.After.Copy()
		t.After = now
	}
	if t.Before != nil {
		t.Before = t.Before.Copy()
	}
	stored := now.Copy()
	if stored == nil {
		stored = message.Message{}
	}
	stored[message.State] = id
	m.states[id] = stored
	m.list = append(m.list, t)
	return id
}

// sameContent compares two messages, their states aside.
func sameContent(a, b message.Message) bool {
	a, b = a.Copy(), b.Copy()
	delete(a, message.State)
	delete(b, message.State)
	return reflect.DeepEqual(a, b)
}

// lines renders the transitions, one per line: its state, status and step,
// "<" its parent, and what else is set.
func (m *memRecorder) lines() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for i, t := range m.list {
		s := fmt.Sprintf("s%d %s %s <%s", i+1, t.Status, t.Step, t.Parent)
		if t.Link >= 0 {
			s += fmt.Sprintf(" link=%d", t.Link)
		}
		if len(t.Joins) > 0 {
			s += " joins=" + strings.Join(t.Joins, ",")
		}
		if t.Full {
			s += " full"
		}
		if t.Detached {
			s += " detached"
		}
		out = append(out, s)
	}
	return out
}

func (m *memRecorder) check(t *testing.T, want ...string) {
	t.Helper()
	got := m.lines()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("transitions:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, p := range m.problems {
		t.Error(p)
	}
	for i, tr := range m.list {
		first := tr.Status == StatusReceived || tr.Status == StatusReleased || tr.Status == StatusReplayed || tr.Status == StatusResumed
		if first != (tr.Exec == "") {
			t.Errorf("s%d %s has execution %q", i+1, tr.Status, tr.Exec)
		}
	}
}

// recorded runs msg through f as a Runner with a recorder does.
func recorded(f *flowdef.Flow, msg message.Message) (*memRecorder, *Result, error) {
	mem := &memRecorder{}
	hist := &recording{rec: mem, flow: f}
	started := time.Now()
	res, err := executeWith(context.Background(), f, msg, nil, nil, hist, nil)
	hist.end(res, err, started)
	return mem, res, err
}

func TestHistoryOfALinearFlow(t *testing.T) {
	var ran []string
	f := linear(&ran, nil)
	in := message.New("x")
	in[message.State] = "upstream" // the state it left another flow in
	mem, res, err := recorded(f, in)
	if err != nil {
		t.Fatal(err)
	}
	mem.check(t,
		"s1 received a <upstream full",
		"s2 completed b <s1",
		"s3 completed c <s2",
		"s4 exchange.completed  <s3",
	)
	if res.Message[message.State] != "s3" {
		t.Errorf("the message ends in state %v, want s3", res.Message[message.State])
	}
	first, step, end := mem.list[0], mem.list[1], mem.list[3]
	if first.Flow != f || first.Exec != "" || step.Exec != "s1" || end.Exec != "s1" {
		t.Errorf("executions = %q, %q, %q; want the first state as the execution of the others", first.Exec, step.Exec, end.Exec)
	}
	if first.Kind != flowdef.Source || step.Kind != flowdef.Action || step.Attempts != 1 || step.Time.IsZero() {
		t.Errorf("step = %+v", step)
	}
	// The trail entry of a step is part of what the step changed.
	if b, a := step.Before[message.Trail], step.After[message.Trail]; b != "source:a" || a != "source:a action:b" {
		t.Errorf("trail before %q and after %q the step", b, a)
	}
	if first.After[message.OriginalBody] != "x" {
		t.Errorf("the first state is not the message as the flow normalized it: %v", first.After)
	}
	if end.After != nil || end.Before != nil || end.MessageID != in[message.MessageID] || end.CorrelationID != in[message.CorrelationID] || end.TraceID != in[message.TraceID] {
		t.Errorf("end = %+v, want the identity of the message and no message", end)
	}
}

func TestHistoryOfAFailure(t *testing.T) {
	var ran []string
	boom := errors.New("boom")
	mem, _, err := recorded(linear(&ran, boom), message.New("x"))
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	mem.check(t,
		"s1 received a < full",
		"s2 failed b <s1",
		"s3 exchange.failed b <s2",
	)
	failed, end := mem.list[1], mem.list[2]
	if failed.Error != "boom" || failed.ErrorClass != "*errors.errorString" || failed.Attempts != 1 || failed.After[message.Step] != "b" {
		t.Errorf("failed = %+v", failed)
	}
	if end.Error != "boom" || end.ErrorClass != "*errors.errorString" || end.Attempts != 1 || end.Handler != "" {
		t.Errorf("end = %+v", end)
	}
}

func TestHistoryOfAnErrorRoute(t *testing.T) {
	var ran []string
	boom := errors.New("boom")
	f := withError(&ran, tagger{&ran, "x", boom}, 0)
	mem, res, err := recorded(f, message.New("-"))
	if err != nil {
		t.Fatal(err)
	}
	mem.check(t,
		"s1 received a < full",
		"s2 failed x <s1",
		"s3 caught h <s2",
		"s4 completed z <s3",
		"s5 exchange.handled x <s4",
	)
	caught, end := mem.list[2], mem.list[4]
	if caught.Kind != "error" || caught.Handler != "h" || caught.After[ErrorMessage] != "boom" || caught.Before[ErrorMessage] != nil {
		t.Errorf("caught = %+v, want the message as it enters the error route", caught)
	}
	if !strings.HasSuffix(caught.After[message.Trail].(string), "error:h") {
		t.Errorf("trail of the caught message = %v", caught.After[message.Trail])
	}
	if end.Handler != "h" || end.Error != "boom" {
		t.Errorf("end = %+v", end)
	}
	if res.Message[message.State] != "s4" {
		t.Errorf("the message ends in state %v", res.Message[message.State])
	}

	// A handler that restores the original message: the caught state has it.
	ran = nil
	f = withError(&ran, tagger{&ran, "x", boom}, 0)
	f.Error.UseOriginalMessage = true
	in := message.New("-")
	in["h"] = "kept"
	mem, _, err = recorded(f, in)
	if err != nil {
		t.Fatal(err)
	}
	mem.check(t, "s1 received a < full", "s2 failed x <s1", "s3 caught h <s2", "s4 completed z <s3", "s5 exchange.handled x <s4")
	if c := mem.list[2]; c.After[message.Body] != "-" || c.Before[message.Body] != "-x" || c.After["h"] != "kept" {
		t.Errorf("caught with the original message: before %v, after %v", c.Before, c.After)
	}

	// An error route that fails: the message failed.
	ran = nil
	f = withError(&ran, tagger{&ran, "x", boom}, 0)
	f.Error.Route.Processor = tagger{&ran, "z", errors.New("worse")}
	mem, _, err = recorded(f, message.New("-"))
	if err == nil {
		t.Fatal("the failing error route handled the failure")
	}
	mem.check(t, "s1 received a < full", "s2 failed x <s1", "s3 caught h <s2", "s4 failed z <s3", "s5 exchange.failed x <s4")
}

func TestHistoryCountsAttemptsInOneTransition(t *testing.T) {
	var ran []string
	calls := 0
	mem, _, err := recorded(withError(&ran, flaky{&calls, 2}, 3), message.New("-"))
	if err != nil {
		t.Fatal(err)
	}
	mem.check(t, "s1 received a < full", "s2 completed x <s1", "s3 completed y <s2", "s4 exchange.completed  <s3")
	if got := mem.list[1].Attempts; got != 3 {
		t.Errorf("attempts = %d, want 3: two failures and the success, in one transition", got)
	}

	calls = 0
	mem, _, err = recorded(withError(&ran, flaky{&calls, 9}, 2), message.New("-"))
	if err != nil {
		t.Fatal(err)
	}
	if got := mem.lines()[1]; got != "s2 failed x <s1" || mem.list[1].Attempts != 3 {
		t.Errorf("%s with %d attempts, want one failed transition with 3", got, mem.list[1].Attempts)
	}
	if end := mem.list[len(mem.list)-1]; end.Status != StatusExchangeHandled || end.Attempts != 3 {
		t.Errorf("end = %+v", end)
	}
}

func TestHistoryOfARouter(t *testing.T) {
	var ran []string
	f := routed(&ran, nil, func(m message.Message) []stepdef.Route {
		return []stepdef.Route{{Next: 0, Message: m.Copy()}, {Next: 1, Message: m}}
	})
	mem, res, err := recorded(f, message.New("-"))
	if err != nil {
		t.Fatal(err)
	}
	mem.check(t,
		"s1 received a < full",
		"s2 completed r <s1",
		"s3 routed r <s2 link=0",
		"s4 routed r <s2 link=1",
		"s5 completed x <s3",
		"s6 completed y <s5",
		"s7 completed z <s4",
		"s8 exchange.completed  <s7",
	)
	if res.Message[message.State] != "s7" {
		t.Errorf("the message ends in state %v", res.Message[message.State])
	}

	// A detached route, and a part with an identity of its own.
	var part message.Message
	f = routed(&ran, nil, func(m message.Message) []stepdef.Route {
		part = m.Child("part")
		return []stepdef.Route{{Next: 1, Message: part}, {Next: 0, Message: m.Copy(), Detached: true}}
	})
	mem, _, err = recorded(f, message.New("-"))
	if err != nil {
		t.Fatal(err)
	}
	mem.check(t,
		"s1 received a < full",
		"s2 completed r <s1",
		"s3 routed r <s2 link=1",
		"s4 routed r <s2 link=0 detached",
		"s5 completed z <s3",
		"s6 completed x <s4 detached",
		"s7 completed y <s6 detached",
		"s8 exchange.completed  <s5",
	)
	if r := mem.list[2]; r.After[message.MessageID] == r.Before[message.MessageID] || r.After[message.CausationID] != r.Before[message.MessageID] {
		t.Errorf("the part has the identity of the message it comes from: %v", r.After)
	}
}

func TestHistoryOfParallelBranches(t *testing.T) {
	var mu sync.Mutex
	tag := func(id string) actionFn {
		return func(_ context.Context, m message.Message) (message.Message, error) {
			mu.Lock()
			defer mu.Unlock()
			m["by"] = id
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
	f := &flowdef.Flow{Source: &flowdef.Node{ID: "a", Kind: flowdef.Source, Next: []*flowdef.Node{router}}}
	mem, _, err := recorded(f, message.New("-"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range mem.problems {
		t.Error(p)
	}
	// The branches run side by side: their order differs, their parents do not.
	parents := map[string]string{}
	ids := map[string]string{}
	for i, tr := range mem.list {
		key := tr.Status + " " + tr.Step
		if tr.Link >= 0 {
			key += fmt.Sprint(" ", tr.Link)
		}
		parents[key], ids[key] = tr.Parent, fmt.Sprintf("s%d", i+1)
	}
	if len(mem.list) != 12 {
		t.Fatalf("%d transitions, want 12:\n%s", len(mem.list), strings.Join(mem.lines(), "\n"))
	}
	for i, id := range []string{"b0", "b1", "b2"} {
		route := fmt.Sprintf("routed r %d", i)
		if parents[route] != ids["completed r"] || parents["completed "+id] != ids[route] || parents["completed "+id+"-end"] != ids["completed "+id] {
			t.Errorf("branch %s: routed <%s, %s <%s, %s-end <%s", id, parents[route], id, parents["completed "+id], id, parents["completed "+id+"-end"])
		}
	}
	if parents["exchange.completed "] != ids["completed b2-end"] {
		t.Errorf("the exchange ends in %s, want the end of the last branch", parents["exchange.completed "])
	}
}

func TestHistoryOfAGatherer(t *testing.T) {
	var ran []string
	var got []stepdef.Outcome
	f := gathered(&ran, nil, &got, func(m message.Message, o []stepdef.Outcome) ([]stepdef.Route, error) {
		m[message.Body] = "merged(" + o[0].Message[message.Body].(string) + ")"
		return []stepdef.Route{{Next: 1, Message: m}}, nil
	})
	mem, _, err := recorded(f, message.New("-"))
	if err != nil {
		t.Fatal(err)
	}
	mem.check(t,
		"s1 received a < full",
		"s2 completed r <s1",
		"s3 routed r <s2 link=0",
		"s4 routed r <s2 link=1 detached",
		"s5 completed x <s3",
		"s6 completed y <s5",
		"s7 completed z <s4 detached",
		"s8 gathered r <s2 joins=s6",
		"s9 routed r <s8 link=1",
		"s10 completed z <s9",
		"s11 exchange.completed  <s10",
	)
	if g := mem.list[7]; g.Before[message.Body] != "-" || g.After[message.Body] != "merged(-x)" {
		t.Errorf("gathered: before %v, after %v", g.Before[message.Body], g.After[message.Body])
	}

	// A failing branch is an outcome too; a gatherer that fails, fails its step.
	ran = nil
	f = gathered(&ran, errors.New("boom"), &got, func(m message.Message, o []stepdef.Outcome) ([]stepdef.Route, error) {
		m["seen"] = len(o)
		return nil, errors.New("cannot merge")
	})
	mem, _, err = recorded(f, message.New("-"))
	if err == nil {
		t.Fatal("no error")
	}
	mem.check(t,
		"s1 received a < full",
		"s2 completed r <s1",
		"s3 routed r <s2 link=0",
		"s4 routed r <s2 link=1 detached",
		"s5 failed x <s3",
		"s6 completed z <s4 detached",
		"s7 failed r <s2",
		"s8 exchange.failed r <s7",
	)
	if failed := mem.list[6]; failed.After["seen"] != 1 || failed.Before["seen"] != nil || failed.Error != "cannot merge" {
		t.Errorf("failed gather = %+v", failed)
	}
}

func TestHistoryOfALooper(t *testing.T) {
	var ran, ins []string
	f := routed(&ran, nil, nil)
	r := f.Source.Next[0]
	r.Processor = looperStub{rounds: 2, failAt: -1, ins: &ins}
	mem, res, err := recorded(f, message.New("-"))
	if err != nil {
		t.Fatal(err)
	}
	mem.check(t,
		"s1 received a < full",
		"s2 routed r <s1 link=0", // round 0
		"s3 completed x <s2",
		"s4 completed y <s3",
		"s5 routed r <s4 link=0", // round 1, from the outcome of round 0
		"s6 completed x <s5",
		"s7 completed y <s6",
		"s8 routed r <s7 link=1", // the last round
		"s9 completed z <s8",
		"s10 completed r <s9",
		"s11 exchange.completed  <s10",
	)
	if res.Message[message.Body] != "-xxz" || res.Message[message.State] != "s10" {
		t.Errorf("result = %v", res.Message)
	}

	ran, ins = nil, nil
	r.Processor = looperStub{rounds: 3, failAt: 1, ins: &ins}
	mem, _, err = recorded(f, message.New("-"))
	if err == nil {
		t.Fatal("no error")
	}
	mem.check(t,
		"s1 received a < full",
		"s2 routed r <s1 link=0",
		"s3 completed x <s2",
		"s4 completed y <s3",
		"s5 failed r <s4",
		"s6 exchange.failed r <s5",
	)
}

func TestHistoryOfObserverChains(t *testing.T) {
	var ran []string
	f := linear(&ran, nil)
	b := f.Source.Next[0]
	seen := &flowdef.Node{ID: "seen", Kind: flowdef.Action, Processor: tagger{&ran, "!", nil}}
	b.After = []*flowdef.Node{{ID: "obs", Kind: flowdef.Action, Processor: stub{&ran, "obs", nil}, Next: []*flowdef.Node{seen}}}
	mem, _, err := recorded(f, message.New("-"))
	if err != nil {
		t.Fatal(err)
	}
	mem.check(t,
		"s1 received a < full",
		"s2 completed b <s1",
		"s3 completed obs <s2 full detached", // a copy: whole, under the state of its step
		"s4 completed seen <s3 detached",
		"s5 completed c <s2",
		"s6 exchange.completed  <s5",
	)

	ran = nil
	boom := errors.New("boom")
	f = linear(&ran, boom)
	b = f.Source.Next[0]
	b.OnError = []*flowdef.Node{{ID: "alarm", Kind: flowdef.Sink, Processor: sinkStub{stub{&ran, "alarm", nil}}}}
	mem, _, err = recorded(f, message.New("-"))
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	mem.check(t,
		"s1 received a < full",
		"s2 failed b <s1",
		"s3 completed alarm <s2 full detached",
		"s4 exchange.failed b <s2",
	)
	if alarm := mem.list[2]; alarm.After[ErrorMessage] != "boom" || alarm.After[message.StepTarget] != "b" {
		t.Errorf("the observer's message = %v, want the error headers", alarm.After)
	}
}

func TestHistoryOfInvalidLinks(t *testing.T) {
	reject := func(context.Context, message.Message) error { return errors.New("not json") }
	var ran []string
	f := linear(&ran, nil)
	f.Source.LinkValidators = []func(context.Context, message.Message) error{reject}
	mem, _, err := recorded(f, message.New("-"))
	if err == nil {
		t.Fatal("no error")
	}
	mem.check(t, "s1 received a < full", "s2 failed a <s1", "s3 exchange.failed a <s2")

	f = linear(&ran, nil)
	f.Source.Next[0].LinkValidators = []func(context.Context, message.Message) error{reject}
	mem, _, _ = recorded(f, message.New("-"))
	mem.check(t, "s1 received a < full", "s2 failed b <s1", "s3 exchange.failed b <s2")
	if mem.list[1].Before == nil {
		t.Error("the failure of a link after the step lost what the step changed")
	}

	f = routed(&ran, nil, func(m message.Message) []stepdef.Route { return []stepdef.Route{{Next: 1, Message: m}} })
	f.Source.Next[0].LinkValidators = []func(context.Context, message.Message) error{nil, reject}
	mem, _, _ = recorded(f, message.New("-"))
	mem.check(t, "s1 received a < full", "s2 completed r <s1", "s3 routed r <s2 link=1", "s4 failed r <s3", "s5 exchange.failed r <s4")
}

func TestHistoryJoinsTheStateOfAReply(t *testing.T) {
	reply := message.New("reply")
	reply[message.State] = "other-flow"
	x := &flowdef.Node{ID: "call", Kind: flowdef.Action, Processor: actionFn(func(context.Context, message.Message) (message.Message, error) { return reply, nil })}
	f := &flowdef.Flow{Source: &flowdef.Node{ID: "a", Kind: flowdef.Source, Next: []*flowdef.Node{x}}}
	mem, res, err := recorded(f, message.New("-"))
	if err != nil {
		t.Fatal(err)
	}
	mem.check(t, "s1 received a < full", "s2 completed call <s1 joins=other-flow", "s3 exchange.completed  <s2")
	if res.Message[message.State] != "s2" {
		t.Errorf("the reply keeps state %v", res.Message[message.State])
	}
}

func TestRunnerRecordsExchanges(t *testing.T) {
	r, src, results := setup()
	mem := &memRecorder{}
	r.SetRecorder(mem)
	must(t, r.Start())
	defer r.Stop()

	src <- message.New("ok")
	got := next(t, results)
	if got.err != nil || got.res.Message[message.State] != "s2" {
		t.Fatalf("result = %+v, %v", got.res, got.err)
	}
	src <- message.New("fail")
	if got = next(t, results); got.err == nil {
		t.Fatal("no failure")
	}
	eventually(t, func() bool { return len(mem.lines()) == 6 })
	mem.check(t,
		"s1 received s < full",
		"s2 completed f <s1",
		"s3 exchange.completed  <s2",
		"s4 received s < full",
		"s5 failed f <s4",
		"s6 exchange.failed f <s5",
	)
	if mem.list[1].Exec != "s1" || mem.list[4].Exec != "s4" || mem.list[5].Exec != "s4" {
		t.Errorf("every message is an execution of its own: %q, %q, %q", mem.list[1].Exec, mem.list[4].Exec, mem.list[5].Exec)
	}

	// Without a recorder nothing is recorded and the message carries no state.
	r.SetRecorder(nil)
	src <- message.New("ok")
	got = next(t, results)
	if _, ok := got.res.Message[message.State]; ok || len(mem.lines()) != 6 {
		t.Errorf("recorded without a recorder: %v", got.res.Message)
	}
}

func TestRunnerRecordsReleasedMessages(t *testing.T) {
	h := &holder{out: make(chan message.Message)}
	r, results := releaserRunner(h, true)
	mem := &memRecorder{}
	r.SetRecorder(mem)
	must(t, r.Start())
	defer r.Stop()

	held := message.New("one")
	held[message.State] = "held" // the state of the message the step made it from
	h.out <- held
	if got := next(t, results); got.err != nil {
		t.Fatal(got.err)
	}
	h.out <- message.New("fail")
	if got := next(t, results); got.err != nil || got.res.Err == nil {
		t.Fatalf("result = %+v, %v; want the failure handled", got.res, got.err)
	}
	eventually(t, func() bool { return len(mem.lines()) == 8 })
	mem.check(t,
		"s1 released h <held full",
		"s2 completed f <s1",
		"s3 exchange.completed  <s2",
		"s4 released h < full",
		"s5 failed f <s4",
		"s6 caught e <s5",
		"s7 completed r <s6",
		"s8 exchange.handled f <s7",
	)
	if mem.list[0].Kind != flowdef.Router {
		t.Errorf("released at a %s, want the step that released it", mem.list[0].Kind)
	}
}

func TestTraceAndRunDoNotRecord(t *testing.T) {
	r, _, _ := setup()
	mem := &memRecorder{}
	r.SetRecorder(mem)
	res, _, err := r.Trace(context.Background(), message.New("x"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := res.Message[message.State]; ok || len(mem.lines()) != 0 {
		t.Errorf("a trace was recorded: %v", mem.lines())
	}
	var ran []string
	res, err = Run(context.Background(), linear(&ran, nil), message.New("x"))
	if _, ok := res.Message[message.State]; ok || err != nil {
		t.Errorf("Run left a state on the message: %v, %v", res.Message, err)
	}
}

func TestRecorderThatStoresNothing(t *testing.T) {
	var ran []string
	f := linear(&ran, nil)
	mem := &memRecorder{off: true}
	hist := &recording{rec: mem, flow: f}
	res, err := executeWith(context.Background(), f, message.New("x"), nil, nil, hist, nil)
	hist.end(res, err, time.Now())
	if err != nil || len(ran) != 2 {
		t.Fatalf("the flow did not run: %v, %v", ran, err)
	}
	if _, ok := res.Message[message.State]; ok {
		t.Errorf("a state without a record: %v", res.Message[message.State])
	}
}

// TestRecordingOffAllocatesNothing: with history off, the recording of an
// execution is nil, and no helper called on it copies or allocates.
func TestRecordingOffAllocatesNothing(t *testing.T) {
	var h *recording
	if newRecording(nil, nil) != nil {
		t.Fatal("a recording without a recorder")
	}
	n := &flowdef.Node{ID: "n", Kind: flowdef.Action}
	eh := &flowdef.ErrorHandler{ID: "e"}
	m := message.New("x")
	routes := []stepdef.Route{{Message: m}}
	outcomes := []stepdef.Outcome{{Message: m}}
	res := &Result{Message: m}
	err := errors.New("boom")
	started := time.Now()
	r := &run{}
	allocs := testing.AllocsPerRun(100, func() {
		if h.image(m) != nil {
			t.Fatal("an image without a recording")
		}
		h.begin(n, StatusReceived, m)
		h.beginAt(n, StatusReplayed, 0, "note", m)
		h.step(n, StatusCompleted, nil, m, false, false, 0, err, 1)
		h.routes(n, m, routes, false, false)
		h.gathered(n, nil, m, outcomes)
		h.caught(eh, nil, m)
		h.settle(res, err)
		h.end(res, err, started)
		if r.hist != nil {
			r.takeFull()
		}
	})
	if allocs != 0 {
		t.Errorf("%v allocations per run with history off, want 0", allocs)
	}
	if _, ok := m[message.State]; ok {
		t.Error("a nil recording put a state on the message")
	}
}

// benchFlow is source -> 5 actions that each set a header -> sink.
func benchFlow() *flowdef.Flow {
	var next []*flowdef.Node
	next = []*flowdef.Node{{ID: "out", Kind: flowdef.Sink, Processor: funcSinkB(func(context.Context, message.Message) error { return nil })}}
	for i := 5; i >= 1; i-- {
		key := fmt.Sprintf("h%d", i)
		next = []*flowdef.Node{{ID: fmt.Sprintf("s%d", i), Kind: flowdef.Action, Next: next,
			Processor: actionFn(func(_ context.Context, m message.Message) (message.Message, error) { m[key] = "v"; return m, nil })}}
	}
	return &flowdef.Flow{ID: "bench", Source: &flowdef.Node{ID: "in", Kind: flowdef.Source, Next: next}}
}

type funcSinkB func(context.Context, message.Message) error

func (f funcSinkB) Consume(ctx context.Context, m message.Message) error { return f(ctx, m) }

func benchMessage() message.Message {
	m := message.Message{message.Body: "payload", message.MessageID: "m", message.CorrelationID: "m", message.TraceID: "t", "a": "1", "b": "2"}
	return m
}

// BenchmarkPathHistoryOff is a message through 6 steps without history: what
// every flow pays. It uses only Run, so that it also runs on the engine as it
// was before history.
func BenchmarkPathHistoryOff(b *testing.B) {
	f := benchFlow()
	ctx := context.Background()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := Run(ctx, f, benchMessage()); err != nil {
			b.Fatal(err)
		}
	}
}

// constRecorder stores nothing and names every state the same: what is left
// is the engine's side of history, the images and the calls.
type constRecorder struct{}

func (constRecorder) Record(Transition) string { return "1.14.1" }

// BenchmarkPathHistoryOn is the same message with a recorder that costs
// nothing: the overhead of the engine itself when history is on.
func BenchmarkPathHistoryOn(b *testing.B) {
	f := benchFlow()
	ctx := context.Background()
	ref := &recorderRef{constRecorder{}}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		started := time.Now()
		hist := newRecording(ref, f)
		res, err := executeWith(ctx, f, benchMessage(), nil, nil, hist, nil)
		if err != nil {
			b.Fatal(err)
		}
		hist.end(res, err, started)
	}
}
