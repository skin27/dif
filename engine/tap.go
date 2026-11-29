package engine

import (
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

// Tap receives the messages that leave the steps of the flows it is set on,
// and those that fail at a step: what makes every step a place another flow
// can subscribe to. It is apart from the Recorder: a flow without history can
// be tapped, and a flow that nobody taps pays for no copy.
//
// The engine tells the tap at exactly the places where the history records an
// output or a failure of a step:
//
//   - StatusReceived: the message entered the flow at its source;
//   - StatusCompleted: a step that is not a router ran;
//   - StatusRouted: a router sent the message along link, once per route;
//   - StatusReleased: a step passed on a message by itself;
//   - StatusFailed: the step failed, after its redeliveries.
//
// In router branches, parallel branches, error routes and detached chains
// too, and for the steps a replay or a resume runs. With a Recorder the
// message carries the state of that transition as its message.State.
type Tap interface {
	// Wants reports whether anybody wants what leaves, or fails at, step of
	// the flow with id flow. It is asked at every step of every message, so
	// it must cost next to nothing; Emit is called only when it says yes.
	Wants(flow, step string) bool
	// Emit hands over m, the message as it left step n of flow (or, with
	// StatusFailed, as it was when n failed with err). link is the outbound
	// link of a StatusRouted message, else -1. m is the flow's own message:
	// Emit copies what it keeps and never changes it. It is called on the
	// goroutines of the flow, possibly concurrently, and must not block.
	Emit(flow *flowdef.Flow, n *flowdef.Node, status string, link int, m message.Message, err error, at time.Time)
}

// tapRef is the Tap of a Runner with the flow it taps, in an atomic pointer.
// A nil *tapRef taps nothing: every method is safe to call on it and then
// does nothing, so an execution without a tap pays a nil check per step.
type tapRef struct {
	tap  Tap
	flow *flowdef.Flow
}

// SetTap makes t receive the messages that leave the steps of the flow, for
// the messages the runner takes from now on; nil stops it. Run, Trace and
// Debug are never tapped.
func (r *Runner) SetTap(t Tap) {
	if t == nil {
		r.tap.Store(nil)
		return
	}
	r.tap.Store(&tapRef{tap: t, flow: r.flow})
}

// left tells the tap that m left step n with status, or failed there with err.
func (t *tapRef) left(n *flowdef.Node, status string, m message.Message, err error) {
	if t == nil || !t.tap.Wants(t.flow.ID, n.ID) {
		return
	}
	t.tap.Emit(t.flow, n, status, -1, m, err, time.Now())
}

// completed tells the tap that step n ran and m is what comes out of it. A
// router that chose its routes has no output of its own: routed tells where
// its messages go (see history.Transition.Output, which says the same).
func (t *tapRef) completed(n *flowdef.Node, m message.Message) {
	if t == nil || n.Kind == stepdef.Router {
		return
	}
	t.left(n, StatusCompleted, m, nil)
}

// routed tells the tap that router n sends the messages of routes along
// their links, as recording.routes records them.
func (t *tapRef) routed(n *flowdef.Node, routes []stepdef.Route) {
	if t == nil || len(routes) == 0 || !t.tap.Wants(t.flow.ID, n.ID) {
		return
	}
	now := time.Now()
	for _, rt := range routes {
		if rt.Message == nil {
			continue // the engine refuses it
		}
		t.tap.Emit(t.flow, n, StatusRouted, rt.Next, rt.Message, nil, now)
	}
}
