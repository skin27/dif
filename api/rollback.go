package api

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"dif/engine"
	"dif/internal/history"
)

// RollbackRequest selects the message execution(s) to roll back and how.
type RollbackRequest struct {
	MessageID string `json:"messageId,omitempty"`
	Flow      string `json:"flow,omitempty"`
	// To stops unwinding before this step: To itself stays intact and every
	// completed compensable step after it is compensated in reverse order.
	To string `json:"to,omitempty"`
	// Incomplete rolls back interrupted executions (no end transition, started
	// before this runtime started).
	Incomplete bool `json:"incomplete,omitempty"`
	// DryRun plans and reports what would be compensated without running anything.
	DryRun bool `json:"dryRun,omitempty"`
	// Force allows rolling back a message whose last execution completed.
	Force bool `json:"force,omitempty"`
	// TimeoutMS bounds waiting for one rollback, in milliseconds (default 30s, max 10m).
	TimeoutMS int `json:"timeoutMs,omitempty"`
}

// Outcomes of a rolled-back message (RollbackItem.Outcome).
const (
	RollbackCompleted = "rolled_back"
	RollbackFailed    = "rollback_failed"
	RollbackPending   = "pending"
)

// RollbackItem is one message in a RollbackReport.
type RollbackItem struct {
	MessageID    string                       `json:"messageId"`
	Flow         string                       `json:"flow"`
	Steps        []string                     `json:"steps,omitempty"`
	SkippedSteps []string                     `json:"skippedSteps,omitempty"`
	Skipped      string                       `json:"skipped,omitempty"`
	Outcome      string                       `json:"outcome,omitempty"`
	Error        string                       `json:"error,omitempty"`
	NewState     string                       `json:"newState,omitempty"`
	Warnings     []string                     `json:"warnings,omitempty"`
	StepResults  []engine.RollbackStepOutcome `json:"stepResults,omitempty"`
}

// RollbackReport is the result of Runtime.Rollback.
type RollbackReport struct {
	DryRun bool           `json:"dryRun"`
	Items  []RollbackItem `json:"items"`
}

// RollbackRequestError is the error of an invalid RollbackRequest.
type RollbackRequestError struct{ Reason string }

func (e *RollbackRequestError) Error() string { return e.Reason }

func badRollback(format string, args ...any) error {
	return &RollbackRequestError{Reason: fmt.Sprintf(format, args...)}
}

func (req *RollbackRequest) check() error {
	if req.MessageID == "" {
		if req.Flow == "" || !req.Incomplete {
			return badRollback("give a message id, or --flow with --incomplete to roll back interrupted executions")
		}
		if req.To != "" {
			return badRollback("to is for one message: give its message id")
		}
		if req.Force {
			return badRollback("force is for one message: give its message id")
		}
	}
	switch {
	case req.TimeoutMS < 0 || time.Duration(req.TimeoutMS)*time.Millisecond > ReplayMaxTimeout:
		return badRollback("timeoutMs must be between 1 and %d", ReplayMaxTimeout.Milliseconds())
	case req.TimeoutMS == 0:
		req.TimeoutMS = int(ReplayDefaultTimeout.Milliseconds())
	}
	return nil
}

type rbExec struct {
	id, flow, version, messageID string
	first                        HistoryTransition
	end                          *HistoryTransition
	last                         *HistoryTransition
	transitions                  []HistoryTransition
	seq                          int
}

func (x *rbExec) isRollbackExec() bool {
	return x.first.Status == history.StatusCompensating ||
		x.first.Status == history.StatusCompensated ||
		x.first.Status == history.StatusCompensationFailed
}

type rbMessageHistory struct {
	flow, messageID         string
	execs                   []*rbExec
	byExec                  map[string]*rbExec
	compensatedStates       map[string]bool
	compensatedStepsNoJoins map[string]bool
	seq                     int
}

type plannedRollback struct {
	item   RollbackItem
	run    bool
	frames []engine.RollbackFrame
	opts   engine.RollbackOptions
}

type rollbackPlanner struct {
	h     replayHistory
	env   replayEnv
	req   *RollbackRequest
	flows map[string]*replayFlow
}

func (p *rollbackPlanner) flow(id string) (*replayFlow, error) {
	if fl, ok := p.flows[id]; ok {
		if fl == nil {
			return nil, fmt.Errorf("flow %s is not loaded", id)
		}
		return fl, nil
	}
	fl, err := p.env.flow(id)
	if err != nil || fl == nil {
		p.flows[id] = nil
		if err == nil {
			err = fmt.Errorf("flow %s is not loaded", id)
		}
		return nil, err
	}
	p.flows[id] = fl
	return fl, nil
}

func collectRollbackHistory(ctx context.Context, h replayHistory, flow, messageID string) ([]*rbMessageHistory, error) {
	type key struct{ flow, message string }
	byKey := map[key]*rbMessageHistory{}
	byExec := map[string]*rbExec{}
	seq := 0
	_, err := h.Scan(ctx, HistoryPosition{}, HistoryFilter{Flow: flow, MessageID: messageID}, func(t HistoryTransition) bool {
		if t.ID == t.Exec {
			k := key{t.Flow, t.MessageID}
			mh := byKey[k]
			if mh == nil {
				mh = &rbMessageHistory{
					flow:                    t.Flow,
					messageID:               t.MessageID,
					byExec:                  map[string]*rbExec{},
					compensatedStates:       map[string]bool{},
					compensatedStepsNoJoins: map[string]bool{},
					seq:                     seq,
				}
				byKey[k] = mh
			}
			ex := &rbExec{
				id:          t.ID,
				flow:        t.Flow,
				version:     t.Version,
				messageID:   t.MessageID,
				first:       t,
				transitions: []HistoryTransition{t},
				seq:         seq,
			}
			ex.last = &ex.first
			seq++
			mh.execs = append(mh.execs, ex)
			mh.byExec[t.ID] = ex
			byExec[t.ID] = ex
			if t.Status == history.StatusCompensated {
				recordCompensated(mh, t)
			}
			return true
		}
		ex := byExec[t.Exec]
		if ex == nil {
			return true
		}
		mh := byKey[key{ex.flow, ex.messageID}]
		ex.transitions = append(ex.transitions, t)
		if t.End() {
			tc := t
			ex.end = &tc
		} else {
			tc := t
			ex.last = &tc
		}
		if t.Status == history.StatusCompensated {
			recordCompensated(mh, t)
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	list := make([]*rbMessageHistory, 0, len(byKey))
	for _, mh := range byKey {
		list = append(list, mh)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].seq < list[j].seq })
	return list, nil
}

func recordCompensated(mh *rbMessageHistory, t HistoryTransition) {
	if len(t.Joins) > 0 {
		for _, j := range t.Joins {
			mh.compensatedStates[j] = true
		}
	} else if t.Step != "" {
		mh.compensatedStepsNoJoins[t.Step] = true
	}
}

func planRollback(ctx context.Context, h replayHistory, env replayEnv, req RollbackRequest) ([]plannedRollback, error) {
	if err := req.check(); err != nil {
		return nil, err
	}
	p := &rollbackPlanner{h: h, env: env, req: &req, flows: map[string]*replayFlow{}}
	list, err := collectRollbackHistory(ctx, h, req.Flow, req.MessageID)
	if err != nil {
		return nil, err
	}
	if req.MessageID != "" {
		if len(list) == 0 {
			if req.Flow != "" {
				return nil, badRollback("the history has no execution of message %s in flow %s", req.MessageID, req.Flow)
			}
			return nil, badRollback("the history has no execution of message %s", req.MessageID)
		}
		if len(list) > 1 {
			var open []*rbMessageHistory
			for _, mh := range list {
				if p.verdict(mh) == "" {
					open = append(open, mh)
				}
			}
			if len(open) > 1 {
				ids := make([]string, len(open))
				for i, mh := range open {
					ids[i] = mh.flow
				}
				return nil, badRollback("message %s can be rolled back in flows %s: say in which with --flow", req.MessageID, strings.Join(ids, ", "))
			}
			if len(open) == 1 {
				list = open
			}
		}
		plans := make([]plannedRollback, 0, len(list))
		for _, mh := range list {
			plans = append(plans, p.planOne(mh))
		}
		return plans, nil
	}

	// Incomplete batch mode for a flow.
	var selected []*rbMessageHistory
	for _, mh := range list {
		latest := mh.execs[len(mh.execs)-1]
		if latest.end == nil && latest.first.Time.Before(env.started) {
			selected = append(selected, mh)
		}
	}
	if len(selected) == 0 {
		var unknown *engine.NotFoundError
		if _, err := p.flow(req.Flow); errors.As(err, &unknown) {
			return nil, badRollback("%s", err.Error())
		}
	}
	plans := make([]plannedRollback, 0, len(selected))
	for _, mh := range selected {
		plans = append(plans, p.planOne(mh))
	}
	return plans, nil
}

func (p *rollbackPlanner) verdict(mh *rbMessageHistory) string {
	latest := mh.execs[len(mh.execs)-1]
	req := p.req
	switch {
	case latest.end == nil && !latest.first.Time.Before(p.env.started):
		return "its execution is still in progress"
	case latest.end == nil:
		if !req.Incomplete && !req.Force {
			return "its last execution was interrupted (it has no end): roll back with --incomplete"
		}
	case latest.end.Status == history.StatusExchangeCompleted:
		if !req.Force {
			return "its last execution completed: roll back with --force"
		}
	}
	return ""
}

func (p *rollbackPlanner) planOne(mh *rbMessageHistory) plannedRollback {
	it := RollbackItem{MessageID: mh.messageID, Flow: mh.flow}
	skip := func(format string, args ...any) plannedRollback {
		it.Skipped = fmt.Sprintf(format, args...)
		return plannedRollback{item: it}
	}
	fail := func(format string, args ...any) plannedRollback {
		it.Error = fmt.Sprintf(format, args...)
		return plannedRollback{item: it}
	}

	if why := p.verdict(mh); why != "" {
		return skip("%s", why)
	}
	fl, err := p.flow(mh.flow)
	if err != nil {
		var unknown *engine.NotFoundError
		if errors.As(err, &unknown) {
			return skip("flow %s is not loaded", mh.flow)
		}
		return skip("flow %s cannot take it now: %s", mh.flow, err.Error())
	}
	if fl.State != Started {
		return skip("flow %s is %s", mh.flow, fl.State)
	}

	// Find the latest non-rollback execution to unwind.
	var forward *rbExec
	for i := len(mh.execs) - 1; i >= 0; i-- {
		if !mh.execs[i].isRollbackExec() {
			forward = mh.execs[i]
			break
		}
	}
	if forward == nil {
		return skip("no forward execution found to roll back")
	}

	if forward.version != fl.Version {
		it.Warnings = append(it.Warnings, fmt.Sprintf("flow version %s -> %s", versionOrNone(forward.version), versionOrNone(fl.Version)))
	}

	// Assemble forward execution chain (if forward was a replay/resume continuing an earlier execution).
	chain := []*rbExec{forward}
	cur := forward
	for hops := 0; hops < 64; hops++ {
		st := cur.first.Status
		if (st != history.StatusReplayed && st != history.StatusResumed) || cur.first.Parent == "" {
			break
		}
		parent, err := p.h.Get(cur.first.Parent)
		if err != nil {
			break
		}
		prev := mh.byExec[parent.Exec]
		if prev == nil || prev.isRollbackExec() {
			break
		}
		chain = append(chain, prev)
		cur = prev
	}
	// Reverse chain to chronological order (oldest first).
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}

	// Collect completed forward steps in chronological order.
	var completed []HistoryTransition
	var failedStep, failedErr string
	for _, ex := range chain {
		for _, tr := range ex.transitions {
			if tr.Detached || tr.End() {
				continue
			}
			if tr.Status == history.StatusFailed {
				failedStep = tr.Step
				failedErr = tr.Error
				continue
			}
			if tr.Status != history.StatusCompleted {
				continue
			}
			pos, err := fl.Locate(tr.Step)
			if err != nil {
				continue
			}
			if pos.ErrorRoute != "" || pos.Compensate != "" || pos.Detached {
				continue
			}
			completed = append(completed, tr)
		}
	}

	// Validate and apply --to <step>: keep only steps strictly after --to.
	if p.req.To != "" {
		if _, err := fl.Locate(p.req.To); err != nil {
			return fail("%s", err.Error())
		}
		toIdx := -1
		for i, tr := range completed {
			if tr.Step == p.req.To {
				toIdx = i
			}
		}
		if toIdx < 0 {
			return fail("message %s did not complete step %s", mh.messageID, p.req.To)
		}
		completed = completed[toIdx+1:]
	}

	// Walk completed steps in strict reverse order (LIFO).
	var frames []engine.RollbackFrame
	for i := len(completed) - 1; i >= 0; i-- {
		tr := completed[i]
		pos, err := fl.Locate(tr.Step)
		if err != nil || pos.Node.Compensate == nil || pos.Node.Compensate.Route == nil {
			continue
		}
		if mh.compensatedStates[tr.ID] || mh.compensatedStepsNoJoins[tr.Step] {
			it.SkippedSteps = append(it.SkippedSteps, tr.Step)
			continue
		}
		st, err := p.h.Message(tr.ID)
		switch {
		case errors.Is(err, ErrHistoryExpired):
			return skip("state %s of step %s is older than the history that is kept", tr.ID, tr.Step)
		case err != nil:
			return fail("state %s of step %s: %s", tr.ID, tr.Step, historyReason(err))
		case len(st.Incomplete) > 0:
			return fail("state %s of step %s lacks values the history did not store (%s): cannot roll back", tr.ID, tr.Step, strings.Join(st.Incomplete, ", "))
		}
		it.Steps = append(it.Steps, tr.Step)
		frames = append(frames, engine.RollbackFrame{
			Step:    tr.Step,
			StateID: tr.ID,
			Message: st.Message,
		})
	}

	if len(frames) == 0 {
		if len(it.SkippedSteps) > 0 {
			return skip("already rolled back")
		}
		return skip("no compensable steps to roll back")
	}

	latest := mh.execs[len(mh.execs)-1]
	parentState := ""
	if latest.end != nil && latest.end.Parent != "" {
		parentState = latest.end.Parent
	} else if latest.last != nil {
		parentState = latest.last.ID
	}
	cause := "manual rollback"
	if p.req.To != "" {
		cause = "manual rollback to " + p.req.To
	}
	opts := engine.RollbackOptions{
		ParentState:   parentState,
		FailedStep:    failedStep,
		Error:         failedErr,
		Cause:         cause,
		MessageID:     mh.messageID,
		CorrelationID: forward.first.CorrelationID,
		TraceID:       forward.first.TraceID,
	}
	return plannedRollback{item: it, run: true, frames: frames, opts: opts}
}

// Rollback plans and executes idempotent compensating rollback for the message(s)
// selected by req using durable message history. Already-compensated steps are
// automatically skipped for crash-recovery idempotency.
func (r *Runtime) Rollback(ctx context.Context, flows func(id string) (*engine.Runner, error), req RollbackRequest) (*RollbackReport, error) {
	if r.history == nil {
		return nil, ErrNoHistory
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.replayMu.Lock()
	defer r.replayMu.Unlock()

	env := replayEnv{started: r.started, flow: func(id string) (*replayFlow, error) {
		runner, err := flows(id)
		if err != nil {
			return nil, err
		}
		return r.replayFlow(runner), nil
	}}
	plans, err := planRollback(ctx, r.History(), env, req)
	if err != nil {
		return nil, err
	}
	report := &RollbackReport{DryRun: req.DryRun, Items: make([]RollbackItem, len(plans))}
	timeout := time.Duration(req.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = ReplayDefaultTimeout
	}
	for i, plan := range plans {
		it := plan.item
		if plan.run && !req.DryRun {
			r.rollbackOne(ctx, flows, plan, timeout, &it)
		}
		report.Items[i] = it
	}
	return report, nil
}

func (r *Runtime) rollbackOne(ctx context.Context, flows func(id string) (*engine.Runner, error), plan plannedRollback, timeout time.Duration, it *RollbackItem) {
	if ctx.Err() != nil {
		it.Skipped = "the request ended before its turn"
		return
	}
	runner, err := flows(it.Flow)
	if err != nil {
		it.Error = err.Error()
		return
	}
	one, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := runner.Rollback(one, plan.frames, plan.opts)
	var refused *engine.RollbackRefused
	switch {
	case errors.As(err, &refused):
		it.Error = err.Error()
		return
	case errors.Is(err, engine.ErrRollbackPending):
		it.Outcome = RollbackPending
		return
	case err != nil:
		it.Outcome = RollbackFailed
		it.Error = shortError(err)
	default:
		it.Outcome = RollbackCompleted
	}
	if out != nil {
		it.NewState = out.LastState
		it.StepResults = out.Steps
	}
}
