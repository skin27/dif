package api

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dif/engine"
	flowdef "dif/flows/definition"
	"dif/internal/history"
	"dif/message"
	stepdef "dif/steps/definition"
)

// fakeHistory is a history in memory for the planner: the transitions of
// executions as a test writes them, and the message at a state made up from
// its id unless the test says otherwise.
type fakeHistory struct {
	list  []HistoryTransition
	clock time.Time
	msgs  map[string]HistoryState
	errs  map[string]error
}

func newFakeHistory() *fakeHistory {
	return &fakeHistory{clock: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC), msgs: map[string]HistoryState{}, errs: map[string]error{}}
}

// exec adds an execution of message msg in flow: its transitions as "status
// step" (a step may be empty), each the child of the one before it and a
// second apart. A status with "!" is detached, "routed step 1" has a link.
// It returns the ids of the states by those texts.
func (h *fakeHistory) exec(flow, version, msg string, transitions ...string) map[string]string {
	ids := map[string]string{}
	exec, parent := "", ""
	for _, text := range transitions {
		fields := strings.Fields(text)
		t := HistoryTransition{ID: fmt.Sprintf("s%d", len(h.list)+1), Parent: parent, Exec: exec, MessageID: msg, Flow: flow, Version: version,
			Status: strings.TrimSuffix(fields[0], "!"), Detached: strings.HasSuffix(fields[0], "!"), Link: -1, Time: h.clock, Kind: flowdef.Action}
		h.clock = h.clock.Add(time.Second)
		if len(fields) > 1 {
			t.Step = fields[1]
		}
		if len(fields) > 2 {
			fmt.Sscan(fields[2], &t.Link)
		}
		if strings.HasPrefix(t.Step, "route") {
			t.Kind = flowdef.Router
		}
		if exec == "" {
			exec, t.Exec = t.ID, t.ID
		}
		if !t.Detached && !t.End() {
			parent = t.ID
		}
		h.list = append(h.list, t)
		ids[text] = t.ID
	}
	return ids
}

func (h *fakeHistory) Scan(_ context.Context, _ HistoryPosition, f HistoryFilter, fn func(HistoryTransition) bool) (HistoryPosition, error) {
	for _, t := range h.list {
		if f.Flow != "" && t.Flow != f.Flow {
			continue
		}
		if !fn(t) {
			break
		}
	}
	return HistoryPosition{}, nil
}

func (h *fakeHistory) Get(id string) (HistoryTransition, error) {
	for _, t := range h.list {
		if t.ID == id {
			return t, nil
		}
	}
	return HistoryTransition{}, ErrHistoryNotFound
}

func (h *fakeHistory) Message(id string) (HistoryState, error) {
	if err := h.errs[id]; err != nil {
		return HistoryState{}, err
	}
	if st, ok := h.msgs[id]; ok {
		return st, nil
	}
	t, err := h.Get(id)
	if err != nil {
		return HistoryState{}, err
	}
	return HistoryState{Transition: t, Message: Message{Body: "as in " + id, message.MessageID: t.MessageID, message.State: id, "draft": "yes"}}, nil
}

// planFlow is the flow the fake history is about:
//
//	in -> charge -> approve -> route --0--> left
//	                                 \-1--> right
//
// charge has an after chain (audit), and error handler err routes to park.
func planFlow() *flowdef.Flow {
	left := &flowdef.Node{ID: "left", Kind: flowdef.Action}
	right := &flowdef.Node{ID: "right", Kind: flowdef.Action}
	route := &flowdef.Node{ID: "route", Kind: flowdef.Router, Next: []*flowdef.Node{left, right}}
	approve := &flowdef.Node{ID: "approve", Kind: flowdef.Action, Next: []*flowdef.Node{route}}
	audit := &flowdef.Node{ID: "audit", Kind: flowdef.Sink}
	charge := &flowdef.Node{ID: "charge", Kind: flowdef.Action, Next: []*flowdef.Node{approve}, After: []*flowdef.Node{audit}}
	return &flowdef.Flow{ID: "orders", Version: "7", Source: &flowdef.Node{ID: "in", Kind: flowdef.Source, Next: []*flowdef.Node{charge}},
		Error: &flowdef.ErrorHandler{ID: "err", Route: &flowdef.Node{ID: "park", Kind: flowdef.Action}}}
}

// planEnv is a runtime that started at noon (after everything a fake history
// holds by default) with flow orders loaded and started.
func planEnv(change func(*replayFlow)) replayEnv {
	f := planFlow()
	return replayEnv{started: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC), flow: func(id string) (*replayFlow, error) {
		if id != "orders" {
			return nil, &engine.NotFoundError{ID: id}
		}
		fl := &replayFlow{Version: "7", State: Started, Locate: func(step string) (engine.Position, error) { return engine.Locate(f, step) }}
		if change != nil {
			change(fl)
		}
		return fl, nil
	}}
}

// planText renders a plan, one line per message.
func planText(plans []plannedReplay) string {
	var lines []string
	for _, p := range plans {
		it := p.item
		line := it.MessageID
		switch {
		case it.Skipped != "":
			line += " skipped: " + it.Skipped
		case it.Error != "":
			line += " error: " + it.Error
		default:
			line += fmt.Sprintf(" %s from %s", engine.EntryPoint{Step: it.Step, After: it.After}, it.State)
		}
		if it.FailedAt != "" {
			line += " (failed at " + it.FailedAt + ")"
		}
		for _, w := range it.Warnings {
			line += " [" + w + "]"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

var failedOrder = []string{"received in", "completed charge", "completed! audit", "failed approve", "exchange.failed approve"}

func TestPlanReplayOfOneMessage(t *testing.T) {
	tests := []struct {
		name    string
		history func(h *fakeHistory) map[string]string
		req     func(ids map[string]string) ReplayRequest
		env     func(*replayFlow)
		want    string // the plan as text, with the ids of states in {braces}
		wantErr string // part of the error of the request
	}{
		{name: "at the step that failed, with the message as it was before it",
			want: "m1 at approve from {completed charge} (failed at approve)"},
		{name: "from a step: with the message as it was before that step",
			req:  func(map[string]string) ReplayRequest { return ReplayRequest{MessageID: "m1", From: "charge"} },
			want: "m1 at charge from {received in} (failed at approve)"},
		{name: "after a step: with the message as that step left it",
			req: func(map[string]string) ReplayRequest {
				return ReplayRequest{MessageID: "m1", From: "charge", After: true}
			},
			want: "m1 after charge from {completed charge} (failed at approve)"},
		{name: "after the step that failed: it is passed over",
			req: func(map[string]string) ReplayRequest {
				return ReplayRequest{MessageID: "m1", From: "approve", After: true}
			},
			want: "m1 after approve from {failed approve} (failed at approve)"},
		{name: "from a step the execution did not get to",
			req:  func(map[string]string) ReplayRequest { return ReplayRequest{MessageID: "m1", From: "left"} },
			want: "m1 error: the message did not get to step left on its way to where it is now (failed at approve)"},
		{name: "from a step in an observer chain is not a step of the message",
			req:  func(map[string]string) ReplayRequest { return ReplayRequest{MessageID: "m1", From: "audit"} },
			want: "m1 error: the message did not get to step audit on its way to where it is now (failed at approve)"},
		{name: "a state: after the step that made it",
			req:  func(ids map[string]string) ReplayRequest { return ReplayRequest{State: ids["completed charge"]} },
			want: "m1 after charge from {completed charge} (failed at approve)"},
		{name: "a state and a step: at that step with that state",
			req: func(ids map[string]string) ReplayRequest {
				return ReplayRequest{State: ids["received in"], From: "approve", MessageID: "m1", Flow: "orders"}
			},
			want: "m1 at approve from {received in} (failed at approve)"},
		{name: "a state in which a step failed: at that step, as it is in that state",
			req:  func(ids map[string]string) ReplayRequest { return ReplayRequest{State: ids["failed approve"]} },
			want: "m1 at approve from {failed approve} (failed at approve)"},
		{name: "a state in which a step failed, after: past that step",
			req: func(ids map[string]string) ReplayRequest {
				return ReplayRequest{State: ids["failed approve"], After: true}
			},
			want: "m1 after approve from {failed approve} (failed at approve)"},
		{name: "the state of an end is that of its parent",
			req:  func(ids map[string]string) ReplayRequest { return ReplayRequest{State: ids["exchange.failed approve"]} },
			want: "m1 at approve from {failed approve} (failed at approve)"},
		{name: "a state and a step in an observer chain",
			req: func(ids map[string]string) ReplayRequest {
				return ReplayRequest{State: ids["completed charge"], From: "audit"}
			},
			want: "m1 at audit from {completed charge} (failed at approve) [step audit is in an observer chain: only that chain runs]"},
		{name: "a state that is not in the history",
			req:     func(map[string]string) ReplayRequest { return ReplayRequest{State: "s99"} },
			wantErr: "state s99: it is not in the history"},
		{name: "a state of another message",
			req: func(ids map[string]string) ReplayRequest {
				return ReplayRequest{State: ids["received in"], MessageID: "m2"}
			},
			wantErr: "is a state of message m1, not of m2"},
		{name: "a state in another flow",
			req: func(ids map[string]string) ReplayRequest {
				return ReplayRequest{State: ids["received in"], Flow: "billing"}
			},
			wantErr: "is a state in flow orders, not in billing"},
		{name: "a message the history does not have",
			req:     func(map[string]string) ReplayRequest { return ReplayRequest{MessageID: "m9"} },
			wantErr: "the history has no execution of message m9"},
		{name: "the flow changed since: a warning",
			history: func(h *fakeHistory) map[string]string { return h.exec("orders", "6", "m1", failedOrder...) },
			want:    "m1 at approve from {completed charge} (failed at approve) [flow version 6 -> 7]"},
		{name: "a step the flow no longer has",
			history: func(h *fakeHistory) map[string]string {
				return h.exec("orders", "7", "m1", "received in", "completed charge", "failed aprove", "exchange.failed aprove")
			},
			want: "m1 error: step aprove not found in flow orders. Do you mean: approve? (failed at aprove)"},
		{name: "a failure in a branch of a router: a warning",
			history: func(h *fakeHistory) map[string]string {
				return h.exec("orders", "7", "m1", "received in", "completed charge", "completed approve", "completed route", "routed route 0", "failed left", "exchange.failed left")
			},
			want: "m1 at left from {routed route 0} (failed at left) [step left is in a branch of router route: it continues to the end of that branch only]"},
		{name: "a step in an error route: a warning",
			history: func(h *fakeHistory) map[string]string {
				return h.exec("orders", "7", "m1", "received in", "failed charge", "caught err", "completed park", "exchange.handled charge")
			},
			req: func(map[string]string) ReplayRequest {
				return ReplayRequest{MessageID: "m1", Status: "handled", From: "park"}
			},
			want: "m1 at park from {caught err} (failed at charge) [step park is in the error route of err: a failure there is not handled]"},
		{name: "of several failures, the one the end names",
			history: func(h *fakeHistory) map[string]string {
				return h.exec("orders", "7", "m1", "received in", "failed charge", "caught err", "failed park", "exchange.failed charge")
			},
			want: "m1 at charge from {received in} (failed at charge)"},
		{name: "after a router with two links",
			history: func(h *fakeHistory) map[string]string {
				return h.exec("orders", "7", "m1", "received in", "completed charge", "completed approve", "completed route", "routed route 0", "failed left", "exchange.failed left")
			},
			req: func(map[string]string) ReplayRequest {
				return ReplayRequest{MessageID: "m1", From: "route", After: true}
			},
			want: "m1 error: step route has 2 outbound links: the message cannot continue after it; name the first step of a branch with from (failed at left)"},

		// What is not replayed.
		{name: "its last execution completed",
			history: func(h *fakeHistory) map[string]string {
				return h.exec("orders", "7", "m1", "received in", "completed charge", "exchange.completed")
			},
			want: "m1 skipped: its last execution completed"},
		{name: "forced: once more from where the execution started",
			history: func(h *fakeHistory) map[string]string {
				return h.exec("orders", "7", "m1", "received in", "completed charge", "exchange.completed")
			},
			req:  func(map[string]string) ReplayRequest { return ReplayRequest{MessageID: "m1", Force: true} },
			want: "m1 after in from {received in}"},
		{name: "replayed already, and that completed",
			history: func(h *fakeHistory) map[string]string {
				h.exec("orders", "7", "m1", failedOrder...)
				return h.exec("orders", "7", "m1", "replayed approve", "completed approve", "exchange.completed")
			},
			want: "m1 skipped: it was replayed already, and that completed"},
		{name: "a replay that failed again is replayed from its own states",
			history: func(h *fakeHistory) map[string]string {
				h.exec("orders", "7", "m1", failedOrder...)
				return h.exec("orders", "7", "m1", "replayed approve", "failed approve", "exchange.failed approve")
			},
			want: "m1 at approve from {replayed approve} (failed at approve)"},
		{name: "from a step that ran in the execution a replay continued",
			history: func(h *fakeHistory) map[string]string {
				ids := h.exec("orders", "7", "m1", failedOrder...)
				again := h.exec("orders", "7", "m1", "replayed approve", "failed approve", "exchange.failed approve")
				for i := range h.list { // the replay continued the state charge left
					if h.list[i].ID == again["replayed approve"] {
						h.list[i].Parent = ids["completed charge"]
					}
				}
				return ids
			},
			req:  func(map[string]string) ReplayRequest { return ReplayRequest{MessageID: "m1", From: "charge"} },
			want: "m1 at charge from {received in} (failed at approve)"},
		{name: "from a step of an execution it did not continue",
			history: func(h *fakeHistory) map[string]string {
				h.exec("orders", "7", "m1", failedOrder...)
				return h.exec("orders", "7", "m1", "received in", "failed charge", "exchange.failed charge") // delivered again, from the start
			},
			req:  func(map[string]string) ReplayRequest { return ReplayRequest{MessageID: "m1", From: "approve"} },
			want: "m1 error: the message did not get to step approve on its way to where it is now (failed at charge)"},
		{name: "handled by an error route",
			history: func(h *fakeHistory) map[string]string {
				return h.exec("orders", "7", "m1", "received in", "failed charge", "caught err", "completed park", "exchange.handled charge")
			},
			want: "m1 skipped: an error route handled its failure: replay it with status handled (failed at charge)"},
		{name: "handled, and asked for",
			history: func(h *fakeHistory) map[string]string {
				return h.exec("orders", "7", "m1", "received in", "failed charge", "caught err", "completed park", "exchange.handled charge")
			},
			req:  func(map[string]string) ReplayRequest { return ReplayRequest{MessageID: "m1", Status: "handled"} },
			want: "m1 at charge from {received in} (failed at charge)"},
		{name: "interrupted: not without incomplete",
			history: func(h *fakeHistory) map[string]string {
				return h.exec("orders", "7", "m1", "received in", "completed charge")
			},
			want: "m1 skipped: its last execution was interrupted (it has no end): replay it with incomplete"},
		{name: "interrupted, with incomplete: after the last step that completed",
			history: func(h *fakeHistory) map[string]string {
				return h.exec("orders", "7", "m1", "received in", "completed charge")
			},
			req:  func(map[string]string) ReplayRequest { return ReplayRequest{MessageID: "m1", Incomplete: true} },
			want: "m1 after charge from {completed charge}"},
		{name: "interrupted on its way along a link of a router",
			history: func(h *fakeHistory) map[string]string {
				return h.exec("orders", "7", "m1", "received in", "completed charge", "completed approve", "completed route", "routed route 1")
			},
			req:  func(map[string]string) ReplayRequest { return ReplayRequest{MessageID: "m1", Incomplete: true} },
			want: "m1 at right from {routed route 1} [step right is in a branch of router route: it continues to the end of that branch only]"},
		{name: "interrupted when a router had chosen: the router chooses again",
			history: func(h *fakeHistory) map[string]string {
				return h.exec("orders", "7", "m1", "received in", "completed charge", "completed approve", "completed route")
			},
			req:  func(map[string]string) ReplayRequest { return ReplayRequest{MessageID: "m1", Incomplete: true} },
			want: "m1 at route from {completed approve}"},
		{name: "interrupted in an error route: not known where to go on",
			history: func(h *fakeHistory) map[string]string {
				return h.exec("orders", "7", "m1", "received in", "failed charge", "caught err")
			},
			req:  func(map[string]string) ReplayRequest { return ReplayRequest{MessageID: "m1", Incomplete: true} },
			want: "m1 error: the message was last caught at step err: where it goes on from there is not known; say it with from"},
		{name: "stopped without a failed step: after the last step that completed",
			history: func(h *fakeHistory) map[string]string {
				return h.exec("orders", "7", "m1", "received in", "completed charge", "exchange.failed")
			},
			want: "m1 after charge from {completed charge}"},
		{name: "still in progress",
			history: func(h *fakeHistory) map[string]string {
				h.clock = time.Date(2026, 11, 29, 12, 30, 0, 0, time.UTC) // after the runtime started
				return h.exec("orders", "7", "m1", "received in", "completed charge")
			},
			req: func(map[string]string) ReplayRequest {
				return ReplayRequest{MessageID: "m1", Incomplete: true, Force: true}
			},
			want: "m1 skipped: its execution is still in progress"},
		{name: "a durable queue still holds it",
			env: func(fl *replayFlow) {
				fl.Queued = func(id string) string { return map[string]string{"m1": "orders"}[id] }
			},
			want: "m1 skipped: queue orders still holds it and delivers it again (failed at approve)"},
		{name: "its flow is not loaded",
			history: func(h *fakeHistory) map[string]string { return h.exec("billing", "1", "m1", failedOrder...) },
			want:    "m1 skipped: flow billing is not loaded (failed at approve)"},
		{name: "its flow is paused",
			env:  func(fl *replayFlow) { fl.State = Paused },
			want: "m1 skipped: flow orders is paused (failed at approve)"},
		{name: "the state it continues from is no longer kept",
			history: func(h *fakeHistory) map[string]string {
				ids := h.exec("orders", "7", "m1", failedOrder...)
				h.errs[ids["completed charge"]] = ErrHistoryExpired
				return ids
			},
			want: "m1 skipped: state {completed charge} is older than the history that is kept (failed at approve)"},
		{name: "a state the history stored without a value is refused",
			history: func(h *fakeHistory) map[string]string {
				ids := h.exec("orders", "7", "m1", failedOrder...)
				h.msgs[ids["completed charge"]] = HistoryState{Message: Message{}, Incomplete: []string{"body", "scan"}}
				return ids
			},
			want: "m1 error: state {completed charge} lacks values the history did not store (body, scan): the message cannot be put together (failed at approve)"},

		// A message that was in more than one flow.
		{name: "failed in one flow, completed in another: the one that failed",
			history: func(h *fakeHistory) map[string]string {
				h.exec("intake", "1", "m1", "received in", "completed send", "exchange.completed")
				return h.exec("orders", "7", "m1", failedOrder...)
			},
			want: "m1 at approve from {completed charge} (failed at approve)"},
		{name: "failed in two flows: say which",
			history: func(h *fakeHistory) map[string]string {
				h.exec("intake", "1", "m1", "received in", "failed send", "exchange.failed send")
				return h.exec("orders", "7", "m1", failedOrder...)
			},
			wantErr: "message m1 can be replayed in flows intake, orders: say in which with flow"},
		{name: "failed in two flows, and the flow is given",
			history: func(h *fakeHistory) map[string]string {
				h.exec("intake", "1", "m1", "received in", "failed send", "exchange.failed send")
				return h.exec("orders", "7", "m1", failedOrder...)
			},
			req:  func(map[string]string) ReplayRequest { return ReplayRequest{MessageID: "m1", Flow: "orders"} },
			want: "m1 at approve from {completed charge} (failed at approve)"},
		{name: "completed in every flow: why not, per flow",
			history: func(h *fakeHistory) map[string]string {
				h.exec("intake", "1", "m1", "received in", "exchange.completed")
				return h.exec("orders", "7", "m1", "received in", "exchange.completed")
			},
			want: "m1 skipped: its last execution completed\nm1 skipped: its last execution completed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeHistory()
			var ids map[string]string
			if tc.history != nil {
				ids = tc.history(h)
			} else {
				ids = h.exec("orders", "7", "m1", failedOrder...)
			}
			req := ReplayRequest{MessageID: "m1"}
			if tc.req != nil {
				req = tc.req(ids)
			}
			plans, more, err := planReplay(context.Background(), h, planEnv(tc.env), req)
			if tc.wantErr != "" {
				var re *ReplayRequestError
				if !errors.As(err, &re) || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want a request error with %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || more {
				t.Fatalf("err %v, more %t", err, more)
			}
			want := tc.want
			for text, id := range ids {
				want = strings.ReplaceAll(want, "{"+text+"}", id)
			}
			if got := planText(plans); got != want {
				t.Errorf("plan:\n%s\nwant:\n%s", got, want)
			}
			for _, p := range plans {
				if p.run != (p.item.Skipped == "" && p.item.Error == "") {
					t.Errorf("run = %t for %+v", p.run, p.item)
				}
			}
		})
	}
}

func TestPlanReplayOfASet(t *testing.T) {
	h := newFakeHistory()
	h.exec("orders", "7", "m1", failedOrder...)                                                          // failed at approve, 10:00:03
	h.exec("orders", "7", "m2", "received in", "failed charge", "exchange.failed charge")                // failed at charge
	h.exec("orders", "7", "m3", "received in", "completed charge", "exchange.completed")                 // completed
	h.exec("orders", "7", "m4", failedOrder...)                                                          // failed at approve ...
	h.exec("orders", "7", "m4", "replayed approve", "completed approve", "exchange.completed")           // ... and replayed
	h.exec("orders", "7", "m5", "received in", "failed charge", "caught err", "exchange.handled charge") // handled
	h.exec("orders", "7", "m6", "received in", "completed charge")                                       // interrupted
	h.exec("billing", "1", "m7", "received in", "failed charge", "exchange.failed charge")               // another flow
	h.exec("orders", "7", "m8", "received in", "completed charge", "failed approve", "exchange.failed approve")
	h.exec("orders", "7", "m9", "received in", "completed charge", "failed approve", "exchange.failed approve")
	h.clock = time.Date(2026, 11, 29, 12, 30, 0, 0, time.UTC)
	h.exec("orders", "7", "m10", "received in", "completed charge") // in progress: after the runtime started

	ids := func(plans []plannedReplay) string {
		var out []string
		for _, p := range plans {
			out = append(out, p.item.MessageID)
		}
		return strings.Join(out, " ")
	}
	tests := []struct {
		name string
		req  ReplayRequest
		want string
		more bool
	}{
		{"failed", ReplayRequest{Flow: "orders", Status: "failed"}, "m1 m2 m8 m9", false},
		{"failed at a step", ReplayRequest{Flow: "orders", Status: "failed", Step: "charge"}, "m2", false},
		{"handled", ReplayRequest{Flow: "orders", Status: "handled"}, "m5", false},
		{"incomplete", ReplayRequest{Flow: "orders", Incomplete: true}, "m6", false},
		{"incomplete, by the step it got to", ReplayRequest{Flow: "orders", Incomplete: true, Step: "approve"}, "", false},
		{"a limit", ReplayRequest{Flow: "orders", Status: "failed", Limit: 3}, "m1 m2 m8", true},
		{"a limit that is not reached", ReplayRequest{Flow: "orders", Status: "failed", Limit: 4}, "m1 m2 m8 m9", false},
		{"since", ReplayRequest{Flow: "orders", Status: "failed", Since: time.Date(2026, 11, 29, 10, 0, 5, 0, time.UTC)}, "m2 m8 m9", false},
		{"until", ReplayRequest{Flow: "orders", Status: "failed", Until: time.Date(2026, 11, 29, 10, 0, 5, 0, time.UTC)}, "m1", false},
		{"another flow", ReplayRequest{Flow: "billing", Status: "failed"}, "m7", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plans, more, err := planReplay(context.Background(), h, planEnv(nil), tc.req)
			if err != nil || more != tc.more || ids(plans) != tc.want {
				t.Errorf("plan = %q, more %t, err %v; want %q, more %t", ids(plans), more, err, tc.want, tc.more)
			}
		})
	}

	// A flow that is not loaded and has nothing to replay: its id is wrong.
	_, _, err := planReplay(context.Background(), h, planEnv(nil), ReplayRequest{Flow: "ordres", Status: "failed"})
	var re *ReplayRequestError
	if !errors.As(err, &re) || !strings.Contains(err.Error(), "flow ordres not found") {
		t.Errorf("an unknown flow: %v", err)
	}
	// A flow that is not loaded, but has history: its messages are listed, and skipped.
	plans, _, err := planReplay(context.Background(), h, planEnv(nil), ReplayRequest{Flow: "billing", Status: "failed"})
	if err != nil || planText(plans) != "m7 skipped: flow billing is not loaded (failed at charge)" {
		t.Errorf("a flow that is not loaded: %q, %v", planText(plans), err)
	}
}

func TestReplayRequestIsChecked(t *testing.T) {
	body := "new"
	bad := map[string]ReplayRequest{
		"give a message id, or a flow":                {},
		"say which messages of flow orders":           {Flow: "orders"},
		"status and incomplete select different":      {Flow: "orders", Status: "failed", Incomplete: true},
		`status must be "failed" or "handled"`:        {Flow: "orders", Status: "completed"},
		"from, after and force are for one message":   {Flow: "orders", Status: "failed", From: "charge"},
		"force are for one message":                   {Flow: "orders", Status: "failed", Force: true},
		"until is before since":                       {Flow: "orders", Status: "failed", Since: time.Unix(20, 0), Until: time.Unix(10, 0)},
		"limit must be between 1 and 1000":            {Flow: "orders", Status: "failed", Limit: 1001},
		"limit must be between":                       {Flow: "orders", Status: "failed", Limit: -1},
		"timeoutMs must be between":                   {MessageID: "m1", TimeoutMS: 600001},
		"select a set of messages of a flow":          {MessageID: "m1", Step: "charge"},
		"a set of messages of a flow: leave out":      {MessageID: "m1", Limit: 5},
		"after needs from or state":                   {MessageID: "m1", After: true},
		"body is not a header":                        {MessageID: "m1", Set: map[string]string{"body": "x"}},
		"Message-Id cannot be changed":                {MessageID: "m1", Set: map[string]string{"Message-Id": "x"}},
		"metadata.state is metadata":                  {MessageID: "m1", Set: map[string]string{"metadata.state": "1.14.0"}},
		"metadata.vars is metadata":                   {MessageID: "m1", Unset: []string{"metadata.vars"}},
		"a header to set or unset needs a name":       {MessageID: "m1", Unset: []string{" "}},
		"header approved is both set and unset":       {MessageID: "m1", Set: map[string]string{"approved": "yes"}, Unset: []string{"approved"}},
		"body is not a header: replace the body with": {MessageID: "m1", Unset: []string{"body"}, Body: &body},
	}
	h := newFakeHistory()
	h.exec("orders", "7", "m1", failedOrder...)
	for want, req := range bad {
		_, _, err := planReplay(context.Background(), h, planEnv(nil), req)
		var re *ReplayRequestError
		if !errors.As(err, &re) || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: err = %v, want a request error with %q", req, err, want)
		}
	}
}

// TestPlanReplayChangesTheMessage: set, unset and body are made in the
// message the replay continues with, and its note names the keys, no values.
func TestPlanReplayChangesTheMessage(t *testing.T) {
	h := newFakeHistory()
	ids := h.exec("orders", "7", "m1", failedOrder...)
	body := "corrected"
	plans, _, err := planReplay(context.Background(), h, planEnv(nil), ReplayRequest{MessageID: "m1",
		Set: map[string]string{"region": "EU", "approved": "yes"}, Unset: []string{"draft"}, Body: &body})
	if err != nil || len(plans) != 1 || !plans[0].run {
		t.Fatalf("plans = %+v, %v", plans, err)
	}
	p := plans[0]
	want := Message{Body: "corrected", message.MessageID: "m1", message.State: ids["completed charge"], "region": "EU", "approved": "yes"}
	if !reflect.DeepEqual(p.msg, want) {
		t.Errorf("message = %v\nwant %v", p.msg, want)
	}
	if p.note != "set approved, region; unset draft; body replaced" || strings.Contains(p.note+p.cause, "EU") || strings.Contains(p.note+p.cause, "corrected") {
		t.Errorf("note = %q, cause = %q", p.note, p.cause)
	}
	if want := "replay of execution " + ids["received in"] + " (exchange.failed at approve)"; p.cause != want {
		t.Errorf("cause = %q, want %q", p.cause, want)
	}
	// What the flow once received, for an error handler that wants it back.
	if p.original == nil || p.original[message.State] != ids["received in"] || p.original["draft"] != "yes" {
		t.Errorf("original = %v", p.original)
	}
	if p.at != (engine.EntryPoint{Step: "approve"}) {
		t.Errorf("entry = %+v", p.at)
	}
}

// gathers is a router that gathers the outcomes of its branches.
type gathers struct{}

func (gathers) Route(context.Context, Message) ([]stepdef.Route, error) { return nil, nil }
func (gathers) Gather(context.Context, Message, []stepdef.Outcome) ([]stepdef.Route, error) {
	return nil, nil
}

// TestPlanReplayInAGatheredBranch: a message that enters a branch of a router
// that gathers is warned about twice: the branch ends it, and its outcome is
// not gathered.
func TestPlanReplayInAGatheredBranch(t *testing.T) {
	lookup := &flowdef.Node{ID: "lookup", Kind: flowdef.Action}
	enrich := &flowdef.Node{ID: "enrich-route", Kind: flowdef.Router, Processor: gathers{}, Next: []*flowdef.Node{lookup}}
	f := &flowdef.Flow{ID: "orders", Version: "7", Source: &flowdef.Node{ID: "in", Kind: flowdef.Source, Next: []*flowdef.Node{enrich}}}
	env := replayEnv{started: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC), flow: func(string) (*replayFlow, error) {
		return &replayFlow{Version: "7", State: Started, Locate: func(step string) (engine.Position, error) { return engine.Locate(f, step) }}, nil
	}}
	h := newFakeHistory()
	ids := h.exec("orders", "7", "m1", "received in", "completed enrich-route", "routed enrich-route 0", "failed lookup", "exchange.failed lookup")
	plans, _, err := planReplay(context.Background(), h, env, ReplayRequest{MessageID: "m1"})
	want := "m1 at lookup from " + ids["routed enrich-route 0"] + " (failed at lookup) [step lookup is in a branch of router enrich-route: it continues to the end of that branch only, and its outcome is not gathered]"
	if err != nil || planText(plans) != want {
		t.Errorf("plan = %q, %v\nwant   %q", planText(plans), err, want)
	}
}

const replayOrders = `
message order { body: "o-1" }

flow orders(version: 7) {
  message:order as in
    -> %s as charge
    -> %s as approve
    -> %s as archive
}
`

// replayFlows loads replayOrders with a step charge that counts and sets a
// flow variable, a step approve that fails unless the header approved is
// "yes", and a step archive that counts and checks the variable.
func replayFlows(t *testing.T, r *Runtime) (flows map[string]*Flow, charged, archived *atomic.Int64, lookup func(string) (*engine.Runner, error)) {
	t.Helper()
	charged, archived = &atomic.Int64{}, &atomic.Int64{}
	charge := runtimeStep(t, func(_ context.Context, m Message) (Message, error) {
		charged.Add(1)
		m["charged"] = "yes"
		m.SetVar("receipt", "r-1")
		return m, nil
	})
	approve := runtimeStep(t, func(_ context.Context, m Message) (Message, error) {
		if m["approved"] != "yes" {
			return nil, errors.New("not approved")
		}
		return m, nil
	})
	archive := runtimeStep(t, func(_ context.Context, m Message) (Message, error) {
		if v, _ := m.Var("receipt"); v != "r-1" || m[message.OriginalBody] != "o-1" {
			return nil, fmt.Errorf("the variable or the original body did not survive: %v, %v", v, m[message.OriginalBody])
		}
		archived.Add(1)
		return m, nil
	})
	flows, _ = historyProgram(t, r, fmt.Sprintf(replayOrders, charge, approve, archive))
	lookup = func(id string) (*engine.Runner, error) {
		if f := flows[id]; f != nil {
			return f.Runner, nil
		}
		return nil, fmt.Errorf("flow %s not found", id)
	}
	return flows, charged, archived, lookup
}

// TestReplayContinuesAFailedMessage: a message that failed at a step is
// replayed at that step, with a header corrected. The step before it does not
// run again, the variables of the flow are there, and the history shows the
// failed execution and the replay under the one message id.
func TestReplayContinuesAFailedMessage(t *testing.T) {
	r := runtimeNew(t, ChannelConfig{Directory: t.TempDir(), History: &HistoryConfig{}})
	flows, charged, archived, lookup := replayFlows(t, r)
	ctx := context.Background()
	m := flows["orders"].NewMessage()
	id := m[message.MessageID].(string)
	if _, err := flows["orders"].Request(ctx, m); err == nil {
		t.Fatal("the order did not fail")
	}
	if charged.Load() != 1 || archived.Load() != 0 {
		t.Fatalf("charged %d, archived %d before the replay", charged.Load(), archived.Load())
	}

	// A dry run plans and runs nothing.
	req := ReplayRequest{Flow: "orders", Status: "failed", Step: "approve", Set: map[string]string{"approved": "yes"}, DryRun: true}
	report, err := r.Replay(ctx, lookup, req)
	if err != nil || len(report.Items) != 1 || !report.DryRun {
		t.Fatalf("dry run = %+v, %v", report, err)
	}
	if it := report.Items[0]; it.MessageID != id || it.Flow != "orders" || it.FailedAt != "approve" || it.Step != "approve" || it.After ||
		it.Outcome != "" || it.State == "" || it.Time.IsZero() || len(it.Warnings) != 0 {
		t.Errorf("planned item = %+v", it)
	}
	if charged.Load() != 1 || archived.Load() != 0 {
		t.Fatalf("a dry run ran steps: charged %d, archived %d", charged.Load(), archived.Load())
	}

	// For real.
	req.DryRun = false
	report, err = r.Replay(ctx, lookup, req)
	if err != nil || len(report.Items) != 1 {
		t.Fatalf("replay = %+v, %v", report, err)
	}
	it := report.Items[0]
	if it.Outcome != ReplayCompleted || it.Error != "" || it.Steps != 2 || it.NewState == "" || it.NewState == it.State {
		t.Errorf("replayed item = %+v", it)
	}
	if charged.Load() != 1 || archived.Load() != 1 {
		t.Errorf("charged %d times and archived %d times; want charge not to run again and archive to run once", charged.Load(), archived.Load())
	}
	if s := flows["orders"].Status(); s.Completed != 1 || s.Failed != 1 {
		t.Errorf("flow status = %+v, want the replay counted as a completed message", s)
	}

	// The history: two executions under one message id.
	h := r.History()
	lines, by := timeline(t, h, id)
	want := []string{
		"orders received in", "orders completed charge", "orders failed approve", "orders exchange.failed approve",
		"orders replayed approve", "orders completed approve", "orders completed archive", "orders exchange.completed",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("timeline:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	replayed, first := by["orders replayed approve"], by["orders received in"]
	if replayed.Parent != by["orders completed charge"].ID || replayed.Exec != replayed.ID || replayed.Exec == first.Exec || !replayed.Snapshot || replayed.Link != -1 ||
		replayed.MessageID != id || replayed.Version != "7" {
		t.Errorf("replayed transition = %+v", replayed)
	}
	if want := "replay of execution " + first.ID + " (exchange.failed at approve); set approved"; replayed.Note != want {
		t.Errorf("note = %q, want %q", replayed.Note, want)
	}
	if it.State != replayed.Parent || it.NewState != by["orders completed archive"].ID {
		t.Errorf("item states %s -> %s; want %s -> %s", it.State, it.NewState, replayed.Parent, by["orders completed archive"].ID)
	}
	st, err := h.Message(it.NewState)
	if err != nil || st.Message["approved"] != "yes" || st.Message["charged"] != "yes" || st.Message[Body] != "o-1" {
		t.Errorf("the message after the replay = %v, %v", st.Message, err)
	}
	if trail, _ := st.Message[message.Trail].(string); trail != "flow:orders source:in action:charge replay:approve action:approve sink:archive" {
		t.Errorf("trail = %q", trail)
	}
	// What failed is as it was.
	if st, err := h.Message(by["orders failed approve"].ID); err != nil || st.Message["approved"] != nil {
		t.Errorf("the failed state changed: %v, %v", st.Message, err)
	}

	// A second time: nothing is left to replay, and the message says why.
	if report, err = r.Replay(ctx, lookup, req); err != nil || len(report.Items) != 0 {
		t.Errorf("replaying the set again = %+v, %v; want nothing", report, err)
	}
	report, err = r.Replay(ctx, lookup, ReplayRequest{MessageID: id})
	if err != nil || len(report.Items) != 1 || report.Items[0].Skipped != "it was replayed already, and that completed" || report.Items[0].Outcome != "" {
		t.Errorf("replaying the message again = %+v, %v", report, err)
	}
	if charged.Load() != 1 || archived.Load() != 1 {
		t.Errorf("a skipped replay ran steps: charged %d, archived %d", charged.Load(), archived.Load())
	}

	// Forced, from a step: that step runs again.
	report, err = r.Replay(ctx, lookup, ReplayRequest{MessageID: id, Force: true, From: "archive"})
	if err != nil || len(report.Items) != 1 || report.Items[0].Outcome != ReplayCompleted || archived.Load() != 2 || charged.Load() != 1 {
		t.Errorf("forced replay = %+v, %v; archived %d, charged %d", report, err, archived.Load(), charged.Load())
	}
}

// TestReplayThatFailsAgain: without the correction the replay fails at the
// same step; that is its outcome, and the message can be replayed again.
func TestReplayThatFailsAgain(t *testing.T) {
	r := runtimeNew(t, ChannelConfig{Directory: t.TempDir(), History: &HistoryConfig{}})
	flows, charged, _, lookup := replayFlows(t, r)
	ctx := context.Background()
	m := flows["orders"].NewMessage()
	id := m[message.MessageID].(string)
	flows["orders"].Request(ctx, m)

	report, err := r.Replay(ctx, lookup, ReplayRequest{MessageID: id})
	if err != nil || len(report.Items) != 1 {
		t.Fatalf("replay = %+v, %v", report, err)
	}
	if it := report.Items[0]; it.Outcome != ReplayFailed || !strings.Contains(it.Error, "not approved") || it.NewState == "" {
		t.Errorf("item = %+v", it)
	}
	report, err = r.Replay(ctx, lookup, ReplayRequest{MessageID: id, Set: map[string]string{"approved": "yes"}})
	if err != nil || len(report.Items) != 1 || report.Items[0].Outcome != ReplayCompleted || charged.Load() != 1 {
		t.Errorf("second replay = %+v, %v; charged %d", report, err, charged.Load())
	}
	lines, _ := timeline(t, r.History(), id)
	if len(lines) != 4+3+4 {
		t.Errorf("timeline = %v; want the execution and two replays", lines)
	}

	// A flow that is stopped takes no replay: the message is skipped.
	flows["orders"].Request(ctx, flows["orders"].NewMessage())
	flows["orders"].Stop()
	report, err = r.Replay(ctx, lookup, ReplayRequest{Flow: "orders", Status: "failed"})
	if err != nil || len(report.Items) != 1 || report.Items[0].Skipped != "flow orders is stopped" {
		t.Errorf("replay into a stopped flow = %+v, %v", report, err)
	}
	// A flow that is gone.
	report, err = r.Replay(ctx, func(id string) (*engine.Runner, error) { return nil, &engine.NotFoundError{ID: id} }, ReplayRequest{Flow: "orders", Status: "failed"})
	if err != nil || len(report.Items) != 1 || report.Items[0].Skipped != "flow orders is not loaded" {
		t.Errorf("replay into a flow that is not loaded = %+v, %v", report, err)
	}
	// A host that cannot hand out its flows at the moment.
	report, err = r.Replay(ctx, func(string) (*engine.Runner, error) { return nil, errors.New("the service is reloading its flows") }, ReplayRequest{Flow: "orders", Status: "failed"})
	if err != nil || len(report.Items) != 1 || report.Items[0].Skipped != "flow orders cannot take it now: the service is reloading its flows" {
		t.Errorf("replay while the flows are replaced = %+v, %v", report, err)
	}
}

func TestReplayNeedsAHistory(t *testing.T) {
	r := runtimeNew(t, ChannelConfig{Directory: t.TempDir()})
	_, err := r.Replay(context.Background(), func(string) (*engine.Runner, error) { return nil, nil }, ReplayRequest{MessageID: "m"})
	if !errors.Is(err, ErrNoHistory) {
		t.Errorf("err = %v, want ErrNoHistory", err)
	}
	r = runtimeNew(t, ChannelConfig{Directory: t.TempDir(), History: &HistoryConfig{}})
	_, err = r.Replay(context.Background(), func(string) (*engine.Runner, error) { return nil, errors.New("none") }, ReplayRequest{})
	var re *ReplayRequestError
	if !errors.As(err, &re) {
		t.Errorf("an empty request: %v", err)
	}
}

const replayQueued = `
message order { body: "o-1" }

flow producer {
  message:order as in -> queue:jobs(delivery: "enqueue") as send
}

flow consumer {
  queue:jobs as take -> %s as work
}
`

// TestReplayLeavesWhatAQueueDeliversAgain: a message a durable queue still
// holds is not replayed by hand; once the queue gave it up (to its dead
// letter queue) it is.
func TestReplayLeavesWhatAQueueDeliversAgain(t *testing.T) {
	r := runtimeNew(t, ChannelConfig{Directory: t.TempDir(), History: &HistoryConfig{},
		Queues: map[string]QueueConfig{"jobs": {Durable: true, MaxDeliveries: 2, RetryDelayMS: 400}}})
	var calls atomic.Int64
	var open atomic.Bool
	work := runtimeStep(t, func(_ context.Context, m Message) (Message, error) {
		calls.Add(1)
		if !open.Load() {
			return nil, errors.New("closed")
		}
		return m, nil
	})
	flows, results := historyProgram(t, r, fmt.Sprintf(replayQueued, work))
	lookup := func(id string) (*engine.Runner, error) { return flows[id].Runner, nil }
	m := flows["producer"].NewMessage()
	id := m[message.MessageID].(string)
	runtimeRequest(t, flows["producer"], m)
	wait := func(n int) {
		t.Helper()
		for got := 0; got < n; got++ {
			select {
			case <-results:
			case <-time.After(5 * time.Second):
				t.Fatalf("%d of %d results within 5s", got, n)
			}
		}
	}
	wait(2) // the producer, and the first delivery, which failed

	// The queue waits to deliver it a second time.
	report, err := r.Replay(context.Background(), lookup, ReplayRequest{MessageID: id, Flow: "consumer"})
	if err != nil || len(report.Items) != 1 || report.Items[0].Skipped != "queue jobs still holds it and delivers it again" {
		t.Fatalf("replay of a queued message = %+v, %v", report, err)
	}
	if report, err = r.Replay(context.Background(), lookup, ReplayRequest{Flow: "consumer", Status: "failed"}); err != nil || len(report.Items) != 1 || report.Items[0].Skipped == "" {
		t.Errorf("replay of the set = %+v, %v", report, err)
	}
	wait(1) // the second delivery fails too: the message goes to the dead letter queue
	if calls.Load() != 2 {
		t.Fatalf("work ran %d times, want 2 deliveries", calls.Load())
	}
	open.Store(true)
	report, err = r.Replay(context.Background(), lookup, ReplayRequest{MessageID: id, Flow: "consumer"})
	if err != nil || len(report.Items) != 1 || report.Items[0].Outcome != ReplayCompleted || report.Items[0].Step != "work" || calls.Load() != 3 {
		t.Errorf("replay after the queue gave it up = %+v, %v; work ran %d times", report, err, calls.Load())
	}
	lines, _ := timeline(t, r.History(), id)
	if got := strings.Join(lines[len(lines)-3:], ", "); got != "consumer replayed work, consumer completed work, consumer exchange.completed" {
		t.Errorf("the replay in the timeline: %s", got)
	}
}

// TestReplayPendingAndInProgress: a replay that takes longer than its timeout
// is reported as pending and goes on; while it does, the message is not
// replayed a second time.
func TestReplayPendingAndInProgress(t *testing.T) {
	r := runtimeNew(t, ChannelConfig{Directory: t.TempDir(), History: &HistoryConfig{}})
	release := make(chan struct{})
	var blocked atomic.Bool
	step := runtimeStep(t, func(ctx context.Context, m Message) (Message, error) {
		if m["again"] != "yes" {
			return nil, errors.New("first time")
		}
		blocked.Store(true)
		<-release
		return m, nil
	})
	flows, results := historyProgram(t, r, fmt.Sprintf("message order { body: \"o-1\" }\nflow slow {\n  message:order as in -> %s as work\n}\n", step))
	lookup := func(id string) (*engine.Runner, error) { return flows[id].Runner, nil }
	m := flows["slow"].NewMessage()
	id := m[message.MessageID].(string)
	flows["slow"].Request(context.Background(), m)
	<-results

	report, err := r.Replay(context.Background(), lookup, ReplayRequest{MessageID: id, Set: map[string]string{"again": "yes"}, TimeoutMS: 50})
	if err != nil || len(report.Items) != 1 || report.Items[0].Outcome != ReplayPending || !blocked.Load() {
		t.Fatalf("replay = %+v, %v; want it pending", report, err)
	}
	report, err = r.Replay(context.Background(), lookup, ReplayRequest{MessageID: id, Set: map[string]string{"again": "yes"}})
	if err != nil || len(report.Items) != 1 || report.Items[0].Skipped != "its execution is still in progress" {
		t.Errorf("a second replay while the first runs = %+v, %v", report, err)
	}
	close(release)
	select {
	case o := <-results:
		if o.err != nil {
			t.Errorf("the pending replay failed: %v", o.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the pending replay did not end")
	}
	report, err = r.Replay(context.Background(), lookup, ReplayRequest{MessageID: id})
	if err != nil || len(report.Items) != 1 || report.Items[0].Skipped != "it was replayed already, and that completed" {
		t.Errorf("after the pending replay completed = %+v, %v", report, err)
	}
	if list, _ := r.History().Last(context.Background(), HistoryFilter{MessageID: id, Status: []string{history.StatusReplayed}}, 0); len(list) != 1 {
		t.Errorf("%d replayed transitions, want 1", len(list))
	}
}
