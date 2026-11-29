package engine

import (
	"errors"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

// Statuses of a Transition.
const (
	StatusReceived           = "received"            // the message entered the flow at its source
	StatusReleased           = "released"            // a step passed on a message by itself (a stepdef.Releaser)
	StatusCompleted          = "completed"           // the step ran; for a router: it chose its routes
	StatusRouted             = "routed"              // a router sent the message along link Link
	StatusGathered           = "gathered"            // a router combined the outcomes of its routes
	StatusFailed             = "failed"              // the step failed, after Attempts tries
	StatusCaught             = "caught"              // error handler Step took the failure: the message as it enters the error route
	StatusReplayed           = "replayed"            // a replay made the message enter the flow at Step, or (Link 0) after it
	StatusResumed            = "resumed"             // a redelivered message continues after Step, where an execution before it got to
	StatusCompensating       = "compensating"        // compensation of Step started
	StatusCompensated        = "compensated"         // Step was compensated successfully
	StatusCompensationFailed = "compensation.failed" // compensation of Step failed

	// The end of an execution; the same texts as the exchange events.
	StatusExchangeCompleted      = string(stepdef.EventExchangeCompleted)
	StatusExchangeHandled        = string(stepdef.EventExchangeHandled)
	StatusExchangeFailed         = string(stepdef.EventExchangeFailed)
	StatusExchangeRolledBack     = "exchange.rolled_back"
	StatusExchangeRollbackFailed = "exchange.rollback_failed"
)

// maxJoins bounds the states a Transition names as joined.
const maxJoins = 256

// Transition is one thing that happened to a message in a flow: it was
// received, a step completed or failed, a router sent it along a link. Every
// transition makes a new state of the message; Parent is the state it was in.
//
// An execution is one run of a message through a flow, from the transition
// that received (or released, replayed or resumed) it to the one that ends
// its exchange. A router
// branch, a split part, an error route and a detached observer chain are part
// of the execution they start in.
type Transition struct {
	Flow *flowdef.Flow
	// Exec is the id of the first state of the execution; "" on the
	// transition that makes that first state.
	Exec string
	// Parent is the state the message was in: that of Before, and without
	// Before the state After carried.
	Parent string
	// Joins are the other states the message was made from: the outcomes a
	// router gathered, or the state of a reply from another flow. At most 256.
	Joins []string

	Step, Kind, URI string
	// Link is the index of the outbound link of a StatusRouted transition. On
	// a StatusReplayed or StatusResumed transition 0 says that the message
	// continues after Step, along its link, and -1 that it enters Step. Else -1.
	Link     int
	Status   string
	Time     time.Time // the start of the step
	Duration time.Duration

	Error, ErrorClass string // Error is at most 500 characters
	Handler           string // the id of the error handler that took the failure
	Attempts          int    // how often the step was tried
	Detached          bool   // in a detached route or observer chain
	// Note, on a StatusReplayed or StatusResumed transition: why the message
	// continues here, and the keys a replay changed. Never a value.
	Note string

	// Before is the message as it was before the transition and After the
	// message as it is now: what differs is what the transition changed.
	// Without Before, and not Full, it changed nothing. Full asks for the
	// whole of After to be recorded. Both are the flow's own messages: a
	// Recorder reads them during Record only and never keeps or changes them.
	Before message.Message
	After  message.Message
	Full   bool

	// The identity of the message of the execution, for a transition without
	// After: the end of an exchange.
	MessageID, CorrelationID, TraceID string
}

// Recorder stores the transitions of the messages of the flows it is set on:
// the message history. The engine knows nothing of how or where.
type Recorder interface {
	// Record stores t and returns the id of the state it makes; "" if it
	// stored nothing. The engine puts the id on the message as its
	// message.State, and it is the Parent of the next transition. Record is
	// called on the goroutines of the flow, possibly concurrently, and the
	// time it takes is time the message waits.
	Record(t Transition) string
}

// recorderRef lets a Runner hold a Recorder in an atomic pointer.
type recorderRef struct{ Recorder }

// SetRecorder makes rec record the transitions of the messages the runner
// processes from now on; nil stops it. Without a recorder a flow records
// nothing and its messages carry no state. Run, Trace and Debug never record.
func (r *Runner) SetRecorder(rec Recorder) {
	if rec == nil {
		r.recorder.Store(nil)
		return
	}
	r.recorder.Store(&recorderRef{rec})
}

// recording is the history of one execution. A nil *recording records
// nothing: every method is safe to call on it and then does nothing, so the
// engine pays for history only when it is on.
type recording struct {
	rec  Recorder
	flow *flowdef.Flow
	exec string           // the id of the first state; "" before begin
	last string           // the state the execution ended in, for end
	id   exchangeIdentity // of the message that started it, for end
}

// newRecording returns the recording of an execution of f, or nil if ref is.
func newRecording(ref *recorderRef, f *flowdef.Flow) *recording {
	if ref == nil {
		return nil
	}
	return &recording{rec: ref.Recorder, flow: f}
}

// stateOf returns the state m carries: the id of the last transition recorded for it.
func stateOf(m message.Message) string {
	s, _ := m[message.State].(string)
	return s
}

// image returns a copy of m to compare the message with after a step; nil
// when nothing is recorded.
func (h *recording) image(m message.Message) message.Message {
	if h == nil {
		return nil
	}
	return m.Copy()
}

// record stores t and puts the id of its state on the message.
func (h *recording) record(t Transition) string {
	if h.rec == nil {
		return ""
	}
	t.Flow, t.Exec = h.flow, h.exec
	id := h.rec.Record(t)
	if id != "" && t.After != nil {
		t.After[message.State] = id
	}
	return id
}

// begin records the first state of the execution: m, whole, as it enters the
// flow at source n (StatusReceived) or after step n, which released it
// (StatusReleased). Its parent is the state m arrived with.
func (h *recording) begin(n *flowdef.Node, status string, m message.Message) {
	h.beginAt(n, status, -1, "", m)
}

// beginAt is begin for an execution that a replay or a resume starts
// (StatusReplayed, StatusResumed): at step n (link -1) or after it (link 0),
// with a note. Its parent is the state m was put together from, a state of
// another execution: that is what makes it a branch of the history.
func (h *recording) beginAt(n *flowdef.Node, status string, link int, note string, m message.Message) {
	if h == nil {
		return
	}
	text := func(key string) string { s, _ := m[key].(string); return s }
	h.id = exchangeIdentity{text(message.MessageID), text(message.CorrelationID), text(message.TraceID)}
	h.exec = ""
	id := h.record(Transition{Parent: stateOf(m), Step: n.ID, Kind: n.Kind, URI: n.URI, Link: link, Status: status, Note: note, Time: time.Now(), After: m, Full: true})
	if id == "" {
		h.rec = nil // nothing is stored: an execution without its first state is not recorded at all
	}
	h.exec, h.last = id, id
}

// step records what step n did to a message: before is its image from before
// the step (nil: nothing changed) and after the message now. A message the
// step returned that carries another state than the one that went in, as the
// reply of another flow does, is joined.
func (h *recording) step(n *flowdef.Node, status string, before, after message.Message, full, detached bool, d time.Duration, err error, attempts int) {
	if h == nil {
		return
	}
	t := Transition{Parent: stateOf(after), Step: n.ID, Kind: n.Kind, URI: n.URI, Link: -1, Status: status,
		Time: time.Now().Add(-d), Duration: d, Attempts: attempts, Detached: detached, Before: before, After: after, Full: full}
	if before != nil {
		t.Parent = stateOf(before)
		if s := stateOf(after); s != "" && s != t.Parent {
			t.Joins = []string{s}
		}
	}
	if err != nil {
		t.Error, t.ErrorClass = truncate(err.Error(), maxErrorText), errorClass(err)
	}
	h.record(t)
}

// routes records that router n sends the messages of routes along their
// links, each compared with base: the message the router has, or its image.
// All share the state of base as their parent, also when a route's message is
// base itself and gets a new state.
func (h *recording) routes(n *flowdef.Node, base message.Message, routes []stepdef.Route, full, detached bool) {
	if h == nil || len(routes) == 0 {
		return
	}
	parent, now := stateOf(base), time.Now()
	for _, rt := range routes {
		if rt.Message == nil {
			continue // the engine refuses it
		}
		h.record(Transition{Parent: parent, Step: n.ID, Kind: n.Kind, URI: n.URI, Link: rt.Next, Status: StatusRouted,
			Time: now, Detached: detached || rt.Detached, Before: base, After: rt.Message, Full: full})
	}
}

// gathered records that router n combined the outcomes of its routes into
// after; before is its image from before that. The states the outcomes ended
// in are joined.
func (h *recording) gathered(n *flowdef.Node, before, after message.Message, outcomes []stepdef.Outcome) {
	if h == nil {
		return
	}
	t := Transition{Parent: stateOf(before), Step: n.ID, Kind: n.Kind, URI: n.URI, Link: -1, Status: StatusGathered,
		Time: time.Now(), Before: before, After: after}
	for _, o := range outcomes {
		m := o.Message
		var se *StepError
		if m == nil && errors.As(o.Err, &se) {
			m = se.Message
		}
		if s := stateOf(m); s != "" && s != t.Parent && len(t.Joins) < maxJoins {
			t.Joins = append(t.Joins, s)
		}
	}
	h.record(t)
}

// caught records that error handler eh took a failure: after is the message
// as it enters the error route, before its image from before the handler
// changed it.
func (h *recording) caught(eh *flowdef.ErrorHandler, before, after message.Message) {
	if h == nil {
		return
	}
	h.record(Transition{Parent: stateOf(before), Step: eh.ID, Kind: "error", Link: -1, Status: StatusCaught,
		Handler: eh.ID, Time: time.Now(), Before: before, After: after})
}

func targetJoins(targetState string) []string {
	if targetState == "" {
		return nil
	}
	return []string{targetState}
}

// compensating records that compensation of step n started, carrying the
// reconstructed post-step message state (after) as a snapshot. When h has no
// execution yet (manual rollback), this transition starts the execution.
func (h *recording) compensating(n *flowdef.Node, handler, parent, targetState string, after message.Message, note string) string {
	if h == nil {
		return ""
	}
	if h.exec == "" && after != nil && h.id.message == "" {
		text := func(key string) string { s, _ := after[key].(string); return s }
		h.id = exchangeIdentity{text(message.MessageID), text(message.CorrelationID), text(message.TraceID)}
	}
	id := h.record(Transition{
		Parent: parent, Joins: targetJoins(targetState),
		Step: n.ID, Kind: n.Kind, URI: n.URI, Link: -1,
		Status: StatusCompensating, Handler: handler, Note: note,
		Time: time.Now(), After: after, Full: true,
		MessageID: h.id.message, CorrelationID: h.id.correlation, TraceID: h.id.trace,
	})
	if h.exec == "" {
		if id == "" {
			h.rec = nil
		} else {
			h.exec = id
		}
	}
	if id != "" {
		h.last = id
	}
	return id
}

// compensated records that step n was compensated successfully.
func (h *recording) compensated(n *flowdef.Node, handler, parent, targetState string, d time.Duration, attempts int, after message.Message, note string) string {
	if h == nil {
		return ""
	}
	id := h.record(Transition{
		Parent: parent, Joins: targetJoins(targetState),
		Step: n.ID, Kind: n.Kind, URI: n.URI, Link: -1,
		Status: StatusCompensated, Handler: handler, Attempts: attempts, Note: note,
		Time: time.Now().Add(-d), Duration: d, After: after,
		MessageID: h.id.message, CorrelationID: h.id.correlation, TraceID: h.id.trace,
	})
	if id != "" {
		h.last = id
	}
	return id
}

// compensationFailed records that compensating step n failed.
func (h *recording) compensationFailed(n *flowdef.Node, handler, parent, targetState string, d time.Duration, attempts int, err error, note string) string {
	if h == nil {
		return ""
	}
	t := Transition{
		Parent: parent, Joins: targetJoins(targetState),
		Step: n.ID, Kind: n.Kind, URI: n.URI, Link: -1,
		Status: StatusCompensationFailed, Handler: handler, Attempts: attempts, Note: note,
		Time: time.Now().Add(-d), Duration: d,
		MessageID: h.id.message, CorrelationID: h.id.correlation, TraceID: h.id.trace,
	}
	if err != nil {
		t.Error, t.ErrorClass = truncate(err.Error(), maxErrorText), errorClass(err)
	}
	id := h.record(t)
	if id != "" {
		h.last = id
	}
	return id
}

// settle notes the state the execution ended in, from its outcome. It reads
// the message of the outcome, so it is called before a sender gets that.
func (h *recording) settle(res *Result, err error) {
	if h == nil {
		return
	}
	if res != nil && res.Rollback != nil {
		if res.Rollback.LastState != "" {
			h.last = res.Rollback.LastState
		}
		return
	}
	var se *StepError
	switch {
	case res != nil && res.Message != nil:
		if s := stateOf(res.Message); s != "" {
			h.last = s
		}
	case errors.As(err, &se):
		if s := stateOf(se.Message); s != "" {
			h.last = s
		}
	}
}

// end records how the execution ended: completed, handled by an error route,
// rolled back, or failed. It changes nothing in the message and reads none.
// An execution without this transition is in flight, or was interrupted.
func (h *recording) end(res *Result, err error, started time.Time) string {
	if h == nil || h.exec == "" {
		return ""
	}
	t := Transition{Parent: h.last, Link: -1, Status: StatusExchangeCompleted, Time: started, Duration: time.Since(started),
		MessageID: h.id.message, CorrelationID: h.id.correlation, TraceID: h.id.trace}
	cause := err
	switch {
	case res != nil && res.Rollback != nil:
		if res.Rollback.Failed > 0 {
			t.Status = StatusExchangeRollbackFailed
		} else {
			t.Status = StatusExchangeRolledBack
		}
		t.Note = res.Rollback.Note
	case err != nil:
		t.Status = StatusExchangeFailed
	case res != nil && res.Err != nil:
		t.Status, cause = StatusExchangeHandled, res.Err
	}
	if cause != nil {
		var se *StepError
		if errors.As(cause, &se) {
			t.Step, t.Handler, t.Attempts = se.Step, se.Handler, se.Attempts
			cause = se.Err
		}
		t.Error, t.ErrorClass = truncate(cause.Error(), maxErrorText), errorClass(cause)
	}
	id := h.record(t)
	if id != "" && res != nil && res.Rollback != nil {
		res.Rollback.LastState = id
	}
	return id
}
