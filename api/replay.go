package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"dif/engine"
	flowdef "dif/flows/definition"
	"dif/internal/history"
	"dif/message"
)

// A replay continues a message from a state the message history holds: the
// message is put together as it was there and enters its flow at a step, or
// after one. What ran before that point does not run again. The execution
// that follows is a branch of the history: its first transition (replayed)
// has that state as its parent, and nothing that was recorded changes.
//
// The planner (planReplay) decides which messages are replayed and from
// where; Runtime.Replay runs what it planned. The planner reads the history
// and asks about the flows through small interfaces, and runs nothing.

// ReplayRequest says which messages to replay and how.
//
// One message: MessageID (and Flow, when the message failed in more than one
// flow), or State. A set of messages: Flow, with Status ("failed", or
// "handled" for those an error route handled) or Incomplete (those whose
// execution was interrupted: it has no end, and started before this runtime
// did), narrowed by Step, Since and Until.
type ReplayRequest struct {
	MessageID string `json:"messageId,omitempty"`
	Flow      string `json:"flow,omitempty"`
	Status    string `json:"status,omitempty"`
	// Step selects, of a set, the messages that failed at this step.
	Step string `json:"step,omitempty"`
	// From is the step the message enters at, with the message as it was
	// before that step ran, the last time the message went through it: in its
	// last execution, or in one that execution continued. With After it
	// continues after that step, with the message as the step left it.
	// Without From and State the message enters at the step that failed.
	From string `json:"from,omitempty"`
	// State is the state the message is put together from, as dif history
	// shows it with --output json. It continues after the step that made the
	// state, unless From says where.
	State      string `json:"state,omitempty"`
	Incomplete bool   `json:"incomplete,omitempty"`
	After      bool   `json:"after,omitempty"`
	// DryRun plans and reports, and replays nothing.
	DryRun bool `json:"dryRun,omitempty"`
	// Force replays one message although its last execution completed.
	Force bool      `json:"force,omitempty"`
	Since time.Time `json:"since,omitzero"`
	Until time.Time `json:"until,omitzero"`
	// Set sets headers of the message before it continues, Unset removes
	// them and Body replaces its body with a text. The body, Message-Id and
	// metadata cannot be set as headers.
	Set   map[string]string `json:"set,omitempty"`
	Unset []string          `json:"unset,omitempty"`
	Body  *string           `json:"body,omitempty"`
	// Limit is how many messages of a set are replayed at most: 100 by
	// default, at most 1000.
	Limit int `json:"limit,omitempty"`
	// TimeoutMS is how long the outcome of one message is waited for, in
	// milliseconds: 30 seconds by default, at most 10 minutes. A replay that
	// takes longer goes on and is reported as pending.
	TimeoutMS int `json:"timeoutMs,omitempty"`
}

// Outcomes of a replayed message (ReplayItem.Outcome).
const (
	ReplayCompleted = "completed" // it ran to the end of its flow
	ReplayHandled   = "handled"   // a step failed and an error route handled it
	ReplayFailed    = "failed"    // it failed again
	ReplayPending   = "pending"   // the flow took it, but it was not done in time
)

// Limits of a ReplayRequest.
const (
	ReplayDefaultLimit   = 100
	ReplayMaxLimit       = 1000
	ReplayDefaultTimeout = 30 * time.Second
	ReplayMaxTimeout     = 10 * time.Minute
)

// ReplayItem is one message of a ReplayReport: what was planned for it, and
// with Outcome what came of it. A message that is not replayed has Skipped
// (why it need not or must not be) or Error (why it cannot be).
type ReplayItem struct {
	MessageID string `json:"messageId"`
	Flow      string `json:"flow"`
	// FailedAt is the step its last execution failed at.
	FailedAt string `json:"failedAt,omitempty"`
	// Step is where it enters the flow: at the step, or with After after it.
	Step  string `json:"step,omitempty"`
	After bool   `json:"after,omitempty"`
	// State is the state the message is put together from.
	State    string   `json:"state,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	Skipped  string   `json:"skipped,omitempty"`
	Outcome  string   `json:"outcome,omitempty"`
	Error    string   `json:"error,omitempty"`
	// NewState is the state the message was in when the replay ended.
	NewState string `json:"newState,omitempty"`
	// Steps is how many steps the replay ran.
	Steps int `json:"steps,omitempty"`
	// Time is when the last execution failed, or stopped.
	Time time.Time `json:"time,omitzero"`
}

// ReplayReport is the result of Runtime.Replay.
type ReplayReport struct {
	DryRun bool         `json:"dryRun"`
	Items  []ReplayItem `json:"items"`
	// More: the set has more messages than Limit; replay again for the rest.
	More bool `json:"more,omitempty"`
}

// ErrNoHistory is returned by Runtime.Replay when the runtime keeps no
// message history.
var ErrNoHistory = errors.New("the runtime keeps no message history (channels.history): there is nothing to replay from")

// ReplayRequestError is the error of a ReplayRequest that asks for something
// that cannot be: it is the request that is wrong, not a message.
type ReplayRequestError struct{ Reason string }

func (e *ReplayRequestError) Error() string { return e.Reason }

func badReplay(format string, args ...any) error {
	return &ReplayRequestError{Reason: fmt.Sprintf(format, args...)}
}

// single reports whether the request names one message.
func (req *ReplayRequest) single() bool { return req.MessageID != "" || req.State != "" }

// check validates the request and fills in its defaults.
func (req *ReplayRequest) check() error {
	switch req.Status {
	case "", "failed", "handled":
	default:
		return badReplay(`status must be "failed" or "handled"`)
	}
	if req.single() {
		if req.Step != "" || !req.Since.IsZero() || !req.Until.IsZero() || req.Limit != 0 {
			return badReplay("step, since, until and limit select a set of messages of a flow: leave out the message id and the state")
		}
	} else {
		switch {
		case req.Flow == "":
			return badReplay("give a message id, or a flow whose messages are to be replayed")
		case req.Status == "" && !req.Incomplete:
			return badReplay(`say which messages of flow %s: status "failed" or "handled", or incomplete`, req.Flow)
		case req.Status != "" && req.Incomplete:
			return badReplay("status and incomplete select different messages: give one of them")
		case req.From != "" || req.After || req.Force:
			return badReplay("from, after and force are for one message: give its id")
		case !req.Since.IsZero() && !req.Until.IsZero() && req.Until.Before(req.Since):
			return badReplay("until is before since")
		}
	}
	if req.After && req.From == "" && req.State == "" {
		return badReplay("after needs from or state: the step, or the state, the message continues after")
	}
	switch {
	case req.Limit < 0 || req.Limit > ReplayMaxLimit:
		return badReplay("limit must be between 1 and %d", ReplayMaxLimit)
	case req.Limit == 0:
		req.Limit = ReplayDefaultLimit
	}
	switch {
	case req.TimeoutMS < 0 || time.Duration(req.TimeoutMS)*time.Millisecond > ReplayMaxTimeout:
		return badReplay("timeoutMs must be between 1 and %d", ReplayMaxTimeout.Milliseconds())
	case req.TimeoutMS == 0:
		req.TimeoutMS = int(ReplayDefaultTimeout.Milliseconds())
	}
	for key := range req.Set {
		if err := replayKey(key); err != nil {
			return err
		}
	}
	for _, key := range req.Unset {
		if err := replayKey(key); err != nil {
			return err
		}
		if _, both := req.Set[key]; both {
			return badReplay("header %s is both set and unset", key)
		}
	}
	return nil
}

// replayKey refuses the keys a replay does not change as headers.
func replayKey(key string) error {
	switch {
	case strings.TrimSpace(key) == "":
		return badReplay("a header to set or unset needs a name")
	case key == message.Body:
		return badReplay("body is not a header: replace the body with body")
	case key == message.MessageID:
		return badReplay("%s cannot be changed: a replay continues the same message", message.MessageID)
	case message.IsMetadata(key):
		return badReplay("%s is metadata: a replay does not change it", key)
	}
	return nil
}

// note says what the request changes in a message, keys only.
func (req *ReplayRequest) note() string {
	var parts []string
	if len(req.Set) > 0 {
		keys := make([]string, 0, len(req.Set))
		for k := range req.Set {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts = append(parts, "set "+strings.Join(keys, ", "))
	}
	if len(req.Unset) > 0 {
		keys := slices.Clone(req.Unset)
		sort.Strings(keys)
		parts = append(parts, "unset "+strings.Join(keys, ", "))
	}
	if req.Body != nil {
		parts = append(parts, "body replaced")
	}
	return strings.Join(parts, "; ")
}

// override makes the changes of the request in m.
func (req *ReplayRequest) override(m Message) {
	for k, v := range req.Set {
		m[k] = v
	}
	for _, k := range req.Unset {
		delete(m, k)
	}
	if req.Body != nil {
		m[message.Body] = *req.Body
	}
}

// replayHistory is what the planner reads of a message history; a
// *HistoryReader is one.
type replayHistory interface {
	Scan(ctx context.Context, from HistoryPosition, f HistoryFilter, fn func(HistoryTransition) bool) (HistoryPosition, error)
	Get(id string) (HistoryTransition, error)
	Message(id string) (HistoryState, error)
}

// replayFlow is what the planner knows of a flow that is loaded.
type replayFlow struct {
	Version string
	State   State
	Locate  func(step string) (engine.Position, error)
	// Queued returns the name of the durable queue that still holds the
	// message and will deliver it to the flow again; "" if none does.
	Queued func(messageID string) string
}

// replayEnv is the runtime as the planner sees it.
type replayEnv struct {
	// started is when the runtime started: an execution without an end that
	// started later is in progress, one that started earlier was interrupted.
	started time.Time
	flow    func(id string) (*replayFlow, error)
}

// replayExecution is what the planner keeps of one execution of a message.
type replayExecution struct {
	id, flow, version, messageID string
	first                        HistoryTransition
	end                          *HistoryTransition  // nil: in progress, or interrupted
	failures                     []HistoryTransition // its failed steps, outside observer chains; the first few
	last                         *HistoryTransition  // the last transition before its end, outside observer chains
	from                         *HistoryTransition  // the last time the step the request names as from completed or failed
	seq                          int                 // the order in which the executions started
}

// maxReplayFailures bounds the failures kept per execution.
const maxReplayFailures = 32

// failure returns the transition of the step that failed the execution: the
// one its end names, among the failures a router or an error route may have
// had beside it. It is nil when no step failed, as after a forced stop.
func (x *replayExecution) failure() *HistoryTransition {
	if x.end == nil {
		if x.last != nil && x.last.Status == history.StatusFailed {
			return x.last
		}
		return nil
	}
	if x.end.Status == history.StatusExchangeCompleted {
		return nil
	}
	for i := range x.failures {
		if x.failures[i].Step == x.end.Step {
			return &x.failures[i]
		}
	}
	if len(x.failures) > 0 {
		return &x.failures[0]
	}
	return nil
}

// failedAt is the step the execution failed at; "" if it did not.
func (x *replayExecution) failedAt() string {
	if f := x.failure(); f != nil {
		return f.Step
	}
	if x.end != nil && x.end.Status != history.StatusExchangeCompleted {
		return x.end.Step
	}
	return ""
}

// stoppedAt is the step a selection by step compares: the step that failed,
// and for an execution without an end the step it got to.
func (x *replayExecution) stoppedAt() string {
	if step := x.failedAt(); step != "" || x.end != nil {
		return step
	}
	return x.last.Step
}

// when is the time the execution failed, ended or was last heard of.
func (x *replayExecution) when() time.Time {
	switch f := x.failure(); {
	case f != nil:
		return f.Time.Add(f.Duration)
	case x.end != nil:
		return x.end.Time.Add(x.end.Duration)
	}
	return x.last.Time.Add(x.last.Duration)
}

// outcome says how the execution ended, for the note of a replay.
func (x *replayExecution) outcome() string {
	if x.end == nil {
		return "interrupted"
	}
	if step := x.failedAt(); step != "" {
		return x.end.Status + " at " + step
	}
	return x.end.Status
}

// selects reports whether a request for a set selects executions that ended
// with status.
func (req *ReplayRequest) selects(status string) bool {
	switch {
	case req.Incomplete:
		return false
	case req.Status == "handled":
		return status == history.StatusExchangeHandled
	}
	return status == history.StatusExchangeFailed
}

// collectExecutions reads the history of flow ("" for every flow) and returns
// the last execution of every message in every flow, in the order in which
// they started. With messageID only those of that message, and then also
// every execution of it by id: the ones its last execution continued. For a
// set it keeps only what the request can select: an execution that ended
// otherwise is forgotten, and with it everything the message did before.
//
// Only executions whose first transition is retained are seen.
func collectExecutions(ctx context.Context, h replayHistory, flow, messageID string, req *ReplayRequest) ([]*replayExecution, map[string]*replayExecution, error) {
	type key struct{ flow, message string }
	execs := map[string]*replayExecution{}
	latest := map[key]*replayExecution{}
	seq := 0
	_, err := h.Scan(ctx, HistoryPosition{}, HistoryFilter{Flow: flow}, func(t HistoryTransition) bool {
		if t.ID == t.Exec { // the first transition of an execution
			if messageID != "" && t.MessageID != messageID {
				return true
			}
			x := &replayExecution{id: t.ID, flow: t.Flow, version: t.Version, messageID: t.MessageID, first: t, seq: seq}
			x.last = &x.first
			seq++
			k := key{t.Flow, t.MessageID}
			if old := latest[k]; old != nil && messageID == "" {
				delete(execs, old.id)
			}
			latest[k], execs[t.ID] = x, x
			return true
		}
		x := execs[t.Exec]
		if x == nil {
			return true
		}
		switch {
		case t.End():
			x.end = &t
			if messageID == "" && !req.selects(t.Status) {
				delete(execs, x.id)
				delete(latest, key{x.flow, x.messageID})
			}
		case t.Detached:
		default:
			if t.Status == history.StatusFailed && len(x.failures) < maxReplayFailures {
				x.failures = append(x.failures, t)
			}
			x.last = &t
			if req.From != "" && t.Step == req.From && (t.Status == history.StatusCompleted || t.Status == history.StatusFailed) {
				x.from = &t
			}
		}
		return true
	})
	if err != nil {
		return nil, nil, err
	}
	list := make([]*replayExecution, 0, len(latest))
	for _, x := range latest {
		list = append(list, x)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].seq < list[j].seq })
	return list, execs, nil
}

// plannedReplay is one message of a plan: what is reported of it and, with
// run, what the replay needs.
type plannedReplay struct {
	item     ReplayItem
	run      bool
	at       engine.EntryPoint
	msg      Message
	original Message // the message as the flow once received it; nil if unknown
	cause    string
	note     string
}

// replayPlanner plans the replay of the executions a request selects.
type replayPlanner struct {
	h     replayHistory
	env   replayEnv
	req   *ReplayRequest
	state *HistoryTransition // the transition of req.State
	flows map[string]*replayFlow
	execs map[string]*replayExecution // of one message: all its executions, by id
}

// planReplay decides what a request replays: per message the state it is put
// together from and where it enters its flow, or why it is not replayed. It
// reads the history and runs nothing. more reports that a set has more
// messages than the request's limit.
func planReplay(ctx context.Context, h replayHistory, env replayEnv, req ReplayRequest) (plans []plannedReplay, more bool, err error) {
	if err := req.check(); err != nil {
		return nil, false, err
	}
	p := &replayPlanner{h: h, env: env, req: &req, flows: map[string]*replayFlow{}}
	messageID, flow := req.MessageID, req.Flow
	if req.State != "" {
		t, err := h.Get(req.State)
		if err == nil && t.End() { // the message of an end is that of its parent
			t, err = h.Get(t.Parent)
		}
		if err != nil {
			return nil, false, badReplay("state %s: %s", req.State, historyReason(err))
		}
		first, err := h.Get(t.Exec)
		switch {
		case err != nil:
			return nil, false, badReplay("state %s: the start of its execution: %s", req.State, historyReason(err))
		case messageID != "" && first.MessageID != messageID:
			return nil, false, badReplay("state %s is a state of message %s, not of %s", req.State, first.MessageID, messageID)
		case flow != "" && t.Flow != flow:
			return nil, false, badReplay("state %s is a state in flow %s, not in %s", req.State, t.Flow, flow)
		}
		messageID, flow, p.state = first.MessageID, t.Flow, &t
	}
	execs, byID, err := collectExecutions(ctx, h, flow, messageID, &req)
	if err != nil {
		return nil, false, err
	}
	p.execs = byID

	if req.single() {
		if len(execs) == 0 {
			if flow != "" {
				return nil, false, badReplay("the history has no execution of message %s in flow %s", messageID, flow)
			}
			return nil, false, badReplay("the history has no execution of message %s", messageID)
		}
		// One execution per flow the message was in. Those that can be
		// replayed are; when none can, the report says why not, per flow.
		var open []*replayExecution
		for _, x := range execs {
			if p.verdict(x) == "" {
				open = append(open, x)
			}
		}
		if len(open) > 1 {
			var ids []string
			for _, x := range open {
				ids = append(ids, x.flow)
			}
			return nil, false, badReplay("message %s can be replayed in flows %s: say in which with flow", messageID, strings.Join(ids, ", "))
		}
		if len(open) == 1 {
			execs = open
		}
		for _, x := range execs {
			plans = append(plans, p.plan(x))
		}
		return plans, false, nil
	}

	var selected []*replayExecution
	for _, x := range execs {
		switch {
		case req.Incomplete && (x.end != nil || !x.first.Time.Before(env.started)):
		case !req.Incomplete && x.end == nil:
		case req.Step != "" && x.stoppedAt() != req.Step:
		case !req.Since.IsZero() && x.when().Before(req.Since):
		case !req.Until.IsZero() && x.when().After(req.Until):
		default:
			selected = append(selected, x)
		}
	}
	if len(selected) == 0 {
		// Nothing to replay; a flow that is not loaded is more likely a
		// mistake in its id than a flow without failures.
		var unknown *engine.NotFoundError
		if _, err := p.flow(flow); errors.As(err, &unknown) {
			return nil, false, badReplay("%s", err.Error())
		}
	}
	if len(selected) > req.Limit {
		selected, more = selected[:req.Limit], true
	}
	for _, x := range selected {
		plans = append(plans, p.plan(x))
	}
	return plans, more, nil
}

// historyReason says why a state could not be read.
func historyReason(err error) string {
	switch {
	case errors.Is(err, ErrHistoryExpired):
		return "it is older than the history that is kept"
	case errors.Is(err, ErrHistoryNotFound):
		return "it is not in the history"
	}
	return err.Error()
}

// flow returns what is known of flow id, asking for it once.
func (p *replayPlanner) flow(id string) (*replayFlow, error) {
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

// verdict says why the last execution x of a message makes a replay of it
// unnecessary or unsafe; "" when it can be replayed.
func (p *replayPlanner) verdict(x *replayExecution) string {
	req := p.req
	switch {
	case x.end == nil && !x.first.Time.Before(p.env.started):
		return "its execution is still in progress"
	case x.end == nil:
		if !req.Incomplete && !req.Force {
			return "its last execution was interrupted (it has no end): replay it with incomplete"
		}
	case x.end.Status == history.StatusExchangeCompleted:
		if !req.Force {
			if x.first.Status == history.StatusReplayed {
				return "it was replayed already, and that completed"
			}
			return "its last execution completed"
		}
	case x.end.Status == history.StatusExchangeHandled:
		if req.Status != "handled" && !req.Force {
			return "an error route handled its failure: replay it with status handled"
		}
	}
	return ""
}

// plan plans the replay of the message of execution x.
func (p *replayPlanner) plan(x *replayExecution) plannedReplay {
	it := ReplayItem{MessageID: x.messageID, Flow: x.flow, FailedAt: x.failedAt(), Time: x.when()}
	skip := func(format string, args ...any) plannedReplay {
		it.Skipped = fmt.Sprintf(format, args...)
		return plannedReplay{item: it}
	}
	fail := func(format string, args ...any) plannedReplay {
		it.Error = fmt.Sprintf(format, args...)
		return plannedReplay{item: it}
	}
	if why := p.verdict(x); why != "" {
		return skip("%s", why)
	}
	fl, err := p.flow(x.flow)
	if err != nil {
		var unknown *engine.NotFoundError
		if errors.As(err, &unknown) {
			return skip("flow %s is not loaded", x.flow)
		}
		return skip("flow %s cannot take it now: %s", x.flow, err.Error())
	}
	if fl.State != Started {
		return skip("flow %s is %s", x.flow, fl.State)
	}
	if fl.Queued != nil {
		if queue := fl.Queued(x.messageID); queue != "" {
			return skip("queue %s still holds it and delivers it again", queue)
		}
	}

	at, state, err := p.entry(x, fl)
	if err != nil {
		return fail("%s", err.Error())
	}
	it.Step, it.After, it.State = at.Step, at.After, state
	pos, err := fl.Locate(at.Step)
	if err != nil {
		return fail("%s", err.Error())
	}
	if at.After && len(pos.Node.Next) > 1 {
		return fail("step %s has %d outbound links: the message cannot continue after it; name the first step of a branch with from", at.Step, len(pos.Node.Next))
	}
	if x.version != fl.Version {
		it.Warnings = append(it.Warnings, fmt.Sprintf("flow version %s -> %s", versionOrNone(x.version), versionOrNone(fl.Version)))
	}
	if n := len(pos.Routers); n > 0 {
		w := fmt.Sprintf("step %s is in a branch of router %s: it continues to the end of that branch only", at.Step, pos.Routers[n-1])
		if pos.Gathered {
			w += ", and its outcome is not gathered"
		}
		it.Warnings = append(it.Warnings, w)
	}
	if pos.ErrorRoute != "" {
		it.Warnings = append(it.Warnings, fmt.Sprintf("step %s is in the error route of %s: a failure there is not handled", at.Step, pos.ErrorRoute))
	}
	if pos.Detached {
		it.Warnings = append(it.Warnings, fmt.Sprintf("step %s is in an observer chain: only that chain runs", at.Step))
	}

	st, err := p.h.Message(state)
	switch {
	case errors.Is(err, ErrHistoryExpired):
		return skip("state %s is older than the history that is kept", state)
	case err != nil:
		return fail("state %s: %s", state, historyReason(err))
	case len(st.Incomplete) > 0:
		return fail("state %s lacks values the history did not store (%s): the message cannot be put together", state, strings.Join(st.Incomplete, ", "))
	}
	plan := plannedReplay{item: it, run: true, at: at, msg: st.Message, note: p.req.note(),
		cause: fmt.Sprintf("replay of execution %s (%s)", x.id, x.outcome())}
	p.req.override(plan.msg)
	if x.first.Status == history.StatusReceived && x.id != state {
		// What the flow received: an error handler may want it back.
		if entry, err := p.h.Message(x.id); err == nil && len(entry.Incomplete) == 0 {
			plan.original = entry.Message
		}
	}
	return plan
}

func versionOrNone(v string) string {
	if v == "" {
		return "(none)"
	}
	return v
}

// entry decides where the message of x enters its flow and from which state
// it is put together.
func (p *replayPlanner) entry(x *replayExecution, fl *replayFlow) (engine.EntryPoint, string, error) {
	req := p.req
	switch {
	case p.state != nil:
		if req.From != "" {
			return engine.EntryPoint{Step: req.From, After: req.After}, p.state.ID, nil
		}
		at, state, err := continueFrom(*p.state, fl, true)
		if err == nil && req.After {
			at.After = true // a state in which a step failed: go on after that step
		}
		return at, state, err
	case req.From != "":
		t := p.reached(x)
		switch {
		case t == nil:
			return engine.EntryPoint{}, "", fmt.Errorf("the message did not get to step %s on its way to where it is now", req.From)
		case req.After:
			return engine.EntryPoint{Step: req.From, After: true}, t.ID, nil
		case t.Parent == "":
			return engine.EntryPoint{}, "", fmt.Errorf("the history has no state of the message before step %s", req.From)
		}
		return engine.EntryPoint{Step: req.From}, t.Parent, nil
	}
	if f := x.failure(); f != nil {
		if f.Parent == "" {
			return engine.EntryPoint{}, "", fmt.Errorf("the history has no state of the message before step %s", f.Step)
		}
		return engine.EntryPoint{Step: f.Step}, f.Parent, nil
	}
	if x.end != nil && x.end.Status == history.StatusExchangeCompleted {
		return continueFrom(x.first, fl, false) // forced: once more from where the execution started
	}
	// No step failed: it was interrupted, or stopped. It continues from the
	// last state that was recorded.
	return continueFrom(*x.last, fl, false)
}

// reached returns the transition of the step the request names as from, the
// last time the message went through it on its way to where it is now: in
// its last execution x, or in the one that x continued (as a replay or a
// resumed redelivery does), and so on back. nil if it never got there.
func (p *replayPlanner) reached(x *replayExecution) *HistoryTransition {
	for hops := 0; x != nil && hops < 64; hops++ {
		if x.from != nil {
			return x.from
		}
		if s := x.first.Status; (s != history.StatusReplayed && s != history.StatusResumed) || x.first.Parent == "" {
			return nil
		}
		parent, err := p.h.Get(x.first.Parent)
		if err != nil {
			return nil
		}
		x = p.execs[parent.Exec]
	}
	return nil
}

// continueFrom says where a message that was last in the state of t goes on,
// and from which state: after a step that completed, at a step that failed
// (with the message as it was before; exact: as it is in that very state),
// along the link a router sent it.
func continueFrom(t HistoryTransition, fl *replayFlow, exact bool) (engine.EntryPoint, string, error) {
	before := func() (engine.EntryPoint, string, error) {
		if exact {
			return engine.EntryPoint{Step: t.Step}, t.ID, nil
		}
		if t.Parent == "" {
			return engine.EntryPoint{}, "", fmt.Errorf("the history has no state of the message before step %s", t.Step)
		}
		return engine.EntryPoint{Step: t.Step}, t.Parent, nil
	}
	switch t.Status {
	case history.StatusReceived, history.StatusReleased:
		return engine.EntryPoint{Step: t.Step, After: true}, t.ID, nil
	case history.StatusReplayed, history.StatusResumed:
		return engine.EntryPoint{Step: t.Step, After: t.Link >= 0}, t.ID, nil
	case history.StatusFailed:
		return before()
	case history.StatusCompleted:
		if t.Kind == flowdef.Router {
			return before() // the router chose its routes; it chooses them again
		}
		return engine.EntryPoint{Step: t.Step, After: true}, t.ID, nil
	case history.StatusRouted:
		pos, err := fl.Locate(t.Step)
		if err != nil {
			return engine.EntryPoint{}, "", err
		}
		if t.Link < 0 || t.Link >= len(pos.Node.Next) {
			return engine.EntryPoint{}, "", fmt.Errorf("router %s no longer has the link %d the message went along", t.Step, t.Link)
		}
		return engine.EntryPoint{Step: pos.Node.Next[t.Link].ID}, t.ID, nil
	}
	return engine.EntryPoint{}, "", fmt.Errorf("the message was last %s at step %s: where it goes on from there is not known; say it with from", t.Status, t.Step)
}

// Replay replays the messages req selects and reports what happened to
// each; with DryRun it reports what it would replay. flows returns the runner
// of a flow that is loaded; it is asked again for every message, so that a
// flow that was reloaded meanwhile is found as it is now.
//
// Messages are replayed one after the other, each through its flow as any
// other message of it (see engine.Runner.Replay). A message keeps its
// Message-Id: it is the same message that continues, and its history shows
// the execution that failed and the replay under that one id.
//
// A message is not replayed when its last execution completed (unless Force),
// is still in progress, or was interrupted (unless Incomplete); when a durable
// queue still holds it and delivers it again; when its flow is not loaded or
// not started; and when the state it would continue from is no longer kept.
// A state the history stored without one of its values is refused.
//
// The error is ErrNoHistory, a *ReplayRequestError, or that of reading the
// history. One Replay runs at a time.
func (r *Runtime) Replay(ctx context.Context, flows func(id string) (*engine.Runner, error), req ReplayRequest) (*ReplayReport, error) {
	if r.history == nil {
		return nil, ErrNoHistory
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// One at a time: a second request finds what the first one did.
	r.replayMu.Lock()
	defer r.replayMu.Unlock()
	env := replayEnv{started: r.started, flow: func(id string) (*replayFlow, error) {
		runner, err := flows(id)
		if err != nil {
			return nil, err
		}
		return r.replayFlow(runner), nil
	}}
	plans, more, err := planReplay(ctx, r.History(), env, req)
	if err != nil {
		return nil, err
	}
	report := &ReplayReport{DryRun: req.DryRun, More: more, Items: make([]ReplayItem, len(plans))}
	timeout := time.Duration(req.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = ReplayDefaultTimeout
	}
	for i, plan := range plans {
		it := plan.item
		if plan.run && !req.DryRun {
			r.replayOne(ctx, flows, plan, timeout, &it)
		}
		report.Items[i] = it
	}
	return report, nil
}

// replayOne runs one planned replay and notes its outcome in it.
func (r *Runtime) replayOne(ctx context.Context, flows func(id string) (*engine.Runner, error), plan plannedReplay, timeout time.Duration, it *ReplayItem) {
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
	res, err := runner.Replay(one, plan.at, plan.msg, engine.ReplayOptions{Original: plan.original, Cause: plan.cause, Note: plan.note})
	var refused *engine.ReplayRefused
	var se *engine.StepError
	state := func(m Message) string { s, _ := m[message.State].(string); return s }
	switch {
	case errors.As(err, &refused):
		it.Error = err.Error() // nothing ran
		return
	case errors.Is(err, engine.ErrReplayPending):
		it.Outcome = ReplayPending
		return
	case err != nil:
		it.Outcome, it.Error = ReplayFailed, shortError(err)
		if errors.As(err, &se) {
			it.NewState = state(se.Message)
		}
	case res != nil && res.Err != nil:
		it.Outcome, it.Error = ReplayHandled, shortError(res.Err)
	default:
		it.Outcome = ReplayCompleted
	}
	if res != nil {
		if s := state(res.Message); s != "" {
			it.NewState = s
		}
		if n := len(res.Trail) - 1; n > 0 { // without the entry of the replay itself
			it.Steps = n
		}
	}
}

// shortError is the text of err, at most 500 characters.
func shortError(err error) string {
	text := err.Error()
	if len(text) > 500 {
		text = text[:500] + "…"
	}
	return text
}

// replayFlow describes the flow of runner for the planner.
func (r *Runtime) replayFlow(runner *engine.Runner) *replayFlow {
	fl := &replayFlow{Version: runner.Version(), State: runner.State(), Locate: runner.Locate}
	input, _ := runner.LocalChannels()
	name, ok := strings.CutPrefix(input, "queue:")
	if !ok || !r.DurableQueue(name) {
		return fl
	}
	// What the queue holds is read once per request, when first asked.
	var pending map[string]bool
	loaded := false
	fl.Queued = func(messageID string) string {
		if !loaded {
			pending, loaded = r.channels.Queue(name).PendingMessageIDs(), true
		}
		if pending[messageID] {
			return name
		}
		return ""
	}
	return fl
}
