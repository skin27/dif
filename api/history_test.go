package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dif/internal/history"
	"dif/message"
)

// historyProgram writes DIL text to a file, loads it in r and starts its
// flows; the results of all flows arrive on the returned channel.
func historyProgram(t *testing.T, r *Runtime, src string) (map[string]*Flow, chan outcome) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "flows.dil")
	if err := os.WriteFile(path, []byte(src), 0600); err != nil {
		t.Fatal(err)
	}
	results := make(chan outcome, 30)
	p, err := r.LoadProgram(path, func(_ string, res *Result, err error) { results <- outcome{res, err} })
	if err != nil {
		t.Fatal(err)
	}
	flows := map[string]*Flow{}
	for _, f := range p.Flows {
		if err := f.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Stop() })
		flows[f.ID()] = f
	}
	return flows, results
}

func historyConfig(dir string) ChannelConfig {
	return ChannelConfig{Directory: dir, History: &HistoryConfig{},
		Queues: map[string]QueueConfig{"jobs": {Durable: true, MaxDeliveries: 3, RetryDelayMS: 1}}}
}

// timeline returns the transitions of the executions of a message, as
// "flow status step" lines, and the transitions by that line.
func timeline(t *testing.T, r *HistoryReader, messageID string) ([]string, map[string]HistoryTransition) {
	t.Helper()
	list, err := r.Timeline(context.Background(), HistoryFilter{MessageID: messageID})
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	by := map[string]HistoryTransition{}
	for _, tr := range list {
		line := strings.TrimSpace(tr.Flow + " " + tr.Status + " " + tr.Step)
		lines = append(lines, line)
		by[line] = tr
	}
	return lines, by
}

const historyHop = `
message order { body: "o-1" }

flow producer(version: 7) {
  message:order as in
    -> setheader(name: "status", value: "new") as mark
    -> queue:jobs(delivery: "enqueue") as send
}

flow consumer {
  queue:jobs as take
    -> setheader(name: "status", value: "done") as finish
    -> %s as work
}
`

// TestHistoryFollowsAMessageThroughADurableQueue: the flow that takes a
// message from a queue continues from the state in which the message entered
// the step that put it there, and a redelivery is a second execution from
// that same state.
func TestHistoryFollowsAMessageThroughADurableQueue(t *testing.T) {
	r := runtimeNew(t, historyConfig(t.TempDir()))
	var calls atomic.Int64
	work := runtimeStep(t, func(_ context.Context, m Message) (Message, error) {
		if calls.Add(1) == 1 {
			return nil, errors.New("not yet")
		}
		return m, nil
	})
	flows, results := historyProgram(t, r, strings.Replace(historyHop, "%s", work, 1))
	m := flows["producer"].NewMessage()
	runtimeRequest(t, flows["producer"], m)
	id := m[message.MessageID].(string)
	sawFailure := false
	for done := 0; done < 3; { // the producer, the consumer's failure, its redelivery
		select {
		case o := <-results:
			done++
			sawFailure = sawFailure || o.err != nil
		case <-time.After(5 * time.Second):
			t.Fatalf("%d of 3 results within 5s", done)
		}
	}
	if !sawFailure {
		t.Fatal("the first delivery did not fail")
	}

	h := r.History()
	lines, by := timeline(t, h, id)
	want := []string{
		"producer received in", "producer completed mark", "producer completed send", "producer exchange.completed",
		"consumer received take", "consumer completed finish", "consumer failed work", "consumer exchange.failed work",
		"consumer received take", "consumer completed finish", "consumer completed work", "consumer exchange.completed",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("timeline:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	mark, send := by["producer completed mark"], by["producer completed send"]
	if send.Parent != mark.ID || mark.Version != "7" || send.Scheme != "queue" || mark.Scheme != "setheader" || !by["producer received in"].Snapshot {
		t.Errorf("producer: mark %+v, send %+v", mark, send)
	}
	list, _ := h.Timeline(context.Background(), HistoryFilter{MessageID: id})
	var received []HistoryTransition
	for _, tr := range list {
		if tr.Flow == "consumer" && tr.Status == history.StatusReceived {
			received = append(received, tr)
		}
	}
	if len(received) != 2 || received[0].Parent != mark.ID || received[1].Parent != mark.ID || received[0].Exec == received[1].Exec {
		t.Errorf("consumer received = %+v; want two executions from state %s, in which the message entered the queue step", received, mark.ID)
	}
	if failed := by["consumer failed work"]; failed.Error != "not yet" || failed.Attempts != 1 {
		t.Errorf("failed = %+v", failed)
	}

	// The message at any state, on either side of the queue.
	for line, status := range map[string]any{"producer received in": nil, "producer completed mark": "new", "consumer completed finish": "done", "consumer exchange.completed": "done"} {
		st, err := h.Message(by[line].ID)
		if err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		if st.Message["status"] != status || st.Message[Body] != "o-1" || st.Message[message.MessageID] != id || len(st.Incomplete) != 0 {
			t.Errorf("%s: message = %v", line, st.Message)
		}
	}
	// The message as it left a step.
	var left []any
	if _, err := h.Outputs(context.Background(), "consumer", "finish", HistoryPosition{}, func(tr HistoryTransition, st HistoryState) bool {
		left = append(left, st.Message["status"])
		return true
	}); err != nil || len(left) != 2 || left[0] != "done" {
		t.Errorf("outputs of finish = %v, %v", left, err)
	}
	status, ok := r.HistoryStatus()
	if !ok || status.Records != int64(len(want)) || status.Segments != 1 || status.Failed || status.Bytes == 0 {
		t.Errorf("status = %+v, %v", status, ok)
	}
}

func TestHistorySurvivesARestartAndIsReadBesideTheRuntime(t *testing.T) {
	dir := t.TempDir()
	src := strings.Replace(historyHop, "%s", "passthrough", 1)
	send := func(r *Runtime) string {
		flows, results := historyProgram(t, r, src)
		changed := r.HistoryChanged()
		m := flows["producer"].NewMessage()
		runtimeRequest(t, flows["producer"], m)
		await(t, results)
		await(t, results)
		select {
		case <-changed:
		case <-time.After(5 * time.Second):
			t.Fatal("HistoryChanged did not fire")
		}
		for _, f := range flows {
			f.Stop()
		}
		return m[message.MessageID].(string)
	}
	r := runtimeNew(t, historyConfig(dir))
	first := send(r)

	// Another reader, as dif history is, while the runtime has the directory.
	beside, err := OpenHistory(dir)
	if err != nil {
		t.Fatal(err)
	}
	if lines, _ := timeline(t, beside, first); len(lines) != 8 {
		t.Errorf("read beside the runtime: %v", lines)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if lines, _ := timeline(t, beside, first); len(lines) != 8 {
		t.Errorf("read after the runtime closed: %v", lines)
	}

	r = runtimeNew(t, historyConfig(dir))
	second := send(r)
	h := r.History()
	for _, id := range []string{first, second} {
		if lines, _ := timeline(t, h, id); len(lines) != 8 {
			t.Errorf("after the restart, message %s: %v", id, lines)
		}
	}
	if status, _ := r.HistoryStatus(); status.Segments != 2 || status.Records != 8 {
		t.Errorf("status after the restart = %+v, want a second segment with the 8 new records", status)
	}
	last, err := h.Last(context.Background(), HistoryFilter{Status: []string{history.StatusExchangeCompleted}}, 0)
	if err != nil || len(last) != 4 {
		t.Errorf("exchanges over both runs = %d, %v", len(last), err)
	}
}

const historyMarks = `
message order { body: "o-1" }
flow plain { message:order as in -> passthrough as out }
flow marked(history: true) { message:order as in -> passthrough as out }
flow private(history: false) { message:order as in -> passthrough as out }
`

func TestHistoryRecordsTheFlowsThatAskForIt(t *testing.T) {
	for mode, want := range map[string]string{"all": "marked plain", "marked": "marked"} {
		t.Run(mode, func(t *testing.T) {
			c := historyConfig(t.TempDir())
			c.History.Record = mode
			r := runtimeNew(t, c)
			flows, results := historyProgram(t, r, historyMarks)
			for _, id := range []string{"plain", "marked", "private"} {
				runtimeRequest(t, flows[id], flows[id].NewMessage())
				res := await(t, results)
				_, stated := res.Message[message.State]
				if recorded := strings.Contains(want, id); stated != recorded {
					t.Errorf("flow %s: the message has a state: %v, want %v", id, stated, recorded)
				}
			}
			seen := map[string]bool{}
			if _, err := r.History().Scan(context.Background(), HistoryPosition{}, HistoryFilter{}, func(tr HistoryTransition) bool {
				seen[tr.Flow] = true
				return true
			}); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, id := range []string{"marked", "plain", "private"} {
				if seen[id] {
					got = append(got, id)
				}
			}
			if strings.Join(got, " ") != want {
				t.Errorf("recorded flows = %v, want %s", got, want)
			}
		})
	}
}

func TestRuntimeWithoutHistory(t *testing.T) {
	dir := t.TempDir()
	c := historyConfig(dir)
	c.History = nil
	r := runtimeNew(t, c)
	if r.History() != nil || r.HistoryChanged() != nil {
		t.Error("a history without a history block")
	}
	if _, ok := r.HistoryStatus(); ok {
		t.Error("a history status without a history block")
	}
	flows, results := historyProgram(t, r, historyMarks)
	runtimeRequest(t, flows["marked"], flows["marked"].NewMessage())
	if res := await(t, results); res.Message[message.State] != nil {
		t.Errorf("a state without a history: %v", res.Message[message.State])
	}
	if _, err := OpenHistory(dir); err == nil {
		t.Error("OpenHistory of a directory without a history succeeded")
	}
	if _, err := os.Stat(filepath.Join(dir, "history")); !os.IsNotExist(err) {
		t.Errorf("a history directory was made: %v", err)
	}

	// History needs the directory of the channels.
	if _, err := NewRuntime(ChannelConfig{History: &HistoryConfig{}}); err == nil || !strings.Contains(err.Error(), "history") {
		t.Errorf("history without a directory: %v", err)
	}
}

// TestHistoryJoinsTheReplyOfAnotherFlow: a flowlink call continues its own
// message, and names the state the called flow ended in.
func TestHistoryJoinsTheReplyOfAnotherFlow(t *testing.T) {
	r := runtimeNew(t, historyConfig(t.TempDir()))
	flows, results := historyProgram(t, r, `
message order { body: "o-1" }
flow caller {
  message:order as in
    -> flowlink(targetFlowId: "callee") as call
    -> passthrough as out
}
flow callee {
  flowlink as entry
    -> setbody(language: "constant", expression: "priced") as price
}
`)
	m := flows["caller"].NewMessage()
	runtimeRequest(t, flows["caller"], m)
	await(t, results)
	await(t, results)
	list, err := r.History().Timeline(context.Background(), HistoryFilter{CorrelationID: m[message.CorrelationID].(string)})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]HistoryTransition{}
	for _, tr := range list {
		by[tr.Flow+" "+tr.Status+" "+tr.Step] = tr
	}
	in, call, entry, price := by["caller received in"], by["caller completed call"], by["callee received entry"], by["callee completed price"]
	if entry.Parent != in.ID {
		t.Errorf("callee received <%s, want the state %s in which the message entered the call", entry.Parent, in.ID)
	}
	if call.Parent != in.ID || len(call.Joins) != 1 || call.Joins[0] != price.ID {
		t.Errorf("call = <%s joins %v, want <%s joined with the callee's last state %s", call.Parent, call.Joins, in.ID, price.ID)
	}
	st, err := r.History().Message(call.ID)
	if err != nil || st.Message[Body] != "priced" {
		t.Errorf("the message after the call = %v, %v", st.Message, err)
	}
}
