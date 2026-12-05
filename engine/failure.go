// Failing steps: error handlers, error routes and redelivery.

package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

func hasOriginalMessageHandler(f *flowdef.Flow) bool {
	if f == nil {
		return false
	}
	if f.Error != nil && f.Error.UseOriginalMessage {
		return true
	}
	for _, h := range f.Handlers {
		if h != nil && h.UseOriginalMessage {
			return true
		}
	}
	return false
}

// handlerFor returns the error handler for a failure: the first handler with a
// match that takes it, else the default one; nil if the flow has none.
func (r *run) handlerFor(step, uri string, err error) *flowdef.ErrorHandler {
	if len(r.matched) > 0 {
		f := flowdef.Failure{Step: step, URI: uri, Class: errorClass(err), Message: err.Error()}
		for _, h := range r.matched {
			if h.Match == nil || h.Match(f) {
				return h
			}
		}
	}
	return r.errh
}

// handle sends the message of the failed step along the error route of the
// handler for the failure and returns its outcome, or err when there is no
// error route to take. unhandled tells that the handler wants the message to
// fail anyway.
func (r *run) handle(ctx context.Context, err error) (out message.Message, unhandled bool, herr error) {
	var se *StepError
	if ctx.Err() != nil || !errors.As(err, &se) {
		return nil, false, err
	}
	h := r.handlerFor(se.Step, se.URI, se.Err)
	if h != nil {
		se.Handler = h.ID
	}
	if h == nil || h.Route == nil {
		return nil, false, err
	}
	r.replies.clearReturned() // the failure replaces a reply fixed before it; the error route may return its own
	m := se.Message
	before := r.hist.image(m)
	if h.UseOriginalMessage && r.hasOrig {
		restored := message.Message{}
		for k, v := range m {
			if message.IsMetadata(k) {
				if k == message.Vars {
					if vars, ok := v.(map[string]any); ok && vars != nil {
						restored[k] = maps.Clone(vars)
						continue
					}
				}
				restored[k] = v
			}
		}
		restored[message.Body] = snapshotValue(r.origBody)
		for k, v := range r.origHeaders {
			restored[k] = snapshotValue(v)
		}
		m = restored
	}
	m[ErrorMessage], m[ErrorStep] = se.Err.Error(), se.Step
	m[ErrorClass], m[ErrorStackTrace] = errorClass(se.Err), err.Error()
	var fe *flowdef.FaultError
	if errors.As(se.Err, &fe) && fe.Message != nil {
		m[ErrorBody] = fe.Message[message.Body]
		if ct, ok := fe.Message[message.ContentType].(string); ok && ct != "" {
			m[ErrorContentType] = ct
		} else {
			delete(m, ErrorContentType)
		}
	} else {
		delete(m, ErrorBody)
		delete(m, ErrorContentType)
	}
	r.trail = append(r.trail, "error:"+h.ID)
	addTrail(m, "error:"+h.ID)
	r.hist.caught(h, before, m)
	out, routeErr := r.path(ctx, h.Route, m)
	if routeErr != nil {
		return nil, false, fmt.Errorf("%w; error route: %w", err, routeErr)
	}
	return out, h.Unhandled, nil
}

// redeliveryDelay is the wait before redelivery number i (from 1) of h: its
// delay, multiplied by Backoff for each earlier one, and at most MaxDelay.
func redeliveryDelay(h *flowdef.ErrorHandler, i int) time.Duration {
	d := h.RedeliveryDelay
	for k := 1; k < i && h.Backoff > 1; k++ {
		next := float64(d) * h.Backoff
		if next >= float64(1<<62) { // beyond what a Duration holds
			d = 1 << 62
			break
		}
		d = time.Duration(next)
		if h.MaxDelay > 0 && d >= h.MaxDelay {
			break
		}
	}
	if h.MaxDelay > 0 && d > h.MaxDelay {
		d = h.MaxDelay
	}
	return d
}

// errorClass is the type of the error at the bottom of the chain of errors
// that err wraps, such as *fs.PathError.
func errorClass(err error) string {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return fmt.Sprintf("%T", err)
		}
		err = next
	}
}

// failStep records a step failure after attempts tries: notifies any attached
// debugger before handing off to an error route, emits step.failed if observed,
// invokes any detached OnError observer chains with error and timing metadata,
// and returns the StepError for flow-level error handling. before is the image
// of msg from before the step, for the history; nil when it is not recorded.
func (r *run) failStep(ctx context.Context, n *flowdef.Node, msg, before message.Message, err error, elapsed time.Duration, attempts int) (message.Message, error) {
	if r.debugger != nil && ctx.Err() == nil {
		act := r.debugOnStepError(ctx, n, msg, err, attempts)
		if act.Kind == DebugAbort {
			return nil, fmt.Errorf("step %s: %w", n.ID, debugAbortError{})
		}
		if act.Message != nil {
			msg = act.Message
		}
	}
	se := &StepError{Step: n.ID, Message: msg, Err: err, URI: n.URI, Attempts: attempts}
	if r.stepObs != nil {
		r.stepObs.failed(n.ID, n.URI, elapsed, se)
	}
	if r.hist != nil { // before the observers: their copies continue from the failed state
		r.hist.step(n, StatusFailed, before, msg, r.takeFull(), r.detached, elapsed, err, attempts)
	}
	r.tap.left(n, StatusFailed, msg, err) // beside the history, so that the two tell the same
	if len(n.OnError) > 0 && ctx.Err() == nil {
		for _, obs := range n.OnError {
			c := msg.Copy()
			c[ErrorMessage] = err.Error()
			c[ErrorStep] = n.ID
			c[ErrorClass] = errorClass(err)
			c[ErrorStackTrace] = se.Error()
			c[message.StepTarget] = n.ID
			c[message.StepDuration] = elapsed.Milliseconds()
			r.runDetached(ctx, n, "onError", obs, c)
		}
	}
	return nil, se
}

// retry calls do, and while it fails calls it again, as often as the error
// handler for the failure allows redeliveries, after its delay. The handler is
// chosen again after every failure. It stops when ctx is done, and at a
// permanent failure (stepdef.IsPermanent), which no redelivery can cure. It
// returns how often it called do. msg, the message do runs with, identifies
// it in the log.
func (r *run) retry(ctx context.Context, n *flowdef.Node, msg message.Message, do func() error) (int, error) {
	r.pendingUndo = nil
	err := do()
	if err == nil || (r.errh == nil && len(r.matched) == 0) {
		if err != nil {
			r.pendingUndo = nil
		}
		return 1, err
	}
	tries := 1
	for i := 1; err != nil && ctx.Err() == nil; i++ {
		h := r.handlerFor(n.ID, n.URI, err)
		if h == nil || i > h.Redeliveries {
			break
		}
		if stepdef.IsPermanent(err) { // the same message fails the same way: the error route takes it now
			stepdef.Logger(ctx).Warn("failed permanently, not redelivered", append([]any{stepdef.LogStep, n.ID, stepdef.ErrorAttr(err)}, stepdef.MessageAttrs(msg)...)...)
			break
		}
		delay := redeliveryDelay(h, i)
		stepdef.Logger(ctx).Warn("step failed, redelivering", append([]any{stepdef.LogStep, n.ID, "redelivery", i, "redeliveries", h.Redeliveries, stepdef.Millis("delay_ms", delay), stepdef.ErrorAttr(err)}, stepdef.MessageAttrs(msg)...)...)
		t := time.NewTimer(delay)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			r.pendingUndo = nil
			return tries, err
		}
		r.pendingUndo = nil
		err = do()
		tries++
	}
	if err != nil {
		r.pendingUndo = nil
	}
	return tries, err
}
