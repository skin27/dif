package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"dif/message"
)

func openWriter(t *testing.T, dir string, o Options) *Writer {
	t.Helper()
	w, err := Open(dir, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return w
}

// sim plays a message through steps as the engine does: a copy before, the
// step's changes, one Append, and the id of the new state on the message.
type sim struct {
	t    *testing.T
	w    *Writer
	flow string
	msg  message.Message
	exec string
	ids  []string
	want map[string]message.Message // the message at every state
}

func newSim(t *testing.T, w *Writer, flow string, m message.Message) *sim {
	s := &sim{t: t, w: w, flow: flow, msg: m, want: map[string]message.Message{}}
	id := w.Append(Entry{Parent: text(m, message.State), Flow: flow, Step: "in", Kind: "source", Link: -1, Status: StatusReceived, Time: time.Now(), After: m, Full: true})
	s.exec = id
	s.stamp(id)
	return s
}

func (s *sim) stamp(id string) {
	s.t.Helper()
	if id == "" {
		s.t.Fatal("Append recorded nothing")
	}
	s.msg[message.State] = id
	s.ids = append(s.ids, id)
	s.want[id] = s.msg.Copy()
}

func (s *sim) step(step string, change func(message.Message)) string {
	s.t.Helper()
	before := s.msg.Copy()
	change(s.msg)
	id := s.w.Append(Entry{Exec: s.exec, Parent: text(before, message.State), Flow: s.flow, Step: step, Kind: "action", Link: -1,
		Status: StatusCompleted, Time: time.Now(), Duration: time.Millisecond, Attempts: 1, Before: before, After: s.msg})
	s.stamp(id)
	return id
}

func (s *sim) end(status string) string {
	return s.w.Append(Entry{Exec: s.exec, Parent: text(s.msg, message.State), Flow: s.flow, Link: -1, Status: status, Time: time.Now(),
		MessageID: text(s.msg, message.MessageID), CorrelationID: text(s.msg, message.CorrelationID), TraceID: text(s.msg, message.TraceID), Commit: true})
}

func all(t *testing.T, r *Reader, f Filter) []Transition {
	t.Helper()
	var out []Transition
	if _, err := r.Scan(context.Background(), Position{}, f, func(tr Transition) bool { out = append(out, tr); return true }); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDiff(t *testing.T) {
	trail := "flow:orders source:in action:validate"
	before := message.Message{"body": "a", "keep": 1, "gone": true, message.Trail: trail, "short": "ab", "bytes": []byte("x"), message.State: "1.14.0"}
	before.SetVar("n", 1)
	after := before.Copy()
	after["body"] = "b"
	delete(after, "gone")
	after[message.Trail] = trail + " action:enrich"
	after["short"] = "abc" // too short to be worth an append
	after["new"] = int64(7)
	after["bytes"] = []byte("x") // another slice, the same bytes
	after[message.State] = "1.99.1"
	after.SetVar("n", 2) // in place, in the copy's own map

	got := map[string]string{}
	for _, c := range diff(before, after, 1<<20) {
		got[c.Key] = c.Op
		if c.Key == message.Trail {
			var v struct{ V string }
			if err := json.Unmarshal(c.Value, &v); err != nil || v.V != " action:enrich" {
				t.Errorf("append stores %s, want only what was added", c.Value)
			}
		}
	}
	want := map[string]string{"body": OpSet, "gone": OpDelete, message.Trail: OpAppend, "short": OpSet, "new": OpSet, message.Vars: OpSet}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("diff = %v, want %v", got, want)
	}
	if cs := diff(before, before.Copy(), 1<<20); len(cs) != 0 {
		t.Errorf("a copy differs from its original: %v", cs)
	}
}

func TestSame(t *testing.T) {
	m := map[string]any{"a": 1}
	list := []any{1, "x"}
	tests := []struct {
		a, b any
		want bool
	}{
		{nil, nil, true}, {nil, "", false}, {"a", "a", true}, {"a", "b", false}, {1, 1, true}, {1, int64(1), false},
		{1.5, 1.5, true}, {true, true, true}, {[]byte("ab"), []byte("ab"), true}, {[]byte("ab"), []byte("ac"), false},
		{[]byte(nil), []byte{}, false}, {m, m, true}, {m, map[string]any{"a": 1}, true}, {m, map[string]any{"a": 2}, false},
		{list, list, true}, {list, []any{1, "x"}, true}, {list, []any{1}, false}, {[]string{"a"}, []string{"a"}, true},
		{json.Number("1"), json.Number("1"), true}, {uint8(1), uint8(2), false}, {"a", nil, false}, {m, nil, false},
		{struct{ f func() }{}, struct{ f func() }{}, true}, // not comparable: must not panic
	}
	for _, tt := range tests {
		if got := same(tt.a, tt.b); got != tt.want {
			t.Errorf("same(%#v, %#v) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestOmittedValues(t *testing.T) {
	w := openWriter(t, t.TempDir(), Options{MaxValueBytes: 64})
	type custom struct{ n int }
	m := message.New(strings.Repeat("x", 65))
	m["small"] = "ok"
	m["odd"] = custom{1}
	m["big"] = []byte(strings.Repeat("y", 100))
	s := newSim(t, w, "f", m)
	st, err := w.Reader().Message(s.exec)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(st.Incomplete, ","); got != "big,body,odd" {
		t.Errorf("Incomplete = %q, want big,body,odd", got)
	}
	if st.Message["small"] != "ok" || st.Message[message.MessageID] != m[message.MessageID] {
		t.Errorf("the values that fit were not stored: %v", st.Message)
	}
	if _, ok := st.Message["body"]; ok {
		t.Error("an omitted value is in the message")
	}
	reasons := map[string]Change{}
	for _, c := range st.Transition.Changes {
		reasons[c.Key] = c
	}
	if c := reasons["body"]; c.Omitted != OmittedSize || c.Size != 65 || c.Value != nil {
		t.Errorf("body = %+v, want omitted for its size of 65", c)
	}
	if c := reasons["odd"]; c.Omitted != OmittedType {
		t.Errorf("odd = %+v, want omitted for its type", c)
	}

	// A later step that sets the value to one that fits makes it whole again.
	id := s.step("shrink", func(m message.Message) { m["body"] = "small"; delete(m, "odd"); m["big"] = "b" })
	st, err = w.Reader().Message(id)
	if err != nil || len(st.Incomplete) != 0 || st.Message["body"] != "small" {
		t.Errorf("after the step: %v, incomplete %v, %v", st.Message, st.Incomplete, err)
	}
}

func TestRoundTripKeepsTypes(t *testing.T) {
	w := openWriter(t, t.TempDir(), Options{})
	m := message.New([]byte{0, 1, 2})
	m["int"], m["int64"], m["float"], m["bool"], m["nil"] = 42, int64(-1), 1.25, true, nil
	m["number"] = json.Number("3.10")
	m["list"], m["strings"] = []any{"a", 1, map[string]any{"k": []byte("v")}}, []string{"x", "y"}
	m[message.Inbound] = map[string]any{"Authorization": "Bearer t"}
	m[message.OriginalBody] = []byte{0, 1, 2}
	m.SetVar("total", 12)
	s := newSim(t, w, "types", m)
	s.step("vars", func(m message.Message) { m.SetVar("total", 13); m.SetVar("who", "me") })
	end := s.end(StatusExchangeCompleted)

	r := w.Reader()
	for _, id := range s.ids {
		st, err := r.Message(id)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(st.Message, s.want[id]) {
			t.Errorf("state %s:\n got %#v\nwant %#v", id, st.Message, s.want[id])
		}
	}
	// The end of the exchange changes nothing: it is the message of its parent.
	st, err := r.Message(end)
	if err != nil {
		t.Fatal(err)
	}
	want := s.msg.Copy()
	want[message.State] = end
	if !reflect.DeepEqual(st.Message, want) || !st.Transition.End() || st.Transition.MessageID != m[message.MessageID] {
		t.Errorf("end state = %#v (%+v)", st.Message, st.Transition)
	}

	tr, err := r.Get(s.ids[1])
	if err != nil {
		t.Fatal(err)
	}
	if tr.Parent != s.exec || tr.Exec != s.exec || tr.Flow != "types" || tr.Step != "vars" || tr.Status != StatusCompleted ||
		tr.Duration != time.Millisecond || tr.Attempts != 1 || tr.Link != -1 || tr.Snapshot || tr.MessageID != m[message.MessageID] {
		t.Errorf("transition = %+v", tr)
	}
	if len(tr.Changes) != 1 || tr.Changes[0].Key != message.Vars || tr.Changes[0].Op != OpSet {
		t.Errorf("changes = %+v, want only the variables", tr.Changes)
	}
	first, _ := r.Get(s.exec)
	if !first.Snapshot || first.Exec != s.exec || first.Parent != "" {
		t.Errorf("first transition = %+v, want a snapshot that is its own execution", first)
	}
	for _, id := range []string{"", "x", "1.2", "zz.1.0", "1.999999.0", "77.14.0"} {
		if _, err := r.Get(id); !errors.Is(err, ErrNotFound) {
			t.Errorf("Get(%q) = %v, want ErrNotFound", id, err)
		}
	}
}

func TestSnapshotEvery(t *testing.T) {
	w := openWriter(t, t.TempDir(), Options{SnapshotEvery: 4})
	s := newSim(t, w, "f", message.New("0"))
	for i := 1; i <= 10; i++ {
		s.step("s"+strconv.Itoa(i), func(m message.Message) { m[message.Body] = strconv.Itoa(i); m["h"+strconv.Itoa(i)] = i })
	}
	r := w.Reader()
	var depths []int
	for _, id := range s.ids {
		tr, err := r.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		_, depth, _ := parseState(id)
		if tr.Snapshot != (depth == 0) {
			t.Errorf("state %s: snapshot %v at depth %d", id, tr.Snapshot, depth)
		}
		depths = append(depths, depth)
		st, err := r.Message(id)
		if err != nil || !reflect.DeepEqual(st.Message, s.want[id]) {
			t.Errorf("state %s = %v, %v; want %v", id, st.Message, err, s.want[id])
		}
	}
	if got, want := fmt.Sprint(depths), "[0 1 2 3 0 1 2 3 0 1 2]"; got != want {
		t.Errorf("depths = %s, want %s: a snapshot every 4 records", got, want)
	}

	// Another message (a split part) does not continue the message before it.
	before := s.msg.Copy()
	part := s.msg.Child("part")
	id := w.Append(Entry{Exec: s.exec, Parent: text(before, message.State), Flow: "f", Step: "split", Kind: "router", Link: 0, Status: StatusRouted, Time: time.Now(), Before: before, After: part})
	tr, err := r.Get(id)
	if err != nil || !tr.Snapshot || tr.Link != 0 || tr.CausationID != before[message.MessageID] {
		t.Errorf("part = %+v, %v; want a snapshot of the new message on link 0", tr, err)
	}
	// Without a state to continue from, a record is whole.
	id = w.Append(Entry{Flow: "f", Status: StatusFailed, Link: -1, Time: time.Now(), After: message.New("lost")})
	if tr, err := r.Get(id); err != nil || !tr.Snapshot {
		t.Errorf("record without a parent = %+v, %v; want a snapshot", tr, err)
	}
}

func TestScanResumeLastWhereOutputs(t *testing.T) {
	w := openWriter(t, t.TempDir(), Options{})
	r := w.Reader()
	ctx := context.Background()
	run := func(flow, customer string, fail bool) *sim {
		m := message.New("order")
		m["customerId"] = customer
		s := newSim(t, w, flow, m)
		s.step("validate", func(m message.Message) { m["status"] = "validated" })
		if fail {
			before := s.msg.Copy()
			id := w.Append(Entry{Exec: s.exec, Parent: text(before, message.State), Flow: flow, Step: "charge", Kind: "action", Link: -1,
				Status: StatusFailed, Time: time.Now(), Error: "502 Bad Gateway", ErrorClass: "*errors.errorString", Attempts: 3, Before: before, After: s.msg})
			s.stamp(id)
			s.end(StatusExchangeFailed)
		} else {
			s.step("charge", func(m message.Message) { m["charged"] = true })
			s.end(StatusExchangeCompleted)
		}
		return s
	}
	a := run("orders", "123", false)
	b := run("orders", "456", true)

	// Resume: the returned position continues where the scan stopped.
	var seen []string
	next, err := r.Scan(ctx, Position{}, Filter{}, func(tr Transition) bool { seen = append(seen, tr.ID); return len(seen) < 3 })
	if err != nil || len(seen) != 3 {
		t.Fatalf("first scan: %v, %v", seen, err)
	}
	c := run("refunds", "123", false)
	if next, err = r.Scan(ctx, next, Filter{}, func(tr Transition) bool { seen = append(seen, tr.ID); return true }); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 12 {
		t.Fatalf("saw %d transitions, want 12, each once", len(seen))
	}
	for i := 1; i < len(seen); i++ {
		p, _, _ := parseState(seen[i-1])
		q, _, _ := parseState(seen[i])
		if !p.Before(q) {
			t.Fatalf("log order broken at %d: %s then %s", i, seen[i-1], seen[i])
		}
	}
	after, err := r.Scan(ctx, next, Filter{}, func(Transition) bool { t.Error("a transition after the end"); return true })
	if err != nil || after != next {
		t.Errorf("scan at the end = %v, %v; want %v", after, err, next)
	}
	// The cursor passes records that do not match.
	if got, _ := r.Scan(ctx, Position{}, Filter{Flow: "none"}, func(Transition) bool { return true }); got != next {
		t.Errorf("cursor of a scan without matches = %v, want the end %v", got, next)
	}

	// Filters.
	if got := all(t, r, Filter{Flow: "orders", Status: []string{StatusFailed}}); len(got) != 1 || got[0].Step != "charge" || got[0].Error != "502 Bad Gateway" || got[0].Attempts != 3 || got[0].MessageID != b.msg[message.MessageID] {
		t.Errorf("failed in orders = %+v", got)
	}
	if got := all(t, r, Filter{MessageID: text(a.msg, message.MessageID)}); len(got) != 4 {
		t.Errorf("transitions of the first message = %d, want 4 (the end of the exchange included)", len(got))
	}
	if got := all(t, r, Filter{Exec: c.exec}); len(got) != 4 || got[0].ID != c.exec {
		t.Errorf("transitions of an execution = %+v", got)
	}
	if got := all(t, r, Filter{CorrelationID: text(b.msg, message.CorrelationID), Step: "validate", Changes: true}); len(got) != 1 || len(got[0].Changes) == 0 {
		t.Errorf("by correlation and step, with changes = %+v", got)
	}
	if got := all(t, r, Filter{Since: time.Now().Add(time.Hour)}); len(got) != 0 {
		t.Errorf("since the future = %+v", got)
	}
	if got := all(t, r, Filter{Until: time.Now().Add(-time.Hour)}); len(got) != 0 {
		t.Errorf("until the past = %+v", got)
	}

	// Where: the transitions that set the value; an entry header is on the first state.
	if got := all(t, r, Filter{Where: map[string]string{"customerId": "123"}}); len(got) != 2 || got[0].ID != a.exec || got[1].ID != c.exec {
		t.Errorf("where customerId=123 = %+v, want the first states of two executions", got)
	}
	if got := all(t, r, Filter{Where: map[string]string{"status": "validated"}, Flow: "refunds"}); len(got) != 1 || got[0].Step != "validate" {
		t.Errorf("where status=validated = %+v, want the step that set it", got)
	}
	if got := all(t, r, Filter{Where: map[string]string{"charged": "true", "customerId": "123"}}); len(got) != 0 {
		t.Errorf("where two keys that no transition set together = %+v", got)
	}

	// Last.
	last, err := r.Last(ctx, Filter{Status: []string{StatusExchangeCompleted, StatusExchangeFailed}}, 2)
	if err != nil || len(last) != 2 || last[0].Status != StatusExchangeFailed || last[1].Exec != c.exec {
		t.Errorf("last two exchanges = %+v, %v", last, err)
	}
	if everything, _ := r.Last(ctx, Filter{}, 0); len(everything) != 12 {
		t.Errorf("Last without a limit = %d, want 12", len(everything))
	}

	// Timeline: the whole execution of a message.
	tl, err := r.Timeline(ctx, Filter{MessageID: text(b.msg, message.MessageID), Changes: true})
	if err != nil || len(tl) != 4 || tl[0].Status != StatusReceived || tl[3].Status != StatusExchangeFailed || len(tl[1].Changes) != 1 {
		t.Errorf("timeline = %+v, %v", tl, err)
	}
	if tl, _ := r.Timeline(ctx, Filter{MessageID: "nobody"}); len(tl) != 0 {
		t.Errorf("timeline of an unknown message = %+v", tl)
	}

	// Outputs: what left a step, with the message as it left.
	var outs []string
	pos, err := r.Outputs(ctx, "orders", "validate", Position{}, func(tr Transition, st State) bool {
		outs = append(outs, fmt.Sprint(st.Message["customerId"], st.Message["status"], st.Message[message.State] == tr.ID))
		return true
	})
	if err != nil || strings.Join(outs, " ") != "123validatedtrue 456validatedtrue" || pos != next {
		t.Errorf("outputs of validate = %v, %v, at %v", outs, err, pos)
	}
	outs = nil
	r.Outputs(ctx, "orders", "charge", Position{}, func(tr Transition, st State) bool { outs = append(outs, tr.Status); return true })
	if strings.Join(outs, " ") != StatusCompleted {
		t.Errorf("outputs of charge = %v, want only the one that completed: a failure leaves nothing", outs)
	}

	// Outcomes: the failures of a step, alone or in log order with its outputs.
	outs = nil
	pos, err = r.Outcomes(ctx, "orders", "charge", Select{Failures: true}, Position{}, func(tr Transition, st State, ok bool) bool {
		outs = append(outs, fmt.Sprintf("%s %v %v %s %v %v", tr.Status, st.Message["customerId"], st.Message["status"], tr.Error, ok, st.Message[message.State] == tr.ID))
		return true
	})
	if err != nil || strings.Join(outs, "|") != "failed 456 validated 502 Bad Gateway true true" || pos != next {
		t.Errorf("failures of charge = %v, %v, at %v", outs, err, pos)
	}
	outs = nil
	r.Outcomes(ctx, "orders", "charge", Select{Outputs: true, Failures: true}, Position{}, func(tr Transition, st State, ok bool) bool {
		outs = append(outs, tr.Status+fmt.Sprint(st.Message["customerId"]))
		return true
	})
	if strings.Join(outs, " ") != "completed123 failed456" {
		t.Errorf("outcomes of charge = %v, want the output and the failure in log order", outs)
	}
	if _, err := r.Outcomes(ctx, "orders", "charge", Select{}, Position{}, func(Transition, State, bool) bool { t.Error("nothing is selected"); return true }); err != nil {
		t.Error(err)
	}

	// End: the position after the last record; a scan from there sees only what follows.
	end, err := r.End()
	if err != nil || end != next {
		t.Errorf("End = %v, %v; want %v", end, err, next)
	}
	d := run("orders", "789", false)
	var later []string
	if _, err := r.Scan(ctx, end, Filter{}, func(tr Transition) bool { later = append(later, tr.ID); return true }); err != nil || len(later) != 4 || later[0] != d.exec {
		t.Errorf("scan from End = %v, %v; want the four transitions written after it", later, err)
	}
}

// TestOutcomesReportsWhatCannotBeRead: an output whose snapshot retention
// dropped is passed to Outcomes as not readable, and passed over by Outputs.
func TestOutcomesReportsWhatCannotBeRead(t *testing.T) {
	dir := t.TempDir()
	w := openWriter(t, dir, Options{SegmentBytes: 4 << 10, SnapshotEvery: 100000})
	r := w.Reader()
	ctx := context.Background()
	s := newSim(t, w, "long", message.New("x"))
	first := w.segment
	for i := 0; w.segment == first; i++ { // an execution that goes on into the next segment
		s.step("a", func(m message.Message) { m["n"] = i })
	}
	s.step("a", func(m message.Message) { m["tail"] = true })
	newSim(t, w, "long", message.New("y")).step("a", func(m message.Message) { m["n"] = -1 })
	w.Flush()
	if err := os.Remove(segmentPath(dir, first)); err != nil {
		t.Fatal(err)
	}
	read, lost := 0, 0
	if _, err := r.Outcomes(ctx, "long", "", Select{Outputs: true}, Position{}, func(tr Transition, st State, ok bool) bool {
		if ok {
			read++
		} else {
			lost++
			if st.Message != nil || st.Transition.ID != tr.ID {
				t.Errorf("a lost outcome carries %v", st)
			}
		}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	outputs := 0
	r.Outputs(ctx, "long", "", Position{}, func(Transition, State) bool { outputs++; return true })
	if lost == 0 || outputs != read {
		t.Errorf("%d read, %d lost, and Outputs gave %d: want some lost, and Outputs to pass over them", read, lost, outputs)
	}
}

func TestOutputStatuses(t *testing.T) {
	for _, tt := range []struct {
		status, kind string
		want         bool
	}{
		{StatusReceived, "source", true}, {StatusReleased, "router", true}, {StatusRouted, "router", true},
		{StatusCompleted, "action", true}, {StatusCompleted, "sink", true}, {StatusCompleted, "router", false},
		{StatusGathered, "router", false}, {StatusFailed, "action", false}, {StatusCaught, "error", false}, {StatusExchangeCompleted, "", false},
		{StatusReplayed, "action", false}, {StatusResumed, "action", false},
	} {
		if got := (Transition{Status: tt.status, Kind: tt.kind}).Output(); got != tt.want {
			t.Errorf("Output of %s at a %s = %v, want %v", tt.status, tt.kind, got, tt.want)
		}
	}
}

// TestReplayIsABranch: an execution that a replay starts has its own id, a
// first transition whose parent is a state of the execution it continues,
// and a note; the timeline of the message has both executions, and the
// message at the replayed state is what was recorded there.
func TestReplayIsABranch(t *testing.T) {
	w := openWriter(t, t.TempDir(), Options{})
	m := message.New("order")
	m["approved"] = "no"
	s := newSim(t, w, "orders", m)
	charged := s.step("charge", func(m message.Message) { m["charged"] = "yes" })
	before := s.msg.Copy()
	failed := w.Append(Entry{Exec: s.exec, Parent: charged, Flow: "orders", Step: "approve", Kind: "action", Link: -1, Status: StatusFailed,
		Time: time.Now(), Error: "not approved", Attempts: 1, Before: before, After: s.msg})
	s.stamp(failed)
	s.end(StatusExchangeFailed)

	// The replay: the message as it was after charge, with a header changed.
	r := w.Reader()
	st, err := r.Message(charged)
	if err != nil {
		t.Fatal(err)
	}
	replay := st.Message
	replay["approved"] = "yes"
	first := w.Append(Entry{Parent: charged, Flow: "orders", Step: "approve", Kind: "action", Link: -1, Status: StatusReplayed,
		Note: "replay of a failure at approve; set approved", Time: time.Now(), After: replay, Full: true})
	replay[message.State] = first
	done := replay.Copy()
	done["archived"] = "yes"
	last := w.Append(Entry{Exec: first, Parent: first, Flow: "orders", Step: "approve", Kind: "action", Link: -1, Status: StatusCompleted,
		Time: time.Now(), Attempts: 1, Before: replay, After: done})
	w.Append(Entry{Exec: first, Parent: last, Flow: "orders", Link: -1, Status: StatusExchangeCompleted, Time: time.Now(),
		MessageID: text(m, message.MessageID), Commit: true})

	timeline, err := r.Timeline(context.Background(), Filter{MessageID: text(m, message.MessageID)})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, tr := range timeline {
		got = append(got, tr.Status+"@"+tr.Exec)
	}
	want := []string{"received@" + s.exec, "completed@" + s.exec, "failed@" + s.exec, "exchange.failed@" + s.exec,
		"replayed@" + first, "completed@" + first, "exchange.completed@" + first}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("timeline = %v\nwant %v", got, want)
	}
	tr := timeline[4]
	if tr.ID != first || tr.Parent != charged || tr.Note != "replay of a failure at approve; set approved" || !tr.Snapshot || tr.Output() || tr.End() {
		t.Errorf("the replayed transition = %+v", tr)
	}
	if st, err := r.Message(last); err != nil || st.Message["approved"] != "yes" || st.Message["charged"] != "yes" || st.Message["archived"] != "yes" {
		t.Errorf("the message after the replay = %v, %v", st.Message, err)
	}
	// Nothing of the first execution changed.
	if st, err := r.Message(failed); err != nil || st.Message["approved"] != "no" {
		t.Errorf("the failed state = %v, %v", st.Message, err)
	}
	// The outputs of step approve: the replayed transition is not one of them.
	var outputs []string
	if _, err := r.Outputs(context.Background(), "orders", "approve", Position{}, func(tr Transition, _ State) bool {
		outputs = append(outputs, tr.Status)
		return true
	}); err != nil || !reflect.DeepEqual(outputs, []string{"completed"}) {
		t.Errorf("outputs of approve = %v, %v; want the one completed transition", outputs, err)
	}
}

// fill appends executions of three records until the writer has rotated n times.
func fill(t *testing.T, w *Writer, rotations int) []*sim {
	t.Helper()
	var sims []*sim
	start := w.Stats()
	first := w.segment
	for i := 0; w.segment < first+uint64(rotations); i++ {
		if i > 100000 {
			t.Fatalf("no rotation after %d executions: %+v (from %+v)", i, w.Stats(), start)
		}
		s := newSim(t, w, "f", message.New(strings.Repeat("p", 200)))
		s.step("a", func(m message.Message) { m["n"] = i })
		s.end(StatusExchangeCompleted)
		sims = append(sims, s)
	}
	return sims
}

func TestRotationAndSizeRetention(t *testing.T) {
	dir := t.TempDir()
	w := openWriter(t, dir, Options{SegmentBytes: 4 << 10, MaxBytes: 16 << 10})
	r := w.Reader()
	ctx := context.Background()
	start, err := r.Scan(ctx, Position{}, Filter{}, func(Transition) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	sims := fill(t, w, 8)
	st := w.Stats()
	if st.Segments > 4 || st.Bytes > 16<<10 || st.Failed || st.Dropped != 0 || st.Records != int64(3*len(sims)) || st.Oldest.IsZero() {
		t.Errorf("stats = %+v, want at most 4 segments and 16 KiB", st)
	}
	segs, _ := listSegments(dir)
	if len(segs) != st.Segments || segs[0] == 1 {
		t.Errorf("segments on disk = %v, stats say %d; the first should be gone", segs, st.Segments)
	}
	for _, n := range segs[:len(segs)-1] {
		if info, err := os.Stat(segmentPath(dir, n)); err != nil || info.Size() > 4<<10 {
			t.Errorf("sealed segment %d: %v, %v; want at most 4 KiB", n, info.Size(), err)
		}
	}
	// What was dropped is expired, for a state and for a cursor.
	if _, err := r.Get(sims[0].exec); !errors.Is(err, ErrExpired) {
		t.Errorf("Get of a dropped state = %v, want ErrExpired", err)
	}
	if _, err := r.Message(sims[0].ids[1]); !errors.Is(err, ErrExpired) {
		t.Errorf("Message of a dropped state = %v, want ErrExpired", err)
	}
	if _, err := r.Scan(ctx, start, Filter{}, func(Transition) bool { return true }); !errors.Is(err, ErrExpired) {
		t.Errorf("Scan from a dropped position = %v, want ErrExpired", err)
	}
	oldest, err := r.Oldest()
	if err != nil || oldest.Segment != segs[0] || oldest.Offset != 0 {
		t.Errorf("Oldest = %v, %v; want the start of segment %d", oldest, err, segs[0])
	}
	n := 0
	if _, err := r.Scan(ctx, oldest, Filter{}, func(Transition) bool { n++; return true }); err != nil || n == 0 {
		t.Errorf("Scan from Oldest: %d transitions, %v", n, err)
	}
	// The newest states are whole, across the segments they span.
	lastSim := sims[len(sims)-1]
	for _, id := range lastSim.ids {
		if st, err := r.Message(id); err != nil || !reflect.DeepEqual(st.Message, lastSim.want[id]) {
			t.Errorf("state %s after rotation: %v", id, err)
		}
	}
}

func TestAgeRetentionAndReopen(t *testing.T) {
	dir := t.TempDir()
	w, err := Open(dir, Options{SegmentBytes: 4 << 10})
	if err != nil {
		t.Fatal(err)
	}
	sims := fill(t, w, 2)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if id := w.Append(Entry{Status: StatusCompleted, After: message.New(nil), Full: true}); id != "" {
		t.Errorf("Append after Close recorded %s", id)
	}
	before, _ := listSegments(dir)
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(segmentPath(dir, before[0]), old, old); err != nil {
		t.Fatal(err)
	}

	// A new writer drops what is too old, and starts a new segment.
	w2 := openWriter(t, dir, Options{SegmentBytes: 4 << 10, Retention: time.Hour})
	after, _ := listSegments(dir)
	if len(after) != len(before) || after[0] != before[1] || after[len(after)-1] != before[len(before)-1]+1 {
		t.Errorf("segments %v after reopening %v: want the oldest dropped and a new one", after, before)
	}
	s := newSim(t, w2, "f", message.New("again"))
	if p, _, _ := parseState(s.exec); p.Segment != after[len(after)-1] {
		t.Errorf("first state after reopening is in segment %d, want the new segment %d", p.Segment, after[len(after)-1])
	}
	// The history of the first writer is still there, and continues.
	r := w2.Reader()
	lastSim := sims[len(sims)-1]
	if st, err := r.Message(lastSim.ids[1]); err != nil || !reflect.DeepEqual(st.Message, lastSim.want[lastSim.ids[1]]) {
		t.Errorf("state of the first writer: %v", err)
	}
	if got := all(t, r, Filter{}); len(got) == 0 || got[len(got)-1].ID != s.exec {
		t.Errorf("scan over both writers ends with %+v, want the new state", got[len(got)-1])
	}
	if st := w2.Stats(); st.Segments != len(after) || st.Records != 1 {
		t.Errorf("stats after reopening = %+v", st)
	}
}

func TestTornTail(t *testing.T) {
	dir := t.TempDir()
	w, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	s := newSim(t, w, "f", message.New("a"))
	s.step("one", func(m message.Message) { m["h"] = 1 })
	s.step("two", func(m message.Message) { m["h"] = 2 })
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	path := segmentPath(dir, 1)
	info, _ := os.Stat(path)
	if err := os.Truncate(path, info.Size()-7); err != nil { // a crash halfway the last record
		t.Fatal(err)
	}
	r, err := OpenReader(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var got []string
	next, err := r.Scan(ctx, Position{}, Filter{}, func(tr Transition) bool { got = append(got, tr.Step); return true })
	if err != nil || strings.Join(got, " ") != "in one" {
		t.Fatalf("scan of a torn segment = %v, %v; want the whole records", got, err)
	}
	if _, err := r.Message(s.ids[2]); !errors.Is(err, ErrNotFound) {
		t.Errorf("Message of the torn record = %v, want ErrNotFound", err)
	}
	// Nothing more yet: the cursor stays before the torn record.
	if again, _ := r.Scan(ctx, next, Filter{}, func(Transition) bool { t.Error("read past a torn record"); return true }); again != next {
		t.Errorf("cursor moved from %v to %v", next, again)
	}

	// The next writer leaves the torn segment as it is; readers go on in the new one.
	w2 := openWriter(t, dir, Options{})
	if now, _ := os.Stat(path); now.Size() != info.Size()-7 {
		t.Errorf("the torn segment was changed: %d bytes, was %d", now.Size(), info.Size()-7)
	}
	s2 := newSim(t, w2, "f", message.New("b"))
	w2.Flush()
	got = nil
	if _, err := r.Scan(ctx, next, Filter{}, func(tr Transition) bool { got = append(got, tr.ID); return true }); err != nil || len(got) != 1 || got[0] != s2.exec {
		t.Errorf("scan after the torn end = %v, %v; want the record of the new segment", got, err)
	}
}

func TestDamagedSealedSegment(t *testing.T) {
	dir := t.TempDir()
	w := openWriter(t, dir, Options{SegmentBytes: 4 << 10})
	sims := fill(t, w, 2)
	w.Flush()
	r, _ := OpenReader(dir)
	whole := len(all(t, r, Filter{}))
	if whole != 3*len(sims) {
		t.Fatalf("%d transitions, want %d", whole, 3*len(sims))
	}
	// Flip a byte in the middle of the first segment.
	path := segmentPath(dir, 1)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)/2] ^= 0xff
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	got := all(t, r, Filter{})
	if len(got) >= whole || len(got) == 0 {
		t.Fatalf("%d transitions of %d after the damage, want fewer", len(got), whole)
	}
	// The damage ends its segment; the segments after it are read.
	bySegment := map[uint64]int{}
	for _, tr := range got {
		bySegment[tr.Position.Segment]++
	}
	if bySegment[1] == 0 || bySegment[2] == 0 || bySegment[3] == 0 {
		t.Errorf("transitions per segment = %v, want some of each", bySegment)
	}
	lastSim := sims[len(sims)-1]
	if got[len(got)-1].Exec != lastSim.exec {
		t.Errorf("the scan did not reach the newest record")
	}
}

func TestWriteFailureStopsRecordingOnly(t *testing.T) {
	var reported []error
	var mu sync.Mutex
	w := openWriter(t, t.TempDir(), Options{OnError: func(err error) { mu.Lock(); reported = append(reported, err); mu.Unlock() }})
	s := newSim(t, w, "f", message.New("a"))
	w.Flush()
	w.file.Close() // the disk goes away

	if id := s.end(StatusExchangeCompleted); id == "" {
		// The record was accepted before the write failed, or refused: both are fine.
		t.Log("the failing record was refused")
	}
	for i := 0; i < 3; i++ {
		if id := w.Append(Entry{Status: StatusCompleted, Link: -1, After: message.New(i), Full: true}); id != "" {
			t.Errorf("Append after a write error recorded %s", id)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reported) != 1 || !strings.Contains(reported[0].Error(), "history:") {
		t.Errorf("OnError calls = %v, want one", reported)
	}
	if st := w.Stats(); !st.Failed || st.Dropped != 3 {
		t.Errorf("stats = %+v, want failed with 3 dropped", st)
	}
	if err := w.Flush(); err == nil {
		t.Error("Flush does not say that recording stopped")
	}
	// What was written before is still readable.
	if st, err := w.Reader().Message(s.exec); err != nil || st.Message[message.Body] != "a" {
		t.Errorf("state written before the failure: %v", err)
	}
}

func TestChangedAndConcurrentAppends(t *testing.T) {
	w := openWriter(t, t.TempDir(), Options{SyncEveryExchange: true})
	changed := w.Changed()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				m := message.New(i)
				exec := w.Append(Entry{Flow: "f" + strconv.Itoa(g), Status: StatusReceived, Link: -1, Time: time.Now(), After: m, Full: true})
				w.Append(Entry{Exec: exec, Parent: exec, Flow: "f" + strconv.Itoa(g), Status: StatusExchangeCompleted, Link: -1, Time: time.Now(), Commit: true})
			}
		}()
	}
	wg.Wait()
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("Changed was not closed by a flush")
	}
	got := all(t, w.Reader(), Filter{})
	if len(got) != 800 {
		t.Fatalf("%d transitions, want 800", len(got))
	}
	execs := map[string]bool{}
	for _, tr := range got {
		if tr.Status == StatusReceived {
			execs[tr.ID] = true
		} else if !execs[tr.Parent] {
			t.Fatalf("an end before its execution: %+v", tr)
		}
	}
}

func TestBackgroundFlush(t *testing.T) {
	dir := t.TempDir()
	w := openWriter(t, dir, Options{SyncInterval: 50 * time.Millisecond})
	s := newSim(t, w, "f", message.New("a")) // not committed: only the timer writes it
	r, _ := OpenReader(dir)                  // a reader that cannot make the writer flush
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := r.Get(s.exec); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the record was not written within 5s")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPositions(t *testing.T) {
	p := Position{Segment: 0x1a, Offset: 0x3f20}
	if p.String() != "1a.3f20" {
		t.Errorf("String = %s", p)
	}
	if q, err := ParsePosition(p.String()); err != nil || q != p {
		t.Errorf("ParsePosition = %v, %v", q, err)
	}
	if q, err := ParsePosition(""); err != nil || !q.IsZero() {
		t.Errorf("ParsePosition of nothing = %v, %v", q, err)
	}
	for _, s := range []string{"x", "1", "1.-2", "1.2.3"} {
		if _, err := ParsePosition(s); err == nil {
			t.Errorf("ParsePosition(%q) succeeded", s)
		}
	}
	data, _ := json.Marshal(struct{ P Position }{p})
	var back struct{ P Position }
	if err := json.Unmarshal(data, &back); err != nil || back.P != p || string(data) != `{"P":"1a.3f20"}` {
		t.Errorf("JSON = %s, %v, %v", data, back, err)
	}
	if id := stateID(0x1a, 0x3f20, 3); id != "1a.3f20.3" {
		t.Errorf("stateID = %s", id)
	}
	if pos, depth, ok := parseState("1a.3f20.3"); !ok || pos != p || depth != 3 {
		t.Errorf("parseState = %v, %d, %v", pos, depth, ok)
	}
	if _, err := OpenReader(filepath.Join(t.TempDir(), "none")); err == nil {
		t.Error("OpenReader of a missing directory succeeded")
	}
}

// TestWriterHelper is the other process of TestReadBesideAnotherProcess: it
// writes executions, rotating and dropping segments, and exits.
func TestWriterHelper(t *testing.T) {
	dir := os.Getenv("DIF_HISTORY_HELPER_DIR")
	if dir == "" {
		return
	}
	w, err := Open(dir, Options{SegmentBytes: 8 << 10, MaxBytes: 64 << 10})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1500; i++ {
		m := message.New(strings.Repeat("p", 100))
		m["seq"] = i
		exec := w.Append(Entry{Flow: "helper", Step: "in", Kind: "source", Status: StatusReceived, Link: -1, Time: time.Now(), After: m, Full: true})
		m[message.State] = exec
		before := m.Copy()
		m["done"] = true
		id := w.Append(Entry{Exec: exec, Parent: exec, Flow: "helper", Step: "a", Kind: "action", Status: StatusCompleted, Link: -1, Time: time.Now(), Before: before, After: m})
		w.Append(Entry{Exec: exec, Parent: id, Flow: "helper", Status: StatusExchangeCompleted, Link: -1, Time: time.Now(), MessageID: text(m, message.MessageID), Commit: true})
		if i%100 == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	os.Exit(23)
}

func TestReadBesideAnotherProcess(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "history")
	cmd := exec.Command(os.Args[0], "-test.run=^TestWriterHelper$")
	cmd.Env = append(os.Environ(), "DIF_HISTORY_HELPER_DIR="+dir)
	done := make(chan error, 1)
	var out []byte
	go func() {
		var err error
		out, err = cmd.CombinedOutput()
		done <- err
	}()

	ctx := context.Background()
	var r *Reader
	var cursor Position
	lastSeq, seen, gaps, states := -1, 0, 0, 0
	read := func() {
		if r == nil {
			var err error
			if r, err = OpenReader(dir); err != nil {
				r = nil
				return // the writer has not made the directory yet
			}
		}
		next, err := r.Outputs(ctx, "helper", "a", cursor, func(tr Transition, st State) bool {
			seq, _ := st.Message["seq"].(int)
			if seq <= lastSeq {
				t.Errorf("sequence %d after %d: not in log order", seq, lastSeq)
			}
			if st.Message["done"] != true || len(st.Incomplete) != 0 {
				t.Errorf("message %d was not put together: %v", seq, st.Message)
			}
			lastSeq = seq
			seen++
			return true
		})
		switch {
		case errors.Is(err, ErrExpired): // retention overtook the cursor
			gaps++
			if cursor, err = r.Oldest(); err != nil {
				t.Errorf("Oldest: %v", err)
			}
		case err != nil:
			t.Errorf("Outputs: %v", err)
		default:
			cursor = next
		}
		// A positioned read while segments are sealed and dropped.
		if last, err := r.Last(ctx, Filter{Status: []string{StatusExchangeCompleted}}, 1); err == nil && len(last) == 1 {
			if _, err := r.Message(last[0].Parent); err == nil {
				states++
			} else if !errors.Is(err, ErrExpired) && !errors.Is(err, ErrNotFound) {
				t.Errorf("Message beside a writer: %v", err)
			}
		}
	}
	var runErr error
	for running := true; running; {
		select {
		case runErr = <-done:
			running = false
		default:
			read()
		}
	}
	var exit *exec.ExitError
	if !errors.As(runErr, &exit) || exit.ExitCode() != 23 {
		t.Fatalf("helper: %v\n%s", runErr, out)
	}
	read()
	read() // a second time: the first may have ended at ErrExpired
	if lastSeq != 1499 || seen == 0 || states == 0 {
		t.Errorf("read up to sequence %d (%d outputs, %d states, %d gaps), want 1499", lastSeq, seen, states, gaps)
	}
	segs, _ := listSegments(dir)
	if len(segs) < 2 || segs[0] == 1 {
		t.Errorf("segments left = %v, want the first ones dropped", segs)
	}
	t.Logf("%d outputs read beside the writer, %d gaps, %d segments left", seen, gaps, len(segs))
}

func BenchmarkAppendDelta(b *testing.B) {
	w, err := Open(b.TempDir(), Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()
	m := message.New(strings.Repeat("p", 512))
	for i := 0; i < 6; i++ {
		m["header"+strconv.Itoa(i)] = "value"
	}
	m[message.Trail] = "flow:orders source:in"
	exec := w.Append(Entry{Flow: "orders", Status: StatusReceived, Link: -1, Time: time.Now(), After: m, Full: true})
	m[message.State] = exec
	now := time.Now()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		before := m.Copy()
		m[message.Trail] = m[message.Trail].(string)[:21] + " action:validate"
		m["status"] = i
		m[message.State] = w.Append(Entry{Exec: exec, Parent: text(before, message.State), Flow: "orders", Step: "validate", Kind: "action",
			Link: -1, Status: StatusCompleted, Time: now, Attempts: 1, Before: before, After: m})
	}
}

// TestRecordLargerThanASegment: such a record gets a segment of its own, and
// no segment is left empty for it.
func TestRecordLargerThanASegment(t *testing.T) {
	dir := t.TempDir()
	w := openWriter(t, dir, Options{SegmentBytes: 1 << 10, MaxBytes: 1 << 20})
	var ids []string
	for i := 0; i < 4; i++ {
		m := message.New(strings.Repeat("x", 3<<10))
		ids = append(ids, w.Append(Entry{Flow: "f", Status: StatusReceived, Link: -1, Time: time.Now(), After: m, Full: true}))
	}
	segs, _ := listSegments(dir)
	if len(segs) != 4 {
		t.Fatalf("segments = %v, want one per record", segs)
	}
	r := w.Reader()
	for i, id := range ids {
		pos, _, _ := parseState(id)
		if st, err := r.Message(id); err != nil || pos.Segment != uint64(i+1) || len(st.Message[message.Body].(string)) != 3<<10 {
			t.Errorf("record %d: state %s, %v", i, id, err)
		}
	}
	if got := all(t, r, Filter{}); len(got) != 4 {
		t.Errorf("scan = %d transitions, want 4", len(got))
	}
}
