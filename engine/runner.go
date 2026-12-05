package engine

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

// State is the lifecycle state of a flow.
type State string

const (
	Stopped State = "stopped"
	Started State = "started"
	Paused  State = "paused"
)

// Runner runs a flow as a long-running task. Once started, it processes
// messages one at a time, from its source or from Send, until it is stopped.
//
//	Stopped --Start--> Started --Pause--> Paused --Start|Resume--> Started
//	Started|Paused --Stop|ForceStop--> Stopped
//
// A runner has at most one run at a time: one goroutine executing messages,
// plus one for its source, if it has one.
type Runner struct {
	flow     *flowdef.Flow
	source   stepdef.SourceProcessor // nil when messages only arrive through Send
	onResult func(*Result, error)    // called for every message, success or failure
	inbox    chan envelope

	// Message counts over the runner's lifetime; a restart does not reset them,
	// ResetStats does (all but inFlight).
	completed, failed atomic.Int64
	inFlight          atomic.Int64
	durationNanos     atomic.Int64
	lastCompleted     atomic.Int64 // unix nanoseconds of the last completed message; 0: never
	lastFailed        atomic.Int64 // unix nanoseconds of the last failed message; 0: never
	maxNanos          atomic.Int64 // the longest a message took
	lastNanos         atomic.Int64 // what the most recent message took

	resultMu     sync.Mutex // serializes onResult callbacks across concurrent workers
	mu           sync.Mutex
	logger       *slog.Logger // the flow's logger for processors; nil for slog.Default()
	state        State
	ctx          context.Context // of the current run; done when stopping
	cancel       context.CancelFunc
	abort        context.CancelFunc // cancels the context messages run with; see ForceStop
	resume       chan struct{}      // non-nil while paused; closed on Resume
	done         chan struct{}      // closed when the run has ended
	since        time.Time          // when the current run started; zero when stopped
	err          error              // error returned by the source
	sourceCancel context.CancelFunc
	sourceDone   chan struct{}
	sourceFailed chan struct{}
	sourceErr    error
	sourceState  string
	accepting    bool

	observer atomic.Pointer[observerRef] // receives the flow's events; nil: none
	recorder atomic.Pointer[recorderRef] // records the transitions of its messages; nil: no history
	tap      atomic.Pointer[tapRef]      // receives what leaves its steps; nil: nobody can subscribe

	checkpointer atomic.Pointer[checkpointerRef] // knows how far a redelivered message got; nil: it starts again

	stopTimeout time.Duration // bounds the stop hooks of the processors when a run ends; see stopProcessors
	stopBy      time.Time     // the earliest deadline a StopContext gave the current run; zero: none
}

// NewRunner returns a Stopped runner for f. Messages come from the source
// node's SourceProcessor, if it has one, and from Send. onResult may be nil.
func NewRunner(f *flowdef.Flow, onResult func(*Result, error)) *Runner {
	src, _ := f.Source.Processor.(stepdef.SourceProcessor)
	return &Runner{flow: f, source: src, onResult: onResult, inbox: make(chan envelope), state: Stopped, stopTimeout: processorStopTimeout}
}

// envelope is a message waiting to be processed, with the source's reply callback (nil if none).
type envelope struct {
	msg      message.Message
	reply    func(message.Message, error)
	release  func()
	complete func(error) error
	from     *flowdef.Node        // set: msg enters the flow after this step, which released it; else at the source
	entry    *entry               // set: msg enters the flow there, as a replay; see Replay
	rollback *rollbackJob         // set: manual rollback execution; see Rollback
	done     func(*Result, error) // gets the outcome when the message is done; nil if nobody asked
}

// ID returns the flow's id.
func (r *Runner) ID() string { return r.flow.ID }

// Group returns the flow's integration group id/name, or "" if ungrouped.
func (r *Runner) Group() string { return r.flow.Integration }

// NewMessage returns a new message built from the flow's configured input
// message, or an empty message if there is none. Its metadata is always fresh.
func (r *Runner) NewMessage() message.Message {
	m := message.New(nil)
	delete(m, message.CorrelationID) // default after applying configured identity headers
	for k, v := range r.flow.Input {
		if !message.IsMetadata(k) {
			m[k] = v
		}
	}
	m.EnsureIdentity()
	return m
}

// Trace runs msg once through the flow with an opt-in step-diff Trace attached,
// bypassing the live source processor.
func (r *Runner) Trace(ctx context.Context, msg message.Message) (*Result, *Trace, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	ctx = r.withRunLogger(ctx)
	r.mu.Unlock()
	tr := TraceFrom(ctx)
	if tr == nil {
		tr = NewTrace()
		ctx = WithTrace(ctx, tr)
	}
	res, err := Run(ctx, r.flow, msg)
	return res, tr, err
}

// Debug runs msg once through the flow with an opt-in Debugger and step-diff
// Trace attached, bypassing the live source processor.
func (r *Runner) Debug(ctx context.Context, msg message.Message, dbg Debugger) (*Result, *Trace, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	ctx = r.withRunLogger(ctx)
	r.mu.Unlock()
	tr := TraceFrom(ctx)
	if tr == nil {
		tr = NewTrace()
		ctx = WithTrace(ctx, tr)
	}
	res, err := Run(WithDebugger(ctx, dbg), r.flow, msg)
	return res, tr, err
}

// Start runs the flow in the background until Stop is called.
// Starting a paused flow resumes it; its run continues. For a ReadySourceProcessor,
// Start waits until the source signals readiness or exits (see Wait for errors).
func (r *Runner) Start() error {
	return r.start(context.Background(), false)
}

// StartContext waits for source readiness or failure, bounded by ctx. Its
// cancellation stops startup, not accepted messages. Context values (including
// a shared WorkTracker) propagate to the source and processors for this run.
// Legacy Start retains its historical initialization-error behavior.
func (r *Runner) StartContext(ctx context.Context) error {
	return r.start(ctx, true)
}

func (r *Runner) start(wait context.Context, strict bool) error {
	if err := wait.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	switch r.state {
	case Paused:
		r.unpause()
		r.mu.Unlock()
		r.notify(Event{Type: stepdef.EventFlowResumed})
		return nil
	case Started:
		err := r.invalid("start")
		r.mu.Unlock()
		return err
	}

	ctx := r.withRunLogger(context.WithoutCancel(wait))
	// Stop cancels ctx: the source stops and no new message is taken. A message
	// the flow has taken runs with msgCtx, which only ForceStop cancels, so by
	// default it completes and is never lost halfway.
	ctx, cancel := context.WithCancel(ctx)
	sourceCtx, sourceCancel := context.WithCancel(ctx)
	msgCtx, abort := context.WithCancel(context.WithoutCancel(ctx))
	if strict {
		sourceCtx = stepdef.WithShutdownContext(sourceCtx, msgCtx)
	}
	done := make(chan struct{})
	r.state, r.ctx, r.cancel, r.abort, r.done, r.err, r.since = Started, ctx, cancel, abort, done, nil, time.Now()
	r.sourceCancel, r.sourceDone, r.sourceErr, r.sourceState, r.accepting = sourceCancel, make(chan struct{}), nil, "starting", true
	r.stopBy = time.Time{}
	r.sourceFailed = make(chan struct{})
	var failureOnce sync.Once
	sourceCtx = stepdef.WithSourceFailureReporter(sourceCtx, func(err error) {
		failureOnce.Do(func() {
			r.mu.Lock()
			r.sourceErr, r.sourceState = err, "failed"
			close(r.sourceFailed)
			r.mu.Unlock()
			r.notify(Event{Type: stepdef.EventSourceFailed, Err: err})
		})
	})
	var ready chan struct{}
	_, hasReady := r.source.(stepdef.ReadySourceProcessor)
	_, hasCompletion := r.source.(stepdef.CompletionSourceProcessor)
	if hasReady || hasCompletion {
		ready = make(chan struct{})
	}
	go r.loop(ctx, sourceCtx, msgCtx, done, ready)
	r.mu.Unlock()
	r.notify(Event{Type: stepdef.EventFlowStarted})
	if ready != nil {
		select {
		case <-ready:
		case <-wait.Done():
			r.Cancel()
			return wait.Err()
		}
	}
	if strict {
		if err := wait.Err(); err != nil {
			r.Cancel()
			return err
		}
		r.mu.Lock()
		err := r.sourceErr
		r.mu.Unlock()
		return err
	}
	return nil
}

// StopSource prevents new direct sends and stops the source while preserving
// accepted message processing. Internal consumers should be stopped last.
func (r *Runner) StopSource() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.accepting = false
	if r.sourceCancel != nil {
		r.sourceCancel()
	}
}

// Cancel requests immediate cancellation without waiting for cooperative code.
func (r *Runner) Cancel() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.accepting = false
	if r.abort != nil {
		r.abort()
	}
	if r.cancel != nil {
		r.cancel()
	}
}

func (r *Runner) SourceDone() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sourceDone
}

func (r *Runner) SourceFailed() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sourceFailed
}

func (r *Runner) SourceError() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sourceErr
}

// StopContext bounds the wait for graceful completion. On timeout it requests
// forced cancellation and returns even if a custom processor ignores it; the
// run then ends in the background once that processor returns. The stop hooks
// of the processors get ctx's deadline when it comes before their own bound.
func (r *Runner) StopContext(ctx context.Context) error {
	r.mu.Lock()
	if r.state == Stopped {
		r.mu.Unlock()
		return nil
	}
	if d, ok := ctx.Deadline(); ok && (r.stopBy.IsZero() || d.Before(r.stopBy)) {
		r.stopBy = d
	}
	r.accepting = false
	r.cancel()
	done := r.done
	r.mu.Unlock()
	select {
	case <-done:
		err := r.Wait()
		if errors.Is(err, context.Canceled) && r.Status().Source == "cancelled" {
			return nil
		}
		return err
	case <-ctx.Done():
		r.Cancel()
		return ctx.Err()
	}
}

// SetLogger sets the logger the flow and its processors log to, such as the
// log step; it applies from the next Start. Without one they use
// slog.Default(). Every record of a run has the attribute flow, the flow id.
func (r *Runner) SetLogger(l *slog.Logger) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.logger = l
}

// withRunLogger returns ctx with the logger of a run: the flow's logger (or,
// without one, the one ctx has, else slog.Default()) with the flow id, made
// once per run and not per message. r.mu is held.
func (r *Runner) withRunLogger(ctx context.Context) context.Context {
	l := r.logger
	if l == nil {
		l = stepdef.Logger(ctx)
	}
	return stepdef.WithLogger(ctx, l.With(stepdef.LogFlow, r.flow.ID))
}

// Pause stops the flow from taking new messages; a message in progress completes.
func (r *Runner) Pause() error {
	r.mu.Lock()
	if r.state != Started {
		defer r.mu.Unlock()
		return r.invalid("pause")
	}
	r.state, r.resume = Paused, make(chan struct{})
	r.mu.Unlock()
	r.notify(Event{Type: stepdef.EventFlowPaused})
	return nil
}

// Resume lets a paused flow take messages again.
func (r *Runner) Resume() error {
	r.mu.Lock()
	if r.state != Paused {
		defer r.mu.Unlock()
		return r.invalid("resume")
	}
	r.unpause()
	r.mu.Unlock()
	r.notify(Event{Type: stepdef.EventFlowResumed})
	return nil
}

// unpause opens the pause gate. r.mu must be held and the state Paused.
func (r *Runner) unpause() {
	close(r.resume)
	r.state, r.resume = Started, nil
}

// Stop ends the flow and waits until it has finished. A message the flow has
// already taken completes first.
func (r *Runner) Stop() error { return r.stop(false) }

// ForceStop ends the flow immediately: a message in progress is cancelled
// before its next step (and processors honouring the context stop at once),
// so it may be lost. It is reported as failed. ForceStop waits until the
// flow has finished.
func (r *Runner) ForceStop() error { return r.stop(true) }

func (r *Runner) stop(force bool) error {
	r.mu.Lock()
	if r.state == Stopped {
		defer r.mu.Unlock()
		return r.invalid("stop")
	}
	cancel, abort, done := r.cancel, r.abort, r.done
	r.mu.Unlock()

	if force {
		abort()
	}
	cancel()
	<-done
	return nil
}

// Send hands m to the running flow and returns once the flow has taken it:
// a one-way exchange. A paused or stopped flow does not accept messages.
func (r *Runner) Send(m message.Message) error {
	return r.send(context.Background(), envelope{msg: m})
}

// Request hands m to the running flow and waits for the reply: the message
// the flow ends with, or why it failed. A flow that makes the exchange
// one-way (message.InOnly) replies as soon as it does, with the message at
// that point. Waiting ends when ctx is done; the flow still processes m.
func (r *Runner) Request(ctx context.Context, m message.Message) (message.Message, error) {
	type outcome struct {
		m   message.Message
		err error
	}
	done := make(chan outcome, 1) // the flow never waits for a caller that gave up
	if err := r.send(ctx, envelope{msg: m, reply: func(out message.Message, err error) { done <- outcome{out, err} }}); err != nil {
		return nil, err
	}
	select {
	case o := <-done:
		return o.m, o.err
	case <-ctx.Done():
		return nil, fmt.Errorf("flow %s did not reply: %w", r.flow.ID, ctx.Err())
	}
}

// send hands e to the running flow, waiting until the flow takes it or ctx is done.
func (r *Runner) send(ctx context.Context, e envelope) error { return r.sendAs(ctx, e, "send") }

// sendAs is send for what its errors call action, such as "replay".
func (r *Runner) sendAs(ctx context.Context, e envelope, action string) error {
	r.mu.Lock()
	if r.state != Started || !r.accepting {
		defer r.mu.Unlock()
		return r.invalid(action)
	}
	runCtx := r.ctx
	r.mu.Unlock()
	e.release = stepdef.TrackWork(runCtx, false)

	select {
	case r.inbox <- e:
		return nil
	case <-runCtx.Done():
		e.release()
		return fmt.Errorf("cannot %s: flow is stopping", action)
	case <-ctx.Done():
		e.release()
		return fmt.Errorf("cannot %s: %w", action, ctx.Err())
	}
}

// State returns the current lifecycle state.
func (r *Runner) State() State {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

// Status returns the flow's id, group, state, the time its current run started and its message counts.
func (r *Runner) Status() FlowStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return FlowStatus{ID: r.flow.ID, Group: r.flow.Integration, State: r.state, Since: r.since, Completed: r.completed.Load(), Failed: r.failed.Load(), Source: r.sourceState, InFlight: r.inFlight.Load(), DurationNanos: r.durationNanos.Load(),
		LastCompleted: unixTime(r.lastCompleted.Load()), LastFailed: unixTime(r.lastFailed.Load()), MaxDurationNanos: r.maxNanos.Load(), LastDurationNanos: r.lastNanos.Load()}
}

// unixTime returns the time of unix nanoseconds n, or the zero time for 0.
func unixTime(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

// ResetStats sets the flow's message counts, durations and the times of its
// last completed and failed message to zero. It leaves the messages in flight
// and the lifecycle alone; a message that finishes afterwards counts again.
func (r *Runner) ResetStats() {
	r.completed.Store(0)
	r.failed.Store(0)
	r.durationNanos.Store(0)
	r.lastCompleted.Store(0)
	r.lastFailed.Store(0)
	r.maxNanos.Store(0)
	r.lastNanos.Store(0)
}

// Wait blocks until the flow is stopped and returns the source's error, if any.
func (r *Runner) Wait() error {
	r.mu.Lock()
	done := r.done
	r.mu.Unlock()
	if done != nil {
		<-done
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// loop processes messages until the run is stopped. The source runs beside it;
// a source that finishes does not end the flow.
func (r *Runner) loop(ctx, sourceCtx, msgCtx context.Context, done, ready chan struct{}) {
	srcErr := make(chan error, 1)
	finishSource := func(err error) {
		// Publish completion only after logging, so Stop/Wait also wait for the
		// final source log write and callers can safely inspect their log buffer.
		if err != nil {
			stepdef.Logger(ctx).Error("source stopped", stepdef.ErrorAttr(err))
		}
		if err != nil && sourceCtx.Err() == nil {
			stepdef.ReportSourceFailure(sourceCtx, err)
		}
		r.mu.Lock()
		if r.sourceErr == nil {
			r.sourceErr = err
		}
		switch {
		case r.sourceState == "failed": // preserve a failure reported before cleanup
		case sourceCtx.Err() != nil:
			r.sourceState = "cancelled"
		case err != nil:
			r.sourceState = "failed"
		default:
			r.sourceState = "completed"
		}
		close(r.sourceDone)
		r.mu.Unlock()
		srcErr <- err
	}
	if r.source == nil {
		finishSource(nil)
	} else {
		go func() {
			emit := func(m message.Message, reply func(message.Message, error)) error {
				return r.emit(sourceCtx, envelope{msg: m, reply: reply})
			}
			var err error
			_, readySource := r.source.(stepdef.ReadySourceProcessor)
			_, completionSource := r.source.(stepdef.CompletionSourceProcessor)
			if readySource || completionSource {
				var once sync.Once
				signal := func() {
					once.Do(func() {
						r.mu.Lock()
						if r.sourceErr == nil {
							r.sourceState = "ready"
						}
						r.mu.Unlock()
						close(ready)
					})
				}
				if src, ok := r.source.(stepdef.CompletionSourceProcessor); ok {
					err = src.RunDelivery(sourceCtx, func(m message.Message, reply func(message.Message, error), complete func(error) error) error {
						return r.emit(sourceCtx, envelope{msg: m, reply: reply, complete: complete})
					}, signal)
				} else {
					err = r.source.(stepdef.ReadySourceProcessor).RunReady(sourceCtx, emit, signal)
				}
				finishSource(err)
				once.Do(func() { close(ready) }) // failure must release Start after recording its outcome
			} else {
				r.mu.Lock()
				r.sourceState = "running"
				r.mu.Unlock()
				err = r.source.Run(sourceCtx, emit)
				finishSource(err)
			}
		}()
	}

	var releasing sync.WaitGroup
	for _, n := range releasers(r.flow) {
		releasing.Add(1)
		go func() {
			defer releasing.Done()
			send := func(m message.Message) error { return r.emit(ctx, envelope{msg: m, from: n}) }
			if err := n.Processor.(stepdef.Releaser).Release(ctx, send); err != nil && ctx.Err() == nil {
				stepdef.Logger(ctx).Error("step stopped releasing", stepdef.LogStep, n.ID, stepdef.ErrorAttr(err))
			}
		}()
	}

	var err error
	switch {
	case r.flow.Concurrency <= 1:
	seq:
		for {
			select {
			case e := <-r.inbox:
				r.inFlight.Add(1)
				r.processEnvelope(sourceCtx, msgCtx, e)
			case <-ctx.Done():
				break seq
			}
		}
		err = <-srcErr
		releasing.Wait()
	case r.flow.PartitionKey == nil:
		var wg sync.WaitGroup
		for range r.flow.Concurrency {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case e := <-r.inbox:
						r.inFlight.Add(1)
						r.processEnvelope(sourceCtx, msgCtx, e)
					case <-ctx.Done():
						return
					}
				}
			}()
		}
		<-ctx.Done()
		err = <-srcErr
		releasing.Wait()
		wg.Wait()
	default:
		lanes := make([]chan envelope, r.flow.Concurrency)
		var wg sync.WaitGroup
		for i := range lanes {
			ch := make(chan envelope, partitionLaneBuffer)
			lanes[i] = ch
			wg.Add(1)
			go func(ch <-chan envelope) {
				defer wg.Done()
				for e := range ch {
					if msgCtx.Err() != nil {
						r.failEnvelope(sourceCtx, e, fmt.Errorf("aborted by forced stop: %w", msgCtx.Err()))
						continue
					}
					r.processEnvelope(sourceCtx, msgCtx, e)
				}
			}(ch)
		}
	dispatch:
		for {
			select {
			case e := <-r.inbox:
				r.inFlight.Add(1)
				if e.msg == nil {
					e.msg = message.Message{}
				}
				key, kerr := r.flow.PartitionKey(msgCtx, e.msg)
				if kerr != nil {
					if msgCtx.Err() != nil {
						kerr = fmt.Errorf("aborted by forced stop: %w", kerr)
					} else {
						kerr = fmt.Errorf("partitionBy: %w", kerr)
					}
					r.failEnvelope(sourceCtx, e, kerr)
					continue
				}
				idx := partitionLane(key, len(lanes))
				select {
				case lanes[idx] <- e:
				case <-msgCtx.Done():
					r.failEnvelope(sourceCtx, e, fmt.Errorf("aborted by forced stop: %w", msgCtx.Err()))
				}
			case <-ctx.Done():
				break dispatch
			}
		}
		for _, ch := range lanes {
			close(ch)
		}
		err = <-srcErr
		releasing.Wait()
		wg.Wait()
	}

	// Nothing of the run uses the processors any more: let them release what
	// they keep between messages.
	r.mu.Lock()
	stopBy := r.stopBy
	r.mu.Unlock()
	r.stopProcessors(ctx, r.stopTimeout, stopBy)

	r.mu.Lock()
	r.state, r.err, r.resume, r.since = Stopped, err, nil, time.Time{}
	r.abort() // release msgCtx
	r.mu.Unlock()
	r.notify(Event{Type: stepdef.EventFlowStopped})
	close(done)
}

const partitionLaneBuffer = 64

func partitionLane(key string, lanes int) int {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return int(h.Sum64() % uint64(lanes))
}

func (r *Runner) processEnvelope(sourceCtx, msgCtx context.Context, e envelope) {
	started := time.Now()
	var res *Result
	var err error
	identity, observed := exchangeIdentity{}, false
	var stepObs *stepObserver
	if obs := r.observer.Load(); obs != nil {
		identity, observed = identityOf(e.msg) // before the steps change the message
		if observed {
			wantDone := obs.Wants(stepdef.EventStepCompleted)
			wantFail := obs.Wants(stepdef.EventStepFailed)
			if wantDone || wantFail {
				stepObs = &stepObserver{runner: r, identity: identity, wantDone: wantDone, wantFail: wantFail}
			}
		}
	}
	hist := newRecording(r.recorder.Load(), r.flow) // nil without a recorder
	tap := r.tap.Load()                             // nil without a tap
	switch {
	case e.rollback != nil:
		res, err = runRollback(msgCtx, r.flow, e.rollback, hist, tap)
	case e.entry != nil:
		res, err = runFrom(msgCtx, r.flow, e.entry, e.msg, stepObs, hist, tap)
	case e.from != nil:
		res, err = releaseWith(msgCtx, r.flow, e.from, e.msg, stepObs, hist, tap)
	default:
		var resumed bool
		if res, err, resumed = r.resumeDelivery(msgCtx, e, stepObs, hist, tap); !resumed {
			res, err = executeWith(msgCtx, r.flow, e.msg, e.reply, stepObs, hist, tap) // replies to the sender
		}
	}
	if err != nil && msgCtx.Err() != nil {
		err = fmt.Errorf("aborted by forced stop: %w", err)
	}
	r.finishEnvelope(sourceCtx, e, started, identity, observed, res, err, hist)
}

func (r *Runner) failEnvelope(sourceCtx context.Context, e envelope, err error) {
	started := time.Now()
	identity, observed := exchangeIdentity{}, false
	if obs := r.observer.Load(); obs != nil {
		identity, observed = identityOf(e.msg)
	}
	if e.reply != nil {
		e.reply(nil, err)
	}
	r.finishEnvelope(sourceCtx, e, started, identity, observed, nil, err, nil)
}

func (r *Runner) finishEnvelope(sourceCtx context.Context, e envelope, started time.Time, identity exchangeIdentity, observed bool, res *Result, err error, hist *recording) {
	if e.complete != nil {
		completionErr := e.complete(err)
		if completionErr != nil {
			stepdef.ReportSourceFailure(sourceCtx, completionErr)
		}
		err = errors.Join(err, completionErr)
	}
	hist.end(res, err, started) // after the source settled the delivery: the history is not part of that
	if err != nil {
		r.failed.Add(1)
		r.lastFailed.Store(time.Now().UnixNano())
	} else {
		r.completed.Add(1) // also when an error route handled it
		r.lastCompleted.Store(time.Now().UnixNano())
	}
	if r.onResult != nil {
		r.resultMu.Lock()
		r.onResult(res, err) // a failing message is reported; the flow keeps going
		r.resultMu.Unlock()
	}
	elapsed := time.Since(started)
	if observed {
		r.exchangeEvent(identity, elapsed, res, err)
	}
	d := elapsed.Nanoseconds()
	r.durationNanos.Add(d)
	r.lastNanos.Store(d)
	for m := r.maxNanos.Load(); d > m && !r.maxNanos.CompareAndSwap(m, d); m = r.maxNanos.Load() {
	}
	r.inFlight.Add(-1)
	if e.release != nil {
		e.release()
	}
	if e.done != nil {
		e.done(res, err) // last: who waits finds the flow as it is after the message
	}
	if e.rollback != nil && e.rollback.done != nil {
		var rb *RollbackOutcome
		if res != nil {
			rb = res.Rollback
		}
		e.rollback.done(rb, err)
	}
}

// emit hands a message from the source to the flow, waiting while the flow is paused.
func (r *Runner) emit(ctx context.Context, e envelope) error {
	if err := stepdef.AwaitActivation(ctx); err != nil {
		return err
	}
	r.mu.Lock()
	resume := r.resume
	r.mu.Unlock()

	if resume != nil {
		select {
		case <-resume:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	e.release = stepdef.TrackWork(ctx, false)
	select {
	case r.inbox <- e:
		return nil
	case <-ctx.Done():
		e.release()
		return ctx.Err()
	}
}

func (r *Runner) invalid(action string) error {
	return fmt.Errorf("cannot %s: flow is %s", action, r.state)
}
