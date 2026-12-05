// Passing a message along a path of steps, and what each step on it needs.

package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

func elapsedSince(timed bool, start time.Time) time.Duration {
	if !timed {
		return 0
	}
	return time.Since(start)
}

func (r *run) currentTrail() []string {
	if len(r.trailBase) == 0 {
		return slices.Clone(r.trail)
	}
	out := make([]string, 0, len(r.trailBase)+len(r.trail))
	out = append(out, r.trailBase...)
	out = append(out, r.trail...)
	return out
}

func (r *run) debugBeforeStep(ctx context.Context, n *flowdef.Node, msg message.Message) DebugAction {
	r.debugMu.Lock()
	defer r.debugMu.Unlock()
	snap, _ := snapshotValue(msg).(message.Message)
	return r.debugger.BeforeStep(ctx, StepEvent{
		FlowID:   r.flowID,
		StepID:   n.ID,
		Kind:     n.Kind,
		URI:      n.URI,
		Message:  snap,
		Trail:    r.currentTrail(),
		Detached: r.detached,
	})
}

func (r *run) debugOnStepError(ctx context.Context, n *flowdef.Node, msg message.Message, err error, attempts int) DebugAction {
	r.debugMu.Lock()
	defer r.debugMu.Unlock()
	snap, _ := snapshotValue(msg).(message.Message)
	return r.debugger.OnStepError(ctx, StepErrorEvent{
		FlowID:   r.flowID,
		StepID:   n.ID,
		Kind:     n.Kind,
		URI:      n.URI,
		Err:      err,
		Attempts: attempts,
		Message:  snap,
	})
}

func (r *run) recordTrace(n *flowdef.Node, elapsed time.Duration, beforeBody any, beforeHeaders, beforeVars map[string]any, afterMsg message.Message, stepErr error) {
	if r.trace == nil {
		return
	}
	var afterBody any
	var afterHeaders map[string]any
	var afterVars map[string]any
	if afterMsg != nil {
		afterBody = snapshotValue(afterMsg[message.Body])
		afterHeaders = snapshotUserHeaders(afterMsg)
		afterVars = snapshotVars(afterMsg)
	}
	added, changed, removed := diffHeaders(beforeHeaders, afterHeaders)
	varsAdded, varsChanged, varsRemoved := diffHeaders(beforeVars, afterVars)
	errText := ""
	if stepErr != nil {
		errText = stepErr.Error()
	}
	r.trace.record(StepTrace{
		StepID:         n.ID,
		Kind:           n.Kind,
		URI:            n.URI,
		DurationMs:     elapsed.Milliseconds(),
		BodyBefore:     beforeBody,
		BodyAfter:      afterBody,
		HeadersAdded:   added,
		HeadersChanged: changed,
		HeadersRemoved: removed,
		VarsAdded:      varsAdded,
		VarsChanged:    varsChanged,
		VarsRemoved:    varsRemoved,
		Error:          errText,
		Detached:       r.detached,
	})
}

// path passes msg through step n and the steps after it, to the end of the
// path, and returns the message that comes out.
func (r *run) path(ctx context.Context, n *flowdef.Node, msg message.Message) (message.Message, error) {
	var block string         // the block of the step of this path that runs: a step made of steps
	var blockStart time.Time // when the first step of that block started
	for n != nil {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("step %s: %w", n.ID, err)
		}
		if r.debugger != nil {
			act := r.debugBeforeStep(ctx, n, msg)
			if act.Kind == DebugAbort {
				return nil, fmt.Errorf("step %s: %w", n.ID, debugAbortError{})
			}
			if act.Message != nil {
				msg = act.Message
			}
		}
		before := r.hist.image(msg) // before enter: the trail entry is part of what the step changed
		enter(msg, n.Kind, n.ID)

		timed := n.Measure || len(n.OnError) > 0 || r.stepObs != nil || r.trace != nil || r.hist != nil
		var start time.Time
		if timed {
			start = time.Now()
		}
		if n.Block != block {
			if block = n.Block; block != "" {
				blockStart = time.Now()
			}
		}
		var beforeBody any
		var beforeHeaders map[string]any
		var beforeVars map[string]any
		if r.trace != nil {
			beforeBody = snapshotValue(msg[message.Body])
			beforeHeaders = snapshotUserHeaders(msg)
			beforeVars = snapshotVars(msg)
		}

		tries := 1
		switch p := n.Processor.(type) {
		case stepdef.ActionProcessor:
			var out message.Message
			var err error
			tries, err = r.retry(ctx, n, msg, func() (err error) {
				out, err = p.Process(ctx, msg)
				if err == nil && out == nil {
					err = errors.New("returned no message")
				}
				return err
			})
			if err != nil {
				elapsed := elapsedSince(timed, start)
				r.recordTrace(n, elapsed, beforeBody, beforeHeaders, beforeVars, msg, err)
				return r.failStep(ctx, n, msg, before, err, elapsed, tries)
			}
			msg = out
			r.replyIfOneWay(msg)
		case stepdef.SinkProcessor:
			var err error
			if tries, err = r.retry(ctx, n, msg, func() error { return p.Consume(ctx, msg) }); err != nil {
				elapsed := elapsedSince(timed, start)
				r.recordTrace(n, elapsed, beforeBody, beforeHeaders, beforeVars, msg, err)
				return r.failStep(ctx, n, msg, before, err, elapsed, tries)
			}
		case stepdef.Looper:
			r.trail = append(r.trail, n.Kind+":"+n.ID)
			return r.loop(ctx, n, msg, p, timed, start, beforeBody, beforeHeaders, beforeVars, before)
		case stepdef.RouterProcessor:
			var routes []stepdef.Route
			var err error
			tries, err = r.retry(ctx, n, msg, func() (err error) {
				routes, err = p.Route(ctx, msg)
				return err
			})
			if err != nil {
				elapsed := elapsedSince(timed, start)
				r.recordTrace(n, elapsed, beforeBody, beforeHeaders, beforeVars, msg, err)
				return r.failStep(ctx, n, msg, before, err, elapsed, tries)
			}
			elapsed := elapsedSince(timed, start)
			r.recordTrace(n, elapsed, beforeBody, beforeHeaders, beforeVars, msg, nil)
			if r.stepObs != nil {
				r.stepObs.completed(n.ID, n.URI, elapsed)
			}
			if r.hist != nil { // the router chose its routes; route records where the message goes
				r.hist.step(n, StatusCompleted, before, msg, r.takeFull(), r.detached, elapsed, nil, tries)
			}
			r.pushCompensation(n, msg)
			r.tap.completed(n, msg) // nothing for a router: routed tells where its messages go
			r.trail = append(r.trail, n.Kind+":"+n.ID)
			return r.route(ctx, n, msg, routes, timed, start)
		default:
			return nil, fmt.Errorf("step %s: %T is not an action, router or sink processor", n.ID, n.Processor)
		}

		next, err := nextStep(n)
		if err != nil {
			return nil, err
		}
		if next != nil {
			if lerr := validateLink(ctx, n, 0, msg); lerr != nil {
				elapsed := elapsedSince(timed, start)
				r.recordTrace(n, elapsed, beforeBody, beforeHeaders, beforeVars, msg, lerr)
				return r.failStep(ctx, n, msg, before, lerr, elapsed, 1)
			}
		}

		elapsed := elapsedSince(timed, start)
		if n.Measure {
			msg[message.StepDuration] = elapsed.Milliseconds()
			msg[message.StepTarget] = n.ID
			if n.Block != "" { // the last step of a block: the time and the id of the whole block
				msg[message.StepDuration] = time.Since(blockStart).Milliseconds()
				msg[message.StepTarget] = n.Block
			}
		}
		r.recordTrace(n, elapsed, beforeBody, beforeHeaders, beforeVars, msg, nil)
		if r.stepObs != nil {
			r.stepObs.completed(n.ID, n.URI, elapsed)
		}
		if r.hist != nil { // before the observers: their copies continue from this state
			r.hist.step(n, StatusCompleted, before, msg, r.takeFull(), r.detached, elapsed, nil, tries)
		}
		r.pushCompensation(n, msg)
		r.tap.completed(n, msg)
		r.trail = append(r.trail, n.Kind+":"+n.ID)
		if len(n.After) > 0 {
			for _, obs := range n.After {
				r.runDetached(ctx, n, "after", obs, msg.Copy())
			}
		}

		n = next
	}
	return msg, nil
}

// takeFull reports whether the next transition of this run is recorded whole,
// and makes that the last time.
func (r *run) takeFull() bool {
	full := r.full
	r.full = false
	return full
}

// enter records in the metadata of m that it entered step id of kind: the
// step becomes its Step and "kind:id" is added to its Trail.
func enter(m message.Message, kind, id string) {
	addTrail(m, kind+":"+id)
	m[message.Step] = id
}

// addTrail adds entry to the Trail of m.
func addTrail(m message.Message, entry string) {
	if t, _ := m[message.Trail].(string); t != "" {
		entry = t + " " + entry
	}
	m[message.Trail] = entry
}

// nextStep returns the step after n, or nil if n ends its path. Only a router may
// have more than one outbound link.
func nextStep(n *flowdef.Node) (*flowdef.Node, error) {
	switch len(n.Next) {
	case 0:
		return nil, nil
	case 1:
		return n.Next[0], nil
	}
	return nil, fmt.Errorf("step %s: only a router can have more than one outbound link", n.ID)
}

// validateLink runs the optional runtime format validator on outbound link idx
// of node n before the message enters n.Next[idx].
func validateLink(ctx context.Context, n *flowdef.Node, idx int, msg message.Message) error {
	if n == nil || idx < 0 || idx >= len(n.LinkValidators) {
		return nil
	}
	fn := n.LinkValidators[idx]
	if fn == nil {
		return nil
	}
	return fn(ctx, msg)
}
