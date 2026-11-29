package engine

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	flowdef "dif/flows/definition"
	"dif/message"
)

func TestMainPath(t *testing.T) {
	var ran []string
	sink := func(id string) *flowdef.Node {
		return &flowdef.Node{ID: id, Kind: flowdef.Sink, Processor: sinkStub{stub{&ran, id, nil}}}
	}
	action := func(id string, next ...*flowdef.Node) *flowdef.Node {
		return &flowdef.Node{ID: id, Kind: flowdef.Action, Processor: stub{&ran, id, nil}, Next: next}
	}
	source := func(next ...*flowdef.Node) *flowdef.Flow {
		return &flowdef.Flow{Source: &flowdef.Node{ID: "in", Kind: flowdef.Source, Next: next}}
	}
	router := &flowdef.Node{ID: "route", Kind: flowdef.Router, Processor: routerStub{}, Next: []*flowdef.Node{sink("x"), sink("y")}}
	single := &flowdef.Node{ID: "filter", Kind: flowdef.Router, Processor: routerStub{}, Next: []*flowdef.Node{sink("x")}}
	hold := &flowdef.Node{ID: "hold", Kind: flowdef.Router, Processor: &holder{}, Next: []*flowdef.Node{sink("x")}}
	loop := action("a")
	loop.Next = []*flowdef.Node{action("b", loop)}
	tests := []struct {
		name string
		flow *flowdef.Flow
		want string
	}{
		{"a chain of actions and a sink", chain(&ran, ""), "b c d"},
		{"up to a router", source(action("a", action("b", router))), "a b"},
		{"up to a router with one link", source(action("a", single)), "a"},
		{"up to a step that releases", source(action("a", hold)), "a"},
		{"a router first", source(router), ""},
		{"a source alone", source(), ""},
		{"a step without a processor", source(action("a", &flowdef.Node{ID: "none", Kind: flowdef.Action})), "a"},
		{"links that lead back", source(loop), "a b"},
	}
	for _, tc := range tests {
		if got := strings.Join(mainPath(tc.flow), " "); got != tc.want {
			t.Errorf("%s: main path = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSameUserContent(t *testing.T) {
	a := message.Message{message.Body: []byte("x"), "h": "1", "list": []any{"a", 1}, message.Trail: "one", message.State: "1.14.0"}
	same := message.Message{message.Body: []byte("x"), "h": "1", "list": []any{"a", 1}, message.Trail: "another", message.Vars: map[string]any{"v": 1}}
	if !sameUserContent(a, same) || !sameUserContent(same, a) {
		t.Error("messages that differ in metadata only are not the same")
	}
	for name, other := range map[string]message.Message{
		"another body":   {message.Body: []byte("y"), "h": "1", "list": []any{"a", 1}},
		"another header": {message.Body: []byte("x"), "h": "2", "list": []any{"a", 1}},
		"a header less":  {message.Body: []byte("x"), "list": []any{"a", 1}},
		"a header more":  {message.Body: []byte("x"), "h": "1", "list": []any{"a", 1}, "extra": ""},
		"another type":   {message.Body: "x", "h": "1", "list": []any{"a", 1}},
		"no body":        {"h": "1", "list": []any{"a", 1}, "b": nil},
	} {
		if sameUserContent(a, other) || sameUserContent(other, a) {
			t.Errorf("%s: the same", name)
		}
	}
}

// fakeCheckpointer answers with what a test gives it, and counts the calls.
type fakeCheckpointer struct {
	cp    Checkpoint
	found bool
	err   error
	calls int
	path  []string
}

func (c *fakeCheckpointer) Checkpoint(flow, id string, path []string) (Checkpoint, bool, error) {
	c.calls++
	c.path = path
	cp := c.cp
	cp.Message, cp.Entry = cp.Message.Copy(), cp.Entry.Copy()
	return cp, c.found, c.err
}

// TestResumeOfARedelivery: a flow that resumes continues a redelivered
// message after the step its checkpoint names, with the message of the
// checkpoint, and only when what arrives is the message that got that far.
func TestResumeOfARedelivery(t *testing.T) {
	// The delivery: body "order", header customer, from state "1.20.0".
	delivery := func() message.Message {
		m := message.Message{message.Body: "order", "customer": "c-1", message.MessageID: "m1", message.CorrelationID: "m1", message.TraceID: "t1",
			message.State: "1.20.0", message.Redelivery: 2}
		return m
	}
	entry := message.Message{message.Body: "order", "customer": "c-1", message.MessageID: "m1", message.CorrelationID: "m1", message.State: "1.40.0", message.Trail: "flow:chain source:in"}
	// As step c left it, in the delivery before.
	after := message.Message{message.Body: "order", "customer": "c-1", "charged": "yes", message.MessageID: "m1", message.CorrelationID: "m1", message.TraceID: "t1",
		message.State: "1.90.2", message.Trail: "flow:chain source:in action:b action:c", message.OriginalBody: "order", message.Vars: map[string]any{"receipt": "r-1"}}
	good := Checkpoint{Next: 2, Message: after, Entry: entry, Parent: "1.20.0"}

	tests := []struct {
		name    string
		cp      *fakeCheckpointer
		change  func(f *flowdef.Flow, m message.Message)
		ran     string
		asked   int
		history []string
	}{
		{name: "it continues after the last step that completed",
			cp: &fakeCheckpointer{cp: good, found: true}, ran: "d", asked: 1,
			history: []string{"s1 resumed c <1.90.2 link=0 full", "s2 completed d <s1", "s3 exchange.completed  <s2"}},
		{name: "nothing completed before: from the start",
			cp: &fakeCheckpointer{}, ran: "b c d", asked: 1,
			history: []string{"s1 received in <1.20.0 full", "s2 completed b <s1", "s3 completed c <s2", "s4 completed d <s3", "s5 exchange.completed  <s4"}},
		{name: "another body under the same id: from the start",
			cp: &fakeCheckpointer{cp: good, found: true}, change: func(_ *flowdef.Flow, m message.Message) { m[message.Body] = "another order" },
			ran: "b c d", asked: 1},
		{name: "another header: from the start",
			cp: &fakeCheckpointer{cp: good, found: true}, change: func(_ *flowdef.Flow, m message.Message) { m["customer"] = "c-2" },
			ran: "b c d", asked: 1},
		{name: "it comes from another state: from the start",
			cp: &fakeCheckpointer{cp: good, found: true}, change: func(_ *flowdef.Flow, m message.Message) { m[message.State] = "1.21.0" },
			ran: "b c d", asked: 1},
		{name: "the checkpoint cannot be read: from the start",
			cp: &fakeCheckpointer{cp: good, found: true, err: errors.New("disk")}, ran: "b c d", asked: 1},
		{name: "a checkpoint beyond the path: from the start",
			cp: &fakeCheckpointer{cp: Checkpoint{Next: 4, Message: after, Entry: entry, Parent: "1.20.0"}, found: true}, ran: "b c d", asked: 1},
		{name: "a first delivery is not asked about",
			cp: &fakeCheckpointer{cp: good, found: true}, change: func(_ *flowdef.Flow, m message.Message) { delete(m, message.Redelivery) },
			ran: "b c d", asked: 0},
		{name: "a flow that does not resume is not asked about",
			cp: &fakeCheckpointer{cp: good, found: true}, change: func(f *flowdef.Flow, _ message.Message) { f.Resume = false },
			ran: "b c d", asked: 0},
		{name: "the delivery before completed: no step runs",
			cp: &fakeCheckpointer{cp: Checkpoint{Next: 3, Message: after, Entry: entry, Parent: "1.20.0", Finished: true}, found: true}, ran: "", asked: 1,
			history: []string{"s1 resumed d <1.90.2 link=0 full", "s2 exchange.completed  <s1"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var ran []string
			f := chain(&ran, "")
			f.Resume = true
			in := delivery()
			if tc.change != nil {
				tc.change(f, in)
			}
			r, results := replayRunner(f)
			mem := &memRecorder{}
			r.SetRecorder(mem)
			r.SetCheckpointer(tc.cp)
			must(t, r.Start())
			must(t, r.Send(in))
			got := next(t, results)
			must(t, r.Stop())
			if got.err != nil {
				t.Fatal(got.err)
			}
			if strings.Join(ran, " ") != tc.ran || tc.cp.calls != tc.asked {
				t.Errorf("ran %q, checkpointer asked %d times; want %q and %d", strings.Join(ran, " "), tc.cp.calls, tc.ran, tc.asked)
			}
			if tc.asked > 0 && !reflect.DeepEqual(tc.cp.path, []string{"b", "c", "d"}) {
				t.Errorf("the checkpointer was asked about path %v", tc.cp.path)
			}
			if _, ok := got.res.Message[message.Redelivery]; ok {
				t.Error("the message still says that it was redelivered")
			}
			if tc.history != nil {
				mem.check(t, tc.history...)
			}
			if tc.ran == "d" { // resumed: the message of the checkpoint goes on
				m := got.res.Message
				if v, _ := m.Var("receipt"); v != "r-1" || m["charged"] != "yes" || m[message.OriginalBody] != "order" ||
					m[message.Trail] != "flow:chain source:in action:b action:c resume:c sink:d" {
					t.Errorf("the resumed message = %v", m)
				}
				if first := mem.list[0]; first.Note != "delivery 2" || first.Status != StatusResumed {
					t.Errorf("resumed transition = %+v", first)
				}
				if s := r.Status(); s.Completed != 1 {
					t.Errorf("status = %+v", s)
				}
			}
		})
	}

	// Without a checkpointer a redelivery starts again, and nothing is asked.
	var ran []string
	f := chain(&ran, "")
	f.Resume = true
	r, results := replayRunner(f)
	must(t, r.Start())
	must(t, r.Send(delivery()))
	if got := next(t, results); got.err != nil || strings.Join(ran, " ") != "b c d" {
		t.Errorf("without a checkpointer: %v, ran %v", got.err, ran)
	}
	r.SetCheckpointer(&fakeCheckpointer{cp: good, found: true})
	r.SetCheckpointer(nil)
	ran = nil
	must(t, r.Send(delivery()))
	if got := next(t, results); got.err != nil || strings.Join(ran, " ") != "b c d" {
		t.Errorf("after the checkpointer was taken away: %v, ran %v", got.err, ran)
	}
	must(t, r.Stop())
}

// TestResumeUsesTheEntryForTheErrorRoute: an error handler that wants the
// original message back gets the one the flow received, not the checkpoint.
func TestResumeUsesTheEntryForTheErrorRoute(t *testing.T) {
	var ran []string
	f := chain(&ran, "d")
	f.Resume = true
	var got message.Message
	f.Error = &flowdef.ErrorHandler{ID: "err", UseOriginalMessage: true, Route: &flowdef.Node{ID: "dlq", Kind: flowdef.Sink,
		Processor: funcSinkB(func(_ context.Context, m message.Message) error { got = m.Copy(); return nil })}}
	entry := message.Message{message.Body: "order", message.MessageID: "m1"}
	after := message.Message{message.Body: "changed by c", "added": "by c", message.MessageID: "m1", message.State: "1.90.2"}
	r, results := replayRunner(f)
	r.SetCheckpointer(&fakeCheckpointer{cp: Checkpoint{Next: 2, Message: after, Entry: entry}, found: true})
	must(t, r.Start())
	must(t, r.Send(message.Message{message.Body: "order", message.MessageID: "m1", message.Redelivery: 3}))
	res := next(t, results)
	must(t, r.Stop())
	if res.err != nil || res.res.Err == nil || got[message.Body] != "order" || got["added"] != nil || got[ErrorStep] != "d" {
		t.Errorf("err %v, handled %v, the error route got %v", res.err, res.res, got)
	}
}
