package history

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"dif/message"
)

// timelineOf is what a timeline of f is, by its definition: every transition
// of the executions in which a transition matches f, in log order.
func timelineOf(t *testing.T, r *Reader, f Filter) []Transition {
	t.Helper()
	execs := map[string]bool{}
	for _, tr := range all(t, r, f) {
		execs[tr.Exec] = true
	}
	var out []Transition
	for _, tr := range all(t, r, Filter{}) {
		if execs[tr.Exec] {
			out = append(out, tr)
		}
	}
	return out
}

// TestTimelineLimit: with and without .dhi indexes, and while the writer
// still writes, TimelineLimit without a limit is the timeline, and with one
// it is the first limit transitions in log order, truncated when there are
// more; also when there are more executions than the limit.
func TestTimelineLimit(t *testing.T) {
	dir := t.TempDir()
	w := openWriter(t, dir, Options{SegmentBytes: 2048, SnapshotEvery: 4, IndexKeys: []string{"orderId"}})

	// Six orders whose executions interleave; order 1 goes on in billing
	// while its execution in orders is still open, and is run again in
	// orders after it ended.
	var sims []*sim
	for i := range 6 {
		m := message.New(strings.Repeat("p", 100))
		m["orderId"] = fmt.Sprintf("order-%d", i)
		sims = append(sims, newSim(t, w, "orders", m))
	}
	for round := range 3 {
		for i, s := range sims {
			s.step(fmt.Sprintf("s%d", round), func(m message.Message) { m["n"] = round*10 + i })
		}
	}
	billing := newSim(t, w, "billing", sims[1].msg.Copy())
	billing.step("b0", func(m message.Message) { m["billed"] = true })
	for _, s := range sims {
		s.end(StatusExchangeCompleted)
	}
	billing.end(StatusExchangeCompleted)
	again := newSim(t, w, "orders", sims[1].msg.Copy())
	again.step("s0", func(m message.Message) { m["n"] = 99 })
	again.end(StatusExchangeCompleted)

	order1 := text(sims[1].msg, message.MessageID)
	filters := []struct {
		name string
		f    Filter
	}{
		{"a message in three executions", Filter{MessageID: order1}},
		{"a message in one flow", Filter{MessageID: order1, Flow: "billing"}},
		{"a message in one execution", Filter{MessageID: text(sims[3].msg, message.MessageID)}},
		{"an execution", Filter{Exec: sims[2].exec}},
		{"the last execution", Filter{Exec: again.exec}},
		{"more executions than transitions asked for", Filter{Flow: "orders"}},
		{"nothing", Filter{MessageID: "nobody"}},
	}

	check := func(t *testing.T, r *Reader) {
		ctx := context.Background()
		for _, c := range filters {
			want := timelineOf(t, r, c.f)
			if c.f.MessageID != "nobody" && len(want) < 3 {
				t.Fatalf("%s: the timeline has %d transitions", c.name, len(want))
			}
			old, err := r.Timeline(ctx, c.f)
			if err != nil || !reflect.DeepEqual(old, want) {
				t.Errorf("%s: Timeline = %d transitions, %v; want %d", c.name, len(old), err, len(want))
			}
			for limit := -1; limit <= len(want)+1; limit++ {
				got, truncated, err := r.TimelineLimit(ctx, c.f, limit)
				wantList, wantCut := want, false
				if limit > 0 && limit < len(want) {
					wantList, wantCut = want[:limit], true
				}
				if err != nil || truncated != wantCut || !reflect.DeepEqual(got, wantList) {
					t.Errorf("%s, limit %d: %d transitions, truncated %v, %v; want %d, %v", c.name, limit, len(got), truncated, err, len(wantList), wantCut)
				}
			}
		}
		// A state that is not the first of an execution, one that is not in
		// the history and an id that is none: no execution.
		for _, exec := range []string{sims[2].ids[1], "99.0.0", "nonsense"} {
			if got, truncated, err := r.TimelineLimit(ctx, Filter{Exec: exec}, 10); len(got) != 0 || truncated || err != nil {
				t.Errorf("exec %s = %d transitions, %v, %v; want none", exec, len(got), truncated, err)
			}
		}
	}

	t.Run("live", func(t *testing.T) { check(t, w.Reader()) })
	segs, err := listSegments(dir)
	if err != nil || len(segs) < 3 {
		t.Fatalf("segments = %v, %v; want at least three", segs, err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	indexed, err := OpenReader(dir)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := OpenReader(dir)
	if err != nil {
		t.Fatal(err)
	}
	plain.disableIdx = true
	t.Run("indexed", func(t *testing.T) { check(t, indexed) })
	t.Run("plain", func(t *testing.T) { check(t, plain) })
}

// TestTimelineLimitOfAnExecutionWhoseStartWasDropped: an execution whose
// first segment was dropped starts at the oldest retained record, by its exec
// (without a search) and by its message id.
func TestTimelineLimitOfAnExecutionWhoseStartWasDropped(t *testing.T) {
	dir := t.TempDir()
	w, err := Open(dir, Options{SegmentBytes: 1}) // a segment per record
	if err != nil {
		t.Fatal(err)
	}
	a := newSim(t, w, "f", message.New("a"))
	b := newSim(t, w, "f", message.New("b"))
	a.step("one", func(m message.Message) { m["n"] = 1 })
	a.step("two", func(m message.Message) { m["n"] = 2 })
	a.end(StatusExchangeCompleted)
	b.end(StatusExchangeCompleted)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	first, _, ok := parseState(a.exec)
	if !ok || first.Segment != 1 {
		t.Fatalf("a starts at %s", a.exec)
	}
	for _, path := range []string{segmentPath(dir, 1), indexPath(dir, 1)} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	r, err := OpenReader(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, f := range []Filter{{Exec: a.exec}, {MessageID: text(a.msg, message.MessageID)}} {
		got, truncated, err := r.TimelineLimit(ctx, f, 0)
		var steps []string
		for _, tr := range got {
			if tr.Exec != a.exec {
				t.Errorf("%+v: a transition of %s", f, tr.Exec)
			}
			steps = append(steps, tr.Step+" "+tr.Status)
		}
		if err != nil || truncated || strings.Join(steps, ", ") != "one completed, two completed,  exchange.completed" {
			t.Errorf("%+v = %q, %v, %v", f, steps, truncated, err)
		}
		if got, truncated, err := r.TimelineLimit(ctx, f, 2); err != nil || !truncated || len(got) != 2 || got[1].Step != "two" {
			t.Errorf("%+v, limit 2 = %d transitions, %v, %v", f, len(got), truncated, err)
		}
	}
	if got, _, err := r.TimelineLimit(ctx, Filter{Exec: b.exec}, 0); err != nil || len(got) != 2 || got[0].ID != b.exec {
		t.Errorf("b = %d transitions, %v", len(got), err)
	}
}
