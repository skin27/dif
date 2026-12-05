// Package engine executes a flow model. It knows only the processor
// interfaces, never concrete steps or the DSL the flow was defined in.
package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"sync"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

// Result is the outcome of a flow run.
type Result struct {
	Message  message.Message
	Trail    []string // "kind:id" of every step the message passed, in order
	Duration time.Duration
	Err      error            // the failure the error route handled; nil if no step failed
	Rollback *RollbackOutcome // non-nil when compensating rollback ran
}

// Headers the engine sets on a message it sends along the error route.
const (
	ErrorMessage     = message.ErrorMessage
	ErrorStep        = message.ErrorStep
	ErrorClass       = message.ErrorClass
	ErrorStackTrace  = message.ErrorStackTrace
	ErrorBody        = message.ErrorBody
	ErrorContentType = message.ErrorContentType
)

// StepError is the failure of a step, with the message the step got.
type StepError struct {
	Step    string
	Message message.Message
	Err     error
	URI     string // the URI of the step, for an error handler to match
	// Attempts is how often the step was tried: 1, plus the redeliveries of
	// its error handler; 0 when unknown.
	Attempts int
	// Handler is the id of the error handler that took the failure; "" if
	// none did.
	Handler string
}

func (e *StepError) Error() string { return "step " + e.Step + ": " + e.Err.Error() }
func (e *StepError) Unwrap() error { return e.Err }

// Run passes msg, produced by the flow's source, along its links to the sinks.
// At a router the message follows the routes the router returns, each path to
// its end; see stepdef.RouterProcessor for which message comes out.
//
// Processing stops at the first step that fails or when ctx is done. With an
// error handler (the first of the flow's handlers that matches the failure,
// else its default one), a failing step is first tried again; if it keeps
// failing, the message as the step got it, with the ErrorMessage and ErrorStep
// headers, goes along the error route. The message has then not failed: its
// outcome is the error route's, and Result.Err says what was handled. A handler
// that is Unhandled still fails the message after its route: Run returns the
// route's Result and the original error.
//
// The message itself records where it went: Run sets its OriginalBody and
// continues its Trail with the flow and source, and every step it enters
// becomes its Step and is added to its Trail. Unlike Result.Trail, which
// lists the steps of all branches, a message's Trail is its own path.
func Run(ctx context.Context, f *flowdef.Flow, msg message.Message) (*Result, error) {
	return execute(ctx, f, msg, nil)
}

// execute runs msg as Run does and replies to its sender: reply, if not nil,
// gets the outcome once. That is when the message is done, or earlier, when a
// step makes its exchange one-way (message.InOnly): then reply gets the
// message as it is at that point and the flow goes on. A return step (see
// stepdef.Return) chooses the reply: either at once, or fixed at that step
// and given when the message is done. A failure replaces a reply fixed before
// it, and so does the error route's outcome, unless the route returns its own.
func execute(ctx context.Context, f *flowdef.Flow, msg message.Message, reply func(message.Message, error)) (*Result, error) {
	return executeWith(ctx, f, msg, reply, nil, nil, nil)
}

// executeWith is execute with the step observer, the history recording and
// the tap of the execution; each may be nil.
func executeWith(ctx context.Context, f *flowdef.Flow, msg message.Message, reply func(message.Message, error), stepObs *stepObserver, hist *recording, tap *tapRef) (*Result, error) {
	if msg == nil {
		msg = message.Message{}
	}
	msg.EnsureIdentity()
	var replies *replyState
	if reply != nil {
		replies = &replyState{ctx: ctx, contract: f.Contract, reply: reply}
		ctx = stepdef.WithReturn(ctx, replies.returnReply)
		replies.ctx = ctx
	}
	r := newRun(ctx, f, f.Source.Kind+":"+f.Source.ID, replies, stepObs, hist, tap) // the source produced msg
	res, err := r.flow(r.ctx, f, msg)
	hist.settle(res, err) // before the sender gets the message
	if replies != nil {
		err = replies.deliverFinal(res, err)
	} else {
		err = checkOutput(ctx, f, res, err)
	}
	return res, err
}

// newRun returns the state of an execution of f whose trail starts with
// first. replies, stepObs, hist and tap may be nil.
func newRun(ctx context.Context, f *flowdef.Flow, first string, replies *replyState, stepObs *stepObserver, hist *recording, tap *tapRef) *run {
	dbg := DebuggerFrom(ctx)
	var debugMu *sync.Mutex
	if dbg != nil {
		debugMu = &sync.Mutex{}
	}
	r := &run{
		ctx:      ctx,
		flowID:   f.ID,
		rollback: f.Rollback,
		contract: f.Contract,
		trail:    []string{first},
		errh:     f.Error,
		matched:  f.Handlers,
		replies:  replies,
		stepObs:  stepObs,
		hist:     hist,
		tap:      tap,
		trace:    TraceFrom(ctx),
		debugger: dbg,
		debugMu:  debugMu,
	}
	if f.Rollback != RollbackModeManual {
		r.comp = &compStack{}
		r.ctx = stepdef.WithUndoRecorder(ctx, r.recordUndo)
	}
	return r
}

// checkOutput holds the outcome of an execution nobody waits for to the
// output contract of a request-reply flow: it returns err, or the breach of
// the contract.
func checkOutput(ctx context.Context, f *flowdef.Flow, res *Result, err error) error {
	if err == nil && res != nil && f.Contract != nil && f.Contract.ExchangePattern == message.InOut && f.Contract.ValidateOutput != nil {
		if verr := f.Contract.ValidateOutput(ctx, res.Message); verr != nil {
			return &flowdef.ContractError{Service: f.Contract.Name, Kind: "output", Reason: verr.Error()}
		}
	}
	return err
}

// flow passes msg from the source of f to the end of its flow.
func (r *run) flow(ctx context.Context, f *flowdef.Flow, msg message.Message) (*Result, error) {
	start := time.Now()
	wire := msg[message.WireHeaders] == true
	delete(msg, message.WireHeaders)
	delete(msg, message.ExchangePattern) // the pattern of an exchange in another flow
	delete(msg, message.Redelivery)      // of the delivery, not of the message
	msg.ClearVars()                      // flow-scoped variables never cross flow boundaries
	msg[message.OriginalBody] = msg[message.Body]
	if hasOriginalMessageHandler(f) {
		r.origBody = snapshotValue(msg[message.Body])
		r.origHeaders = snapshotUserHeaders(msg)
		r.hasOrig = true
	}
	if f.ID != "" {
		addTrail(msg, "flow:"+f.ID)
	}
	enter(msg, f.Source.Kind, f.Source.ID)
	if r.first != nil { // a replay that enters at the source
		r.hist.beginAt(f.Source, r.first.status, -1, r.first.note, msg)
	} else {
		r.hist.begin(f.Source, StatusReceived, msg)
		r.tap.left(f.Source, StatusReceived, msg, nil)
	}

	n, err := nextStep(f.Source)
	if err != nil {
		return nil, err
	}
	if f.Contract != nil && f.Contract.ValidateInput != nil {
		if verr := f.Contract.ValidateInput(ctx, msg, wire); verr != nil {
			entryErr := &StepError{
				Step:     f.Source.ID,
				Message:  msg,
				Err:      &flowdef.ContractError{Service: f.Contract.Name, Kind: "input", Reason: verr.Error()},
				URI:      f.Source.URI,
				Attempts: 1,
			}
			r.hist.step(f.Source, StatusFailed, nil, msg, false, false, 0, entryErr.Err, 1)
			r.tap.left(f.Source, StatusFailed, msg, entryErr.Err)
			handled, unhandled, herr := r.handle(ctx, entryErr)
			if herr != nil {
				return nil, herr
			}
			res := &Result{Message: handled, Trail: r.trail, Duration: time.Since(start), Err: entryErr}
			if unhandled {
				return res, entryErr
			}
			return res, nil
		}
	}
	if n != nil {
		if lerr := validateLink(ctx, f.Source, 0, msg); lerr != nil {
			entryErr := &StepError{
				Step:     f.Source.ID,
				Message:  msg,
				Err:      lerr,
				URI:      f.Source.URI,
				Attempts: 1,
			}
			r.hist.step(f.Source, StatusFailed, nil, msg, false, false, 0, lerr, 1)
			r.tap.left(f.Source, StatusFailed, msg, lerr)
			handled, unhandled, herr := r.handle(ctx, entryErr)
			if herr != nil {
				return nil, herr
			}
			res := &Result{Message: handled, Trail: r.trail, Duration: time.Since(start), Err: entryErr}
			if unhandled {
				return res, entryErr
			}
			return res, nil
		}
	}
	return r.finish(ctx, start, n, msg)
}

// finish passes msg through the path that starts at step n, and the error route
// handles a failure.
func (r *run) finish(ctx context.Context, start time.Time, n *flowdef.Node, msg message.Message) (*Result, error) {
	if n != nil {
		out, err := r.path(ctx, n, msg)
		if err != nil {
			handled, unhandled, herr := r.handle(ctx, err)
			if herr != nil {
				if rb := r.autoRollback(ctx, herr); rb != nil {
					return &Result{Trail: r.trail, Duration: time.Since(start), Err: herr, Rollback: rb}, herr
				}
				return nil, herr
			}
			res := &Result{Message: handled, Trail: r.trail, Duration: time.Since(start), Err: err}
			if unhandled {
				if rb := r.autoRollback(ctx, err); rb != nil {
					res.Trail = r.trail
					res.Rollback = rb
				}
				return res, err // the error route ran, but the message still fails
			}
			return res, nil
		}
		msg = out
	}
	return &Result{Message: msg, Trail: r.trail, Duration: time.Since(start)}, nil
}

// release runs msg, which the processor of step at passed on by itself (see
// stepdef.Releaser), from the step after it. Nobody waits for its reply.
func release(ctx context.Context, f *flowdef.Flow, at *flowdef.Node, msg message.Message) (*Result, error) {
	return releaseWith(ctx, f, at, msg, nil, nil, nil)
}

// releaseWith is release with the step observer, the history recording and
// the tap of the execution; each may be nil.
func releaseWith(ctx context.Context, f *flowdef.Flow, at *flowdef.Node, msg message.Message, stepObs *stepObserver, hist *recording, tap *tapRef) (*Result, error) {
	msg.EnsureIdentity()
	delete(msg, message.ExchangePattern) // the sender of the messages it comes from is not waiting for it
	r := newRun(ctx, f, at.Kind+":"+at.ID, nil, stepObs, hist, tap)
	if hasOriginalMessageHandler(f) {
		r.origBody = snapshotValue(msg[message.Body])
		r.origHeaders = snapshotUserHeaders(msg)
		r.hasOrig = true
	}
	hist.begin(at, StatusReleased, msg)
	tap.left(at, StatusReleased, msg, nil)
	res, err := r.released(r.ctx, at, msg)
	hist.settle(res, err)
	return res, err
}

// released passes msg, which step at released, through the steps after at.
func (r *run) released(ctx context.Context, at *flowdef.Node, msg message.Message) (*Result, error) {
	n, err := nextStep(at)
	if err != nil {
		return nil, err
	}
	return r.along(ctx, at, 0, n, msg, false)
}

// along passes msg, which left step via along its outbound link, through
// step n and the steps after it. n is nil when the path ends at via, and via
// is nil when no link leads to n: it starts an error route or an observer
// chain. The link is checked first; its failure is that of via. bare runs
// the path as one in an error route or an observer chain is run: a failure is
// the outcome, and no error handler takes it.
func (r *run) along(ctx context.Context, via *flowdef.Node, link int, n *flowdef.Node, msg message.Message, bare bool) (*Result, error) {
	start := time.Now()
	if n != nil && via != nil {
		if lerr := validateLink(ctx, via, link, msg); lerr != nil {
			linkErr := &StepError{
				Step:     via.ID,
				Message:  msg,
				Err:      lerr,
				URI:      via.URI,
				Attempts: 1,
			}
			r.hist.step(via, StatusFailed, nil, msg, false, r.detached, 0, lerr, 1)
			r.tap.left(via, StatusFailed, msg, lerr)
			if bare {
				return nil, linkErr
			}
			handled, unhandled, herr := r.handle(ctx, linkErr)
			if herr != nil {
				return nil, herr
			}
			res := &Result{Message: handled, Trail: r.trail, Duration: time.Since(start), Err: linkErr}
			if unhandled {
				return res, linkErr
			}
			return res, nil
		}
	}
	if !bare {
		return r.finish(ctx, start, n, msg)
	}
	if n != nil {
		out, err := r.path(ctx, n, msg)
		if err != nil {
			return nil, err
		}
		msg = out
	}
	return &Result{Message: msg, Trail: r.trail, Duration: time.Since(start)}, nil
}

// releasers returns the steps of f whose processors are stepdef.Releasers.
func releasers(f *flowdef.Flow) []*flowdef.Node {
	var found []*flowdef.Node
	walkNodes(f, func(n *flowdef.Node) {
		if _, ok := n.Processor.(stepdef.Releaser); ok {
			found = append(found, n)
		}
	})
	return found
}

// walkNodes calls visit once for every step of f: those reachable from the
// source through Next, After and OnError links and compensation routes, and
// those of the routes of its error handlers.
func walkNodes(f *flowdef.Flow, visit func(*flowdef.Node)) {
	seen := map[*flowdef.Node]bool{}
	var walk func(n *flowdef.Node)
	walk = func(n *flowdef.Node) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		visit(n)
		for _, next := range n.Next {
			walk(next)
		}
		for _, after := range n.After {
			walk(after)
		}
		for _, onErr := range n.OnError {
			walk(onErr)
		}
		if n.Compensate != nil {
			walk(n.Compensate.Route)
		}
	}
	walk(f.Source)
	for _, h := range f.ErrorHandlers() {
		walk(h.Route)
	}
}

// run is the state of one message execution (or one parallel branch).
type run struct {
	ctx          context.Context
	flowID       string
	rollback     string // "", "auto", or "manual"
	contract     *flowdef.Contract
	trail        []string
	trailBase    []string                // read-only prefix inherited by parallel/detached sub-runs when debugging
	errh         *flowdef.ErrorHandler   // the default error handler; nil if none
	matched      []*flowdef.ErrorHandler // handlers for particular failures, tried before errh
	replies      *replyState             // shared thread-safe reply coordinator; nil when nobody waits for a reply
	stepObs      *stepObserver           // step-level event observer; nil when nobody listens
	hist         *recording              // message history of the execution; nil when it is not recorded
	tap          *tapRef                 // receives what leaves the steps; nil when the flow has no tap
	full         bool                    // the next transition of this run is recorded whole: it starts a detached observer chain
	trace        *Trace                  // opt-in step-diff tracer; nil when not tracing
	debugger     Debugger                // opt-in step-through debugger; nil when not debugging
	debugMu      *sync.Mutex             // serializes debugger callbacks across parallel branches
	detached     bool                    // true inside detached wiretap, after or onError paths
	inCompensate bool                    // true while executing a compensation route
	comp         *compStack              // shared execution-local compensation stack; nil when rollback is manual
	pendingUndo  func(context.Context) error
	origBody     any            // entry body snapshot when a handler uses UseOriginalMessage
	origHeaders  map[string]any // entry user headers snapshot when a handler uses UseOriginalMessage
	hasOrig      bool
	first        *firstState // set: the execution starts with a replay or a resume, not with a received message
}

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

// returned is the reply a return step fixed.
type returned struct {
	msg message.Message
	err error
}

// replyState guards the sender's reply callback, fixed return reply, and
// output/error contract errors across concurrent router branches.
type replyState struct {
	mu          sync.Mutex
	ctx         context.Context
	contract    *flowdef.Contract
	contractErr error
	reply       func(message.Message, error)
	returned    *returned
}

// sendReply validates an InOut reply or explicit fault against the flow contract
// before handing it to the sender.
func (rs *replyState) sendReply(ctx context.Context, c *flowdef.Contract, send func(message.Message, error), out message.Message, replyErr error, explicitFault bool) {
	if c != nil && c.ExchangePattern == message.InOut {
		switch {
		case replyErr == nil:
			if c.ValidateOutput != nil {
				if out == nil {
					out = message.Message{}
				}
				if err := c.ValidateOutput(ctx, out); err != nil {
					cerr := &flowdef.ContractError{Service: c.Name, Kind: "output", Reason: err.Error()}
					rs.mu.Lock()
					rs.contractErr = cerr
					rs.mu.Unlock()
					send(nil, cerr)
					return
				}
			}
		case explicitFault:
			if c.ValidateError != nil {
				if out == nil {
					out = message.Message{}
				}
				if err := c.ValidateError(ctx, out); err != nil {
					cerr := &flowdef.ContractError{Service: c.Name, Kind: "error", Reason: err.Error()}
					rs.mu.Lock()
					rs.contractErr = cerr
					rs.mu.Unlock()
					send(nil, cerr)
					return
				}
			}
			replyErr = &flowdef.FaultError{
				Service:    c.Name,
				Reason:     replyErr.Error(),
				Message:    out.Copy(),
				Contracted: true,
			}
		}
	}
	send(out, replyErr)
}

// replyIfOneWay replies to the sender once the exchange of m is one-way: with
// the reply a return step fixed, else with m.
func (r *run) replyIfOneWay(m message.Message) {
	rs := r.replies
	if rs == nil || m[message.ExchangePattern] != message.InOnly {
		return
	}
	rs.mu.Lock()
	if rs.reply == nil {
		rs.mu.Unlock()
		return
	}
	send := rs.reply
	rs.reply = nil
	ret := rs.returned
	ctx := rs.ctx
	c := rs.contract
	rs.mu.Unlock()
	if ret != nil {
		rs.sendReply(ctx, c, send, ret.msg, ret.err, ret.err != nil)
	} else {
		rs.sendReply(ctx, c, send, m.Copy(), nil, false)
	}
}

// returnReply takes the reply of a return step (see stepdef.Return). The first
// one wins: it reports false when the sender has a reply, or will have one.
func (rs *replyState) returnReply(m message.Message, err error, detach bool) bool {
	if rs == nil {
		return false
	}
	rs.mu.Lock()
	if rs.reply == nil || rs.returned != nil {
		rs.mu.Unlock()
		return false
	}
	if !detach {
		rs.returned = &returned{m, err}
		rs.mu.Unlock()
		return true
	}
	send := rs.reply
	rs.reply = nil
	ctx := rs.ctx
	c := rs.contract
	rs.mu.Unlock()
	rs.sendReply(ctx, c, send, m, err, err != nil)
	return true
}

func (rs *replyState) clearReturned() {
	if rs == nil {
		return
	}
	rs.mu.Lock()
	rs.returned = nil
	rs.mu.Unlock()
}

func (rs *replyState) deliverFinal(res *Result, err error) error {
	rs.mu.Lock()
	if rs.reply != nil {
		var out message.Message
		if res != nil {
			out = res.Message
		}
		replyErr := err
		explicitFault := false
		if rs.returned != nil && err == nil && res != nil {
			out, replyErr, explicitFault = rs.returned.msg, rs.returned.err, rs.returned.err != nil
		}
		send := rs.reply
		rs.reply = nil
		ctx := rs.ctx
		c := rs.contract
		rs.mu.Unlock()
		rs.sendReply(ctx, c, send, out, replyErr, explicitFault)
		rs.mu.Lock()
	}
	cerr := rs.contractErr
	rs.mu.Unlock()
	if err == nil && cerr != nil {
		return cerr
	}
	return err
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

func elapsedSince(timed bool, start time.Time) time.Duration {
	if !timed {
		return 0
	}
	return time.Since(start)
}

// runDetached runs a detached observer chain (after or onError) on a copy of
// the message. Failures are logged and never affect the main message or reply.
func (r *run) runDetached(ctx context.Context, owner *flowdef.Node, hook string, target *flowdef.Node, msg message.Message) {
	var trailBase []string
	if r.debugger != nil {
		trailBase = r.currentTrail()
	}
	sub := &run{
		ctx:       ctx,
		flowID:    r.flowID,
		trailBase: trailBase,
		trace:     r.trace,
		debugger:  r.debugger,
		debugMu:   r.debugMu,
		detached:  true,
		hist:      r.hist,
		tap:       r.tap,
		full:      r.hist != nil, // msg is a copy with headers of its own: its first transition is whole
	}
	_, err := sub.path(ctx, target, msg)
	r.trail = append(r.trail, sub.trail...)
	if err != nil {
		stepdef.Logger(ctx).Warn("observer failed", append([]any{stepdef.LogStep, owner.ID, "hook", hook, "observer", target.ID, stepdef.ErrorAttr(err)}, stepdef.MessageAttrs(msg)...)...)
	}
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

// route runs the routes of router n, which msg entered, and returns the
// message that comes out of the last route that is not detached (msg if
// none). A router that is a stepdef.Gatherer gets the routes' outcomes and
// returns the routes to run next.
func (r *run) route(ctx context.Context, n *flowdef.Node, msg message.Message, routes []stepdef.Route, timed bool, start time.Time) (message.Message, error) {
	g, gathers := n.Processor.(stepdef.Gatherer)
	var out message.Message
	var outcomes []stepdef.Outcome
	var err error
	if r.hist != nil { // all routes first: a route may get msg itself and change it
		r.hist.routes(n, msg, routes, false, r.detached)
	}
	r.tap.routed(n, routes)
	if pr, ok := n.Processor.(stepdef.ParallelRouter); ok {
		if policy := pr.ParallelPolicy(); policy.Parallel {
			out, outcomes, err = r.runRoutesParallel(ctx, n, msg, routes, gathers, policy)
		} else {
			out, outcomes, err = r.runRoutes(ctx, n, msg, routes, gathers)
		}
	} else {
		out, outcomes, err = r.runRoutes(ctx, n, msg, routes, gathers)
	}
	if err != nil || !gathers {
		if err != nil && gathers {
			if cleanup, ok := n.Processor.(stepdef.GatherAborter); ok {
				err = errors.Join(err, cleanup.AbortGather(msg))
			}
		}
		return out, err
	}
	gbase := r.hist.image(msg) // Gather changes msg outside any step
	next, err := g.Gather(ctx, msg, outcomes)
	if err != nil {
		if errors.As(err, new(*StepError)) { // a route's failure: keep its step and message
			return nil, err
		}
		elapsed := elapsedSince(timed, start)
		if r.trace != nil {
			r.recordTrace(n, elapsed, snapshotValue(msg[message.Body]), snapshotUserHeaders(msg), snapshotVars(msg), msg, err)
		}
		return r.failStep(ctx, n, msg, gbase, err, elapsed, 1)
	}
	if r.hist != nil {
		r.hist.gathered(n, gbase, msg, outcomes)
		r.hist.routes(n, msg, next, false, r.detached)
	}
	r.tap.routed(n, next)
	out, _, err = r.runRoutes(ctx, n, msg, next, false)
	return out, err
}

// loop runs the rounds of Looper n, which msg entered, and returns the message
// that comes out of the last one.
//
// before is the image of msg from before it entered n, for the history (nil
// when it is not recorded). A looper has no transition of its own until it is
// done: each round is recorded as the routes it takes.
func (r *run) loop(ctx context.Context, n *flowdef.Node, msg message.Message, l stepdef.Looper, timed bool, start time.Time, beforeBody any, beforeHeaders, beforeVars map[string]any, before message.Message) (message.Message, error) {
	prev := msg
	for round := 0; ; round++ {
		base := before
		if round > 0 {
			base = r.hist.image(prev) // Round changes prev outside any step
		}
		var routes []stepdef.Route
		var last bool
		tries, err := r.retry(ctx, n, msg, func() (err error) {
			routes, last, err = l.Round(ctx, msg, prev, round)
			return err
		})
		if err != nil {
			elapsed := elapsedSince(timed, start)
			r.recordTrace(n, elapsed, beforeBody, beforeHeaders, beforeVars, prev, err)
			return r.failStep(ctx, n, prev, base, err, elapsed, tries)
		}
		if r.hist != nil {
			r.hist.routes(n, base, routes, r.takeFull(), r.detached)
		}
		r.tap.routed(n, routes)
		if prev, _, err = r.runRoutes(ctx, n, prev, routes, false); err != nil {
			return nil, err
		}
		if last {
			elapsed := elapsedSince(timed, start)
			r.recordTrace(n, elapsed, beforeBody, beforeHeaders, beforeVars, prev, nil)
			if r.stepObs != nil {
				r.stepObs.completed(n.ID, n.URI, elapsed)
			}
			if r.hist != nil {
				r.hist.step(n, StatusCompleted, nil, prev, false, r.detached, elapsed, nil, 1)
			}
			r.pushCompensation(n, prev)
			r.tap.completed(n, prev)
			return prev, nil
		}
	}
}

// runRoutes runs routes one after another. With gather it collects their
// outcomes instead of stopping at the first error; otherwise it returns the
// message of the last route that is not detached (msg if none).
func (r *run) runRoutes(ctx context.Context, n *flowdef.Node, msg message.Message, routes []stepdef.Route, gather bool) (message.Message, []stepdef.Outcome, error) {
	out := msg
	var outcomes []stepdef.Outcome
	for _, rt := range routes {
		if rt.Next < 0 || rt.Next >= len(n.Next) {
			return nil, nil, fmt.Errorf("step %s: route to link %d, but the step has %d", n.ID, rt.Next, len(n.Next))
		}
		if rt.Message == nil {
			return nil, nil, fmt.Errorf("step %s: route to link %d has no message", n.ID, rt.Next)
		}
		prevDetached := r.detached
		if rt.Detached {
			r.detached = true
		}
		var res message.Message
		var err error
		if lerr := validateLink(ctx, n, rt.Next, rt.Message); lerr != nil {
			err = &StepError{Step: n.ID, Message: rt.Message, Err: lerr, URI: n.URI, Attempts: 1}
			r.hist.step(n, StatusFailed, nil, rt.Message, false, r.detached, 0, lerr, 1)
			r.tap.left(n, StatusFailed, rt.Message, lerr)
		} else {
			res, err = r.path(ctx, n.Next[rt.Next], rt.Message)
		}
		r.detached = prevDetached
		switch {
		case rt.Detached:
			if err != nil {
				stepdef.Logger(ctx).Warn("detached route failed", append([]any{stepdef.LogStep, n.ID, "link", rt.Next, stepdef.ErrorAttr(err)}, stepdef.MessageAttrs(rt.Message)...)...)
			}
		case gather:
			if err != nil && (ctx.Err() != nil || errors.Is(err, ErrDebugAborted)) {
				return nil, nil, err // a forced stop or debug abort is not an outcome
			}
			outcomes = append(outcomes, stepdef.Outcome{Message: res, Err: err})
		case err != nil:
			return nil, nil, err
		default:
			out = res
		}
	}
	return out, outcomes, nil
}

// runRoutesParallel executes non-AfterParallel routes concurrently under
// policy, joins all launched goroutines before returning, merges trails and
// outcomes in deterministic route index order, and then runs any trailing
// AfterParallel routes sequentially.
func (r *run) runRoutesParallel(ctx context.Context, n *flowdef.Node, msg message.Message, routes []stepdef.Route, gather bool, policy stepdef.ParallelPolicy) (message.Message, []stepdef.Outcome, error) {
	for _, rt := range routes {
		if rt.Next < 0 || rt.Next >= len(n.Next) {
			return nil, nil, fmt.Errorf("step %s: route to link %d, but the step has %d", n.ID, rt.Next, len(n.Next))
		}
		if rt.Message == nil {
			return nil, nil, fmt.Errorf("step %s: route to link %d has no message", n.ID, rt.Next)
		}
	}

	var parallel, after []stepdef.Route
	for _, rt := range routes {
		if rt.AfterParallel {
			after = append(after, rt)
		} else {
			parallel = append(parallel, rt)
		}
	}
	if len(parallel) == 0 {
		return r.runRoutes(ctx, n, msg, after, gather)
	}
	if len(parallel) == 1 && policy.BranchTimeout <= 0 {
		out, outcomes, err := r.runRoutes(ctx, n, msg, parallel, gather)
		if err != nil || len(after) == 0 {
			return out, outcomes, err
		}
		afterOut, afterOutcomes, err := r.runRoutes(ctx, n, out, after, gather)
		if err != nil {
			return nil, nil, err
		}
		return afterOut, append(outcomes, afterOutcomes...), nil
	}

	limit := policy.MaxConcurrency
	if limit <= 0 {
		limit = max(2, runtime.GOMAXPROCS(0)*2)
	}
	if limit > len(parallel) {
		limit = len(parallel)
	}
	sem := make(chan struct{}, limit)

	groupCtx, groupCancel := context.WithCancel(ctx)
	defer groupCancel()

	type branchResult struct {
		out                message.Message
		err                error
		trail              []string
		cancelledBySibling bool
	}
	results := make([]branchResult, len(parallel))

	var (
		failFastMu    sync.Mutex
		failFastFired bool
		failFastErr   error
		wg            sync.WaitGroup
	)

	var baseTrail []string
	if r.debugger != nil {
		baseTrail = r.currentTrail()
	}

	for i, rt := range parallel {
		if (policy.FailFast || r.debugger != nil) && groupCtx.Err() != nil {
			results[i] = branchResult{err: groupCtx.Err(), cancelledBySibling: ctx.Err() == nil}
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-groupCtx.Done():
			results[i] = branchResult{err: groupCtx.Err(), cancelledBySibling: ctx.Err() == nil}
			continue
		}
		wg.Add(1)
		go func(idx int, route stepdef.Route) {
			defer wg.Done()
			defer func() { <-sem }()

			branchCtx := groupCtx
			var branchCancel context.CancelFunc
			if policy.BranchTimeout > 0 {
				branchCtx, branchCancel = context.WithTimeout(groupCtx, policy.BranchTimeout)
				defer branchCancel()
			}
			sub := &run{
				ctx:          branchCtx,
				flowID:       r.flowID,
				rollback:     r.rollback,
				contract:     r.contract,
				trailBase:    baseTrail,
				errh:         r.errh,
				matched:      r.matched,
				replies:      r.replies,
				stepObs:      r.stepObs,
				hist:         r.hist,
				tap:          r.tap,
				trace:        r.trace,
				debugger:     r.debugger,
				debugMu:      r.debugMu,
				detached:     r.detached || route.Detached,
				inCompensate: r.inCompensate,
				comp:         r.comp,
			}
			if sub.comp != nil && !sub.detached && !sub.inCompensate {
				branchCtx = stepdef.WithUndoRecorder(branchCtx, sub.recordUndo)
				sub.ctx = branchCtx
			}
			var out message.Message
			var err error
			if lerr := validateLink(branchCtx, n, route.Next, route.Message); lerr != nil {
				err = &StepError{Step: n.ID, Message: route.Message, Err: lerr, URI: n.URI, Attempts: 1}
				sub.hist.step(n, StatusFailed, nil, route.Message, false, sub.detached, 0, lerr, 1)
				sub.tap.left(n, StatusFailed, route.Message, lerr)
			} else {
				out, err = sub.path(branchCtx, n.Next[route.Next], route.Message)
			}
			res := branchResult{out: out, err: err, trail: sub.trail}
			if errors.Is(err, ErrDebugAborted) {
				failFastMu.Lock()
				if !failFastFired {
					failFastFired = true
					failFastErr = err
				}
				failFastMu.Unlock()
				groupCancel()
				results[idx] = res
				return
			}
			if err != nil && !route.Detached && policy.FailFast {
				siblingCanceled := ctx.Err() == nil && groupCtx.Err() != nil &&
					!errors.Is(branchCtx.Err(), context.DeadlineExceeded) &&
					errors.Is(err, context.Canceled)
				failFastMu.Lock()
				if siblingCanceled && failFastFired {
					res.cancelledBySibling = true
					failFastMu.Unlock()
					results[idx] = res
					return
				}
				if !failFastFired {
					failFastFired = true
					failFastErr = err
				}
				failFastMu.Unlock()
				groupCancel()
			}
			results[idx] = res
		}(i, rt)
	}
	wg.Wait()

	for _, res := range results {
		r.trail = append(r.trail, res.trail...)
	}

	out := msg
	var outcomes []stepdef.Outcome
	var firstErr error
	for i, rt := range parallel {
		res := results[i]
		if errors.Is(res.err, ErrDebugAborted) {
			return nil, nil, res.err
		}
		switch {
		case rt.Detached:
			if res.err != nil {
				stepdef.Logger(ctx).Warn("detached route failed", append([]any{stepdef.LogStep, n.ID, "link", rt.Next, stepdef.ErrorAttr(res.err)}, stepdef.MessageAttrs(rt.Message)...)...)
			}
		case gather:
			if res.err != nil && ctx.Err() != nil {
				return nil, nil, res.err // a forced stop is not an outcome
			}
			if res.err != nil && !res.cancelledBySibling && firstErr == nil {
				firstErr = res.err
			}
			outcomes = append(outcomes, stepdef.Outcome{Message: res.out, Err: res.err})
		case res.err != nil:
			if !res.cancelledBySibling && firstErr == nil {
				firstErr = res.err
			}
		default:
			out = res.out
		}
	}

	if !gather {
		if firstErr != nil {
			return nil, nil, firstErr
		}
		if failFastErr != nil {
			return nil, nil, failFastErr
		}
	} else if policy.FailFast && len(parallel) > 1 {
		if firstErr != nil {
			return nil, nil, firstErr
		}
		if failFastErr != nil {
			return nil, nil, failFastErr
		}
	}

	if len(after) > 0 {
		afterOut, afterOutcomes, err := r.runRoutes(ctx, n, out, after, gather)
		if err != nil {
			return nil, nil, err
		}
		out = afterOut
		outcomes = append(outcomes, afterOutcomes...)
	}
	return out, outcomes, nil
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
