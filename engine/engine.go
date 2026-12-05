// Package engine executes a flow model. It knows only the processor
// interfaces, never concrete steps or the DSL the flow was defined in.
package engine

import (
	"context"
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
