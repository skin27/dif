package api

import (
	"context"
	"fmt"
	"time"

	"dif/engine"
	flowdef "dif/flows/definition"
	"dif/internal/history"
)

// A flow with resume: true continues a message its source delivers a second
// time after the last step that completed in the delivery before. The engine
// asks a Checkpointer how far that got; the one here answers from the message
// history, which is why such a flow needs to be recorded.

// checkpointDeadline bounds the search for a checkpoint. A message whose
// checkpoint is not found in time starts again at its first step.
const checkpointDeadline = 10 * time.Second

// checkResume refuses a flow that resumes but is not recorded: without its
// history there is nothing to resume from, and the option would silently do
// nothing.
func (r *Runtime) checkResume(f *flowdef.Flow) error {
	switch {
	case !f.Resume || r.recorderFor(f) != nil:
		return nil
	case r.history == nil:
		return fmt.Errorf("flow %q: resume: true needs the message history: give the channels of the runtime a history (channels.history in a service configuration)", f.ID)
	}
	return fmt.Errorf("flow %q: resume: true needs the flow to be recorded in the message history: it is kept out of it (history: false, or a history that records only the flows that say history: true)", f.ID)
}

// checkpointerFor returns the checkpointer of f: that of the history, for a
// flow that resumes; nil otherwise.
func (r *Runtime) checkpointerFor(f *flowdef.Flow) engine.Checkpointer {
	if r == nil || !f.Resume || r.recorderFor(f) == nil {
		return nil
	}
	return historyCheckpointer{w: r.history, version: f.Version}
}

// historyCheckpointer finds in a history how far the last execution of a
// message got in a flow of this version.
type historyCheckpointer struct {
	w       *history.Writer
	version string
}

// Checkpoint looks up the last execution of the message in the flow and
// follows it along path: every step that completed, in order, until one did
// not. The message of the last of those states is the checkpoint. An
// execution of another version of the flow gives none: what its steps made
// of the message is not what the steps of this version expect to go on with.
//
// It reads the newest segments of the history first and stops at the
// execution it looks for, which is as a rule the last thing the flow did; a
// message the history does not have at all costs a search of everything that
// is retained.
func (c historyCheckpointer) Checkpoint(flowID, messageID string, path []string) (engine.Checkpoint, bool, error) {
	none := engine.Checkpoint{}
	ctx, cancel := context.WithTimeout(context.Background(), checkpointDeadline)
	defer cancel()
	r := c.w.Reader()
	firsts, err := r.Last(ctx, history.Filter{MessageID: messageID, Flow: flowID,
		Status: []string{history.StatusReceived, history.StatusResumed, history.StatusReplayed}}, 1)
	if err != nil || len(firsts) == 0 {
		return none, false, err
	}
	first := firsts[0]
	next := 0
	if first.Version != c.version {
		return none, false, nil
	}
	switch first.Status {
	case history.StatusReplayed:
		return none, false, nil // someone replayed it by hand: that is not a delivery to continue
	case history.StatusResumed:
		// It continued after first.Step before: it is at least that far.
		at := -1
		for i, step := range path {
			if step == first.Step {
				at = i
			}
		}
		if at < 0 {
			return none, false, nil
		}
		next = at + 1
	}
	state := first.ID
	finished, off := false, false
	if _, err := r.Scan(ctx, first.Position, history.Filter{Exec: first.ID}, func(t history.Transition) bool {
		switch {
		case t.ID == first.ID:
		case t.End():
			finished = t.Status == history.StatusExchangeCompleted
			return false
		case t.Detached, off:
		case t.Status == history.StatusCompleted && next < len(path) && t.Step == path[next]:
			next++
			state = t.ID
		default:
			off = true // a failure, or a step that is not on the path: nothing after it is on the way
		}
		return true
	}); err != nil {
		return none, false, err
	}
	if next == 0 && !finished {
		return none, false, nil
	}
	// What the flow received, at the start of the delivery: an execution that
	// resumed leads back to the one it continued.
	entry := first
	for hops := 0; entry.Status != history.StatusReceived; hops++ {
		if hops == 64 || entry.Parent == "" {
			return none, false, nil
		}
		parent, err := r.Get(entry.Parent)
		if err != nil {
			return none, false, nil
		}
		if entry, err = r.Get(parent.Exec); err != nil {
			return none, false, nil
		}
	}
	received, err := r.Message(entry.ID)
	if err != nil || len(received.Incomplete) > 0 {
		return none, false, nil // no longer kept, or not whole: nothing to compare the delivery with
	}
	now, err := r.Message(state)
	if err != nil || len(now.Incomplete) > 0 {
		return none, false, nil
	}
	return engine.Checkpoint{Next: next, Message: now.Message, Entry: received.Message, Parent: entry.Parent, Finished: finished}, true, nil
}
