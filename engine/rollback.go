package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

// Headers the engine sets on a message it sends along a compensation route.
const (
	RollbackStep        = message.RollbackStep
	RollbackFailedStep  = message.RollbackFailedStep
	RollbackError       = message.RollbackError
	RollbackTargetState = message.RollbackTargetState
	RollbackMode        = message.RollbackMode
)

// Rollback modes.
const (
	RollbackModeAuto   = "auto"
	RollbackModeManual = "manual"
)

// ErrRollbackPending is returned by Runner.Rollback when the flow accepted
// the rollback, but its outcome did not finish before ctx was done.
var ErrRollbackPending = errors.New("rollback accepted; outcome not known yet")

// RollbackRefused is the error of a Rollback that the flow did not accept:
// nothing ran and nothing was recorded.
type RollbackRefused struct{ Err error }

func (e *RollbackRefused) Error() string { return e.Err.Error() }
func (e *RollbackRefused) Unwrap() error { return e.Err }

// RollbackFrame is one completed step to compensate during manual or
// post-crash rollback: the step id, the history state id of its output, and
// the reconstructed message as it left that step.
type RollbackFrame struct {
	Step    string
	StateID string
	Message message.Message
}

// RollbackOptions configures a manual rollback execution via Runner.Rollback.
type RollbackOptions struct {
	ParentState   string // history state id the rollback chains from
	FailedStep    string // step that failed, if any
	Error         string // failure text or operator reason
	Cause         string // note recorded in history
	MessageID     string
	CorrelationID string
	TraceID       string
}

// RollbackStepOutcome is the result of compensating one step.
type RollbackStepOutcome struct {
	Step        string        `json:"step"`
	Handler     string        `json:"handler,omitempty"`
	TargetState string        `json:"targetState,omitempty"`
	StateID     string        `json:"stateId,omitempty"`
	Attempts    int           `json:"attempts,omitempty"`
	Duration    time.Duration `json:"durationNanos,omitempty"`
	Error       string        `json:"error,omitempty"`
}

// RollbackOutcome summarizes a rollback execution (automatic or manual).
type RollbackOutcome struct {
	Mode        string                `json:"mode"`
	Steps       []RollbackStepOutcome `json:"steps"`
	Compensated int                   `json:"compensated"`
	Failed      int                   `json:"failed"`
	LastState   string                `json:"lastState,omitempty"`
	Note        string                `json:"note,omitempty"`
}

// compFrame records one completed compensable step in an active execution.
type compFrame struct {
	step     *flowdef.Node
	stateID  string
	snapshot message.Message
	comp     *flowdef.Compensation
	undo     func(context.Context) error
}

// compStack is the thread-safe LIFO compensation stack shared across an
// execution and its parallel router branches.
type compStack struct {
	mu     sync.Mutex
	frames []compFrame
}

func (s *compStack) push(f compFrame) {
	s.mu.Lock()
	s.frames = append(s.frames, f)
	s.mu.Unlock()
}

func (s *compStack) popAllReverse() []compFrame {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.frames) == 0 {
		return nil
	}
	out := make([]compFrame, len(s.frames))
	for i := range s.frames {
		out[i] = s.frames[len(s.frames)-1-i]
	}
	s.frames = nil
	return out
}

func (r *run) recordUndo(fn func(context.Context) error) {
	if r.detached || r.inCompensate || fn == nil {
		return
	}
	if r.pendingUndo == nil {
		r.pendingUndo = fn
		return
	}
	prev := r.pendingUndo
	r.pendingUndo = func(ctx context.Context) error {
		// Undo in reverse registration order within the same step.
		err1 := fn(ctx)
		err2 := prev(ctx)
		return errors.Join(err1, err2)
	}
}

func (r *run) pushCompensation(n *flowdef.Node, msg message.Message) {
	undo := r.pendingUndo
	r.pendingUndo = nil
	if r.detached || r.inCompensate {
		return
	}
	if n.Compensate == nil && undo == nil {
		return
	}
	if r.comp == nil {
		return
	}
	var snap message.Message
	if n.Compensate != nil && msg != nil {
		snap, _ = snapshotValue(msg).(message.Message)
	}
	r.comp.push(compFrame{
		step:     n,
		stateID:  stateOf(msg),
		snapshot: snap,
		comp:     n.Compensate,
		undo:     undo,
	})
}

// autoRollback unwinds completed compensable steps in strict reverse order
// when an unhandled failure occurs and Flow.Rollback != "manual".
func (r *run) autoRollback(ctx context.Context, err error) *RollbackOutcome {
	if err == nil || ctx.Err() != nil || r.inCompensate || r.rollback == RollbackModeManual {
		return nil
	}
	frames := r.comp.popAllReverse()
	if len(frames) == 0 {
		return nil
	}
	failedStep := ""
	failedErrText := err.Error()
	parentState := ""
	var se *StepError
	if errors.As(err, &se) {
		failedStep = se.Step
		if se.Err != nil {
			failedErrText = se.Err.Error()
		}
		if se.Message != nil {
			parentState = stateOf(se.Message)
		}
	}
	if parentState == "" && r.hist != nil {
		parentState = r.hist.last
	}
	return r.runCompFrames(ctx, frames, RollbackModeAuto, parentState, failedStep, failedErrText, "")
}

// runCompFrames executes compensation frames in the order provided (LIFO) as a
// best-effort unwind: if one compensation fails, remaining frames still run.
func (r *run) runCompFrames(ctx context.Context, frames []compFrame, mode, parentState, failedStep, failedErrText, cause string) *RollbackOutcome {
	outcome := &RollbackOutcome{
		Mode:  mode,
		Steps: make([]RollbackStepOutcome, 0, len(frames)),
	}
	curParent := parentState

	for _, f := range frames {
		if ctx.Err() != nil {
			stepOut := RollbackStepOutcome{
				Step:        f.step.ID,
				TargetState: f.stateID,
				Error:       ctx.Err().Error(),
			}
			if f.comp != nil {
				stepOut.Handler = f.comp.ID
			}
			outcome.Steps = append(outcome.Steps, stepOut)
			outcome.Failed++
			continue
		}

		if f.comp != nil && f.comp.Route != nil {
			stepOut := r.runOneCompRoute(ctx, f, mode, curParent, failedStep, failedErrText, cause)
			if stepOut.StateID != "" {
				curParent = stepOut.StateID
			}
			outcome.Steps = append(outcome.Steps, stepOut)
			if stepOut.Error != "" {
				outcome.Failed++
			} else {
				outcome.Compensated++
			}
		}

		if f.undo != nil {
			stepOut := r.runOneLocalUndo(ctx, f, curParent, cause)
			if stepOut.StateID != "" {
				curParent = stepOut.StateID
			}
			outcome.Steps = append(outcome.Steps, stepOut)
			if stepOut.Error != "" {
				outcome.Failed++
			} else {
				outcome.Compensated++
			}
		}
	}

	if r.hist != nil && curParent != "" {
		r.hist.last = curParent
	}
	outcome.LastState = curParent
	switch {
	case outcome.Failed == 0:
		outcome.Note = fmt.Sprintf("%d %s compensated", outcome.Compensated, pluralStep(outcome.Compensated))
	case outcome.Compensated == 0:
		outcome.Note = fmt.Sprintf("%d %s failed to compensate", outcome.Failed, pluralStep(outcome.Failed))
	default:
		outcome.Note = fmt.Sprintf("%d compensated, %d failed", outcome.Compensated, outcome.Failed)
	}
	return outcome
}

func (r *run) runOneCompRoute(ctx context.Context, f compFrame, mode, parentState, failedStep, failedErrText, cause string) RollbackStepOutcome {
	base := message.Message{}
	if f.snapshot != nil {
		if snap, ok := snapshotValue(f.snapshot).(message.Message); ok {
			base = snap
		}
	}
	base.EnsureIdentity()
	base[RollbackStep] = f.step.ID
	base[RollbackFailedStep] = failedStep
	base[RollbackError] = failedErrText
	base[RollbackTargetState] = f.stateID
	base[RollbackMode] = mode

	r.trail = append(r.trail, "compensate:"+f.comp.ID)
	addTrail(base, "compensate:"+f.comp.ID)

	note := f.comp.ID
	if cause != "" {
		note = f.comp.ID + "; " + cause
	}
	compStartID := r.hist.compensating(f.step, f.comp.ID, parentState, f.stateID, base, note)
	curParent := parentState
	if compStartID != "" {
		curParent = compStartID
	}

	start := time.Now()
	var out message.Message
	var runErr error
	tries := 0
	for attempt := 0; attempt <= f.comp.Redeliveries; attempt++ {
		if attempt > 0 {
			delay := compRetryDelay(f.comp, attempt)
			t := time.NewTimer(delay)
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
				runErr = ctx.Err()
				break
			}
			if ctx.Err() != nil {
				break
			}
		}
		tries++
		attemptMsg, _ := snapshotValue(base).(message.Message)
		if attemptMsg == nil {
			attemptMsg = message.Message{}
		}
		if curParent != "" {
			attemptMsg[message.State] = curParent
		}
		sub := &run{
			ctx:          ctx,
			flowID:       r.flowID,
			rollback:     RollbackModeManual,
			trace:        r.trace,
			hist:         r.hist,
			tap:          r.tap,
			inCompensate: true,
		}
		out, runErr = sub.path(ctx, f.comp.Route, attemptMsg)
		r.trail = append(r.trail, sub.trail...)
		if runErr == nil {
			break
		}
		if stepdef.IsPermanent(runErr) { // the same message fails the same way: do not try again
			if attempt < f.comp.Redeliveries {
				stepdef.Logger(ctx).Warn("compensation failed permanently, not redelivered", append([]any{stepdef.LogStep, f.step.ID, "compensation", f.comp.ID, stepdef.ErrorAttr(runErr)}, stepdef.MessageAttrs(base)...)...)
			}
			break
		}
	}
	elapsed := time.Since(start)

	res := RollbackStepOutcome{
		Step:        f.step.ID,
		Handler:     f.comp.ID,
		TargetState: f.stateID,
		Attempts:    tries,
		Duration:    elapsed,
	}
	if runErr != nil {
		res.Error = runErr.Error()
		failParent := curParent
		var se *StepError
		if errors.As(runErr, &se) && se.Message != nil {
			if s := stateOf(se.Message); s != "" {
				failParent = s
			}
		}
		res.StateID = r.hist.compensationFailed(f.step, f.comp.ID, failParent, f.stateID, elapsed, tries, runErr, "")
		if res.StateID == "" {
			res.StateID = failParent
		}
		return res
	}
	doneParent := curParent
	if s := stateOf(out); s != "" {
		doneParent = s
	}
	res.StateID = r.hist.compensated(f.step, f.comp.ID, doneParent, f.stateID, elapsed, tries, out, "")
	if res.StateID == "" {
		res.StateID = doneParent
	}
	return res
}

func (r *run) runOneLocalUndo(ctx context.Context, f compFrame, parentState, cause string) RollbackStepOutcome {
	if f.comp == nil {
		r.trail = append(r.trail, "compensate:"+f.step.ID)
	}
	note := "local undo"
	if cause != "" {
		note += "; " + cause
	}
	start := time.Now()
	err := f.undo(ctx)
	elapsed := time.Since(start)

	res := RollbackStepOutcome{
		Step:        f.step.ID,
		TargetState: f.stateID,
		Attempts:    1,
		Duration:    elapsed,
	}
	if err != nil {
		res.Error = err.Error()
		res.StateID = r.hist.compensationFailed(f.step, "", parentState, f.stateID, elapsed, 1, err, note)
		if res.StateID == "" {
			res.StateID = parentState
		}
		return res
	}
	res.StateID = r.hist.compensated(f.step, "", parentState, f.stateID, elapsed, 1, nil, note)
	if res.StateID == "" {
		res.StateID = parentState
	}
	return res
}

func compRetryDelay(c *flowdef.Compensation, i int) time.Duration {
	d := c.RedeliveryDelay
	for k := 1; k < i && c.Backoff > 1; k++ {
		next := float64(d) * c.Backoff
		if next >= float64(1<<62) {
			d = 1 << 62
			break
		}
		d = time.Duration(next)
		if c.MaxDelay > 0 && d >= c.MaxDelay {
			break
		}
	}
	if c.MaxDelay > 0 && d > c.MaxDelay {
		d = c.MaxDelay
	}
	return d
}

func pluralStep(n int) string {
	if n == 1 {
		return "step"
	}
	return "steps"
}

type rollbackJob struct {
	frames []compFrame
	opts   RollbackOptions
	done   func(*RollbackOutcome, error)
}

// Rollback executes manual/post-crash compensation for frames (in the order
// provided, typically reverse execution order) through the running flow's
// inbox, recording immutable rollback transitions in history.
func (r *Runner) Rollback(ctx context.Context, frames []RollbackFrame, opts RollbackOptions) (*RollbackOutcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(frames) == 0 {
		return nil, &RollbackRefused{errors.New("no steps to roll back")}
	}
	compFrames := make([]compFrame, len(frames))
	for i, f := range frames {
		pos, err := Locate(r.flow, f.Step)
		if err != nil {
			return nil, &RollbackRefused{err}
		}
		if pos.Node.Compensate == nil || pos.Node.Compensate.Route == nil {
			return nil, &RollbackRefused{fmt.Errorf("step %s has no compensate route", f.Step)}
		}
		msg := f.Message
		if msg == nil {
			msg = message.Message{}
		}
		compFrames[i] = compFrame{
			step:     pos.Node,
			stateID:  f.StateID,
			snapshot: msg,
			comp:     pos.Node.Compensate,
		}
	}
	type outcome struct {
		rb  *RollbackOutcome
		err error
	}
	done := make(chan outcome, 1)
	job := &rollbackJob{
		frames: compFrames,
		opts:   opts,
		done:   func(rb *RollbackOutcome, err error) { done <- outcome{rb, err} },
	}
	env := envelope{rollback: job}
	if len(frames) > 0 && frames[0].Message != nil {
		env.msg = frames[0].Message
	}
	if err := r.sendAs(ctx, env, "rollback"); err != nil {
		return nil, &RollbackRefused{err}
	}
	select {
	case out := <-done:
		return out.rb, out.err
	case <-ctx.Done():
		return nil, fmt.Errorf("flow %s: %w", r.flow.ID, ErrRollbackPending)
	}
}

func runRollback(ctx context.Context, f *flowdef.Flow, job *rollbackJob, hist *recording, tap *tapRef) (*Result, error) {
	start := time.Now()
	if hist != nil && job.opts.MessageID != "" {
		hist.id = exchangeIdentity{
			message:     job.opts.MessageID,
			correlation: job.opts.CorrelationID,
			trace:       job.opts.TraceID,
		}
	}
	r := &run{
		ctx:      ctx,
		flowID:   f.ID,
		rollback: RollbackModeManual,
		hist:     hist,
		tap:      tap,
	}
	rb := r.runCompFrames(ctx, job.frames, RollbackModeManual, job.opts.ParentState, job.opts.FailedStep, job.opts.Error, job.opts.Cause)
	var err error
	if rb.Failed > 0 {
		var errs []error
		for _, s := range rb.Steps {
			if s.Error != "" {
				errs = append(errs, fmt.Errorf("compensate %s: %s", s.Step, s.Error))
			}
		}
		err = errors.Join(errs...)
	}
	return &Result{
		Trail:    r.trail,
		Duration: time.Since(start),
		Rollback: rb,
	}, err
}
