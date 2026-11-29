package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

// A replay does not run a flow again from its source with the message it
// once received. It puts a message back together as it was in some state, and
// lets it continue from there: at a step, or after one. What ran before that
// point is not run again. The execution that follows is a new one; with a
// history its first transition has the state the message was put together
// from as its parent, so that it is a branch of what happened, and nothing
// that was recorded changes.

// EntryPoint is where a message enters a flow that the flow does not receive
// at its source: at Step, which then runs first, or with After after it, at
// the step its outbound link leads to.
type EntryPoint struct {
	Step  string
	After bool
}

// String returns the entry point as text: "at charge" or "after enrich".
func (e EntryPoint) String() string {
	if e.After {
		return "after " + e.Step
	}
	return "at " + e.Step
}

// Position is where a step is in its flow.
type Position struct {
	Node *flowdef.Node
	// Via is the step whose outbound link ViaLink leads to Node; nil for the
	// source and for the first step of an error route or an observer chain.
	Via     *flowdef.Node
	ViaLink int
	// Routers are the ids of the routers the step is in a branch of,
	// outermost first. A router ends the path it is on: what is entered in
	// one of its branches runs to the end of that branch only.
	Routers []string
	// Gathered: one of those routers gathers the outcomes of its branches
	// (see stepdef.Gatherer), which a message entered in a branch never is.
	Gathered bool
	// ErrorRoute is the id of the error handler whose route the step is in;
	// "" if it is in none.
	ErrorRoute string
	// Compensate is the id of the compensation route the step is in;
	// "" if it is in none.
	Compensate string
	// Detached: the step is in an observer chain (after or onError).
	Detached bool
}

// ReplayOptions say how a message that enters a flow at an EntryPoint is
// treated.
type ReplayOptions struct {
	// Original is the message as its flow once received it: the body and the
	// headers an error handler with UseOriginalMessage restores. Without it
	// they are those of the message that enters.
	Original message.Message
	// Cause says why the message continues here and Note what was changed in
	// it, keys only. Both are recorded with the first transition, as its note.
	Cause string
	Note  string
	// Resumed: the engine continues a delivery by itself (StatusResumed); else
	// someone asked for the replay (StatusReplayed).
	Resumed bool
}

// ErrReplayPending is returned by Runner.Replay when the flow took the
// message, but its outcome was not there before the context of the call was
// done. The replay goes on.
var ErrReplayPending = errors.New("replay accepted; outcome not known yet")

// ReplayRefused is the error of a Replay that the flow did not take: nothing
// ran and nothing was recorded. It reads as the error it wraps.
type ReplayRefused struct{ Err error }

func (e *ReplayRefused) Error() string { return e.Err.Error() }
func (e *ReplayRefused) Unwrap() error { return e.Err }

// StepNotFoundError is returned for a step id a flow does not have, with the
// ids of its steps that look like it.
type StepNotFoundError struct {
	Flow, Step  string
	Suggestions []string
}

func (e *StepNotFoundError) Error() string {
	text := fmt.Sprintf("step %s not found", e.Step)
	if e.Flow != "" {
		text = fmt.Sprintf("step %s not found in flow %s", e.Step, e.Flow)
	}
	if len(e.Suggestions) > 0 {
		text += ". Do you mean: " + strings.Join(e.Suggestions, ", ") + "?"
	}
	return text
}

// isRouter reports whether the path a step is on ends at it: its processor
// sends the message along its links itself.
func isRouter(n *flowdef.Node) bool {
	switch n.Processor.(type) {
	case stepdef.RouterProcessor, stepdef.Looper:
		return true
	}
	return n.Kind == flowdef.Router || len(n.Next) > 1
}

// Locate finds step in the graph of f: on the path from the source, in a
// branch of a router, in an observer chain or in the route of an error
// handler. A step that several links lead to is reported as it is reached
// first. An unknown step is a *StepNotFoundError.
func Locate(f *flowdef.Flow, step string) (Position, error) {
	if f == nil || f.Source == nil {
		return Position{}, errors.New("the flow has no source")
	}
	var (
		found bool
		pos   Position
		ids   []string
		seen  = map[*flowdef.Node]bool{}
		walk  func(n, via *flowdef.Node, link int, at Position)
	)
	walk = func(n, via *flowdef.Node, link int, at Position) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		ids = append(ids, n.ID)
		if n.ID == step && !found {
			found, pos = true, at
			pos.Node, pos.Via, pos.ViaLink = n, via, link
			pos.Routers = slices.Clone(at.Routers)
		}
		inner := at
		if isRouter(n) {
			inner.Routers = append(slices.Clone(at.Routers), n.ID)
			if _, ok := n.Processor.(stepdef.Gatherer); ok {
				inner.Gathered = true
			}
		}
		for i, next := range n.Next {
			walk(next, n, i, inner)
		}
		observer := at
		observer.Detached = true
		for _, after := range n.After {
			walk(after, nil, 0, observer)
		}
		for _, onErr := range n.OnError {
			walk(onErr, nil, 0, observer)
		}
		if n.Compensate != nil && n.Compensate.Route != nil {
			compAt := Position{Compensate: n.Compensate.ID}
			walk(n.Compensate.Route, nil, 0, compAt)
		}
	}
	walk(f.Source, nil, 0, Position{})
	for _, h := range f.ErrorHandlers() {
		walk(h.Route, nil, 0, Position{ErrorRoute: h.ID})
	}
	if !found {
		return Position{}, &StepNotFoundError{Flow: f.ID, Step: step, Suggestions: suggest(step, ids)}
	}
	return pos, nil
}

// firstState is how an execution starts that the flow did not receive.
type firstState struct{ status, note string }

// entry is an EntryPoint resolved in a flow: the step the message runs
// through first, and the link that leads to it.
type entry struct {
	at     EntryPoint
	pos    Position
	source bool          // it enters at the source: the flow runs from its start
	via    *flowdef.Node // the step whose link is checked before target; nil: none
	link   int
	target *flowdef.Node // the first step to run; nil: the path ended before it
	bare   bool          // in an error route or an observer chain: no error handler takes a failure
	opts   ReplayOptions
}

// resolveEntry finds where a message that enters f at at goes first.
func resolveEntry(f *flowdef.Flow, at EntryPoint) (*entry, error) {
	pos, err := Locate(f, at.Step)
	if err != nil {
		return nil, err
	}
	e := &entry{at: at, pos: pos, bare: pos.ErrorRoute != "" || pos.Compensate != "" || pos.Detached}
	switch {
	case at.After:
		if len(pos.Node.Next) > 1 {
			return nil, fmt.Errorf("step %s has %d outbound links: a message cannot continue after it; enter at the first step of one of its branches", at.Step, len(pos.Node.Next))
		}
		e.via = pos.Node
		if len(pos.Node.Next) == 1 {
			e.target = pos.Node.Next[0]
		}
	case pos.Node == f.Source:
		e.source = true
	default:
		e.via, e.link, e.target = pos.Via, pos.ViaLink, pos.Node
	}
	return e, nil
}

// RunFrom passes msg through f from at instead of from its source, and
// returns the outcome as Run does. msg is the message as it is to enter: put
// together from a state of the history, or made by the caller.
//
// What a flow does to a message it receives is not done again: its variables
// and its OriginalBody stay as they are, its trail goes on (with "replay:" and
// the step, or "resume:"), and the input contract is not checked. Only a
// message that enters at the source is received as any other. The link that
// leads to the first step is checked, and so is the output contract. A step
// in a branch of a router runs to the end of that branch: the router is not
// there to gather its outcome or to run what follows it. In an error route or
// an observer chain a failure is the outcome, as it is there.
//
// Nobody waits for a reply: a return step replies to no one.
func RunFrom(ctx context.Context, f *flowdef.Flow, at EntryPoint, msg message.Message, o ReplayOptions) (*Result, error) {
	e, err := resolveEntry(f, at)
	if err != nil {
		return nil, err
	}
	e.opts = o
	return runFrom(ctx, f, e, msg, nil, nil, nil)
}

// runFrom is RunFrom with the step observer, the history recording and the
// tap of the execution; each may be nil. The tap hears nothing of the message
// being put back (replayed, resumed), only of the steps that then run.
func runFrom(ctx context.Context, f *flowdef.Flow, e *entry, msg message.Message, stepObs *stepObserver, hist *recording, tap *tapRef) (*Result, error) {
	if msg == nil {
		msg = message.Message{}
	}
	msg.EnsureIdentity()
	delete(msg, message.WireHeaders)
	delete(msg, message.ExchangePattern) // nobody waits for it
	delete(msg, message.Redelivery)
	first := &firstState{status: StatusReplayed, note: e.opts.Cause}
	word := "replay"
	if e.opts.Resumed {
		first.status, word = StatusResumed, "resume"
	}
	if e.opts.Note != "" {
		if first.note != "" {
			first.note += "; "
		}
		first.note += e.opts.Note
	}
	r := newRun(ctx, f, word+":"+e.at.Step, nil, stepObs, hist, tap)
	addTrail(msg, word+":"+e.at.Step)

	var res *Result
	var err error
	if e.source {
		r.first = first
		res, err = r.flow(r.ctx, f, msg) // received as any other message, the input contract included
	} else {
		if hasOriginalMessageHandler(f) {
			orig := e.opts.Original
			if orig == nil {
				orig = msg
			}
			r.origBody = snapshotValue(orig[message.Body])
			r.origHeaders = snapshotUserHeaders(orig)
			r.hasOrig = true
		}
		r.detached = e.pos.Detached
		link := -1
		if e.at.After {
			link = 0
		}
		hist.beginAt(e.pos.Node, first.status, link, first.note, msg)
		res, err = r.along(r.ctx, e.via, e.link, e.target, msg, e.bare)
	}
	hist.settle(res, err)
	return res, checkOutput(ctx, f, res, err)
}

// Replay hands msg to the running flow to continue at at (see RunFrom) and
// waits for the outcome. The message goes through the flow's inbox as any
// other: it waits for its turn, counts as a message of the flow, is recorded
// and observed, and a forced stop aborts it. A flow that is not started
// refuses it, and so does a step the flow does not have.
//
// A replay the flow did not take fails with a *ReplayRefused: the flow is not
// started, it has no such step, or ctx was done before it took the message.
// When ctx is done after that, Replay returns ErrReplayPending and the replay
// goes on.
func (r *Runner) Replay(ctx context.Context, at EntryPoint, msg message.Message, o ReplayOptions) (*Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	e, err := resolveEntry(r.flow, at)
	if err != nil {
		return nil, &ReplayRefused{err}
	}
	e.opts = o
	if msg == nil {
		msg = message.Message{}
	}
	type outcome struct {
		res *Result
		err error
	}
	done := make(chan outcome, 1) // the flow never waits for a caller that gave up
	env := envelope{msg: msg, entry: e, done: func(res *Result, err error) { done <- outcome{res, err} }}
	if err := r.sendAs(ctx, env, "replay"); err != nil {
		return nil, &ReplayRefused{err}
	}
	select {
	case out := <-done:
		return out.res, out.err
	case <-ctx.Done():
		return nil, fmt.Errorf("flow %s: %w", r.flow.ID, ErrReplayPending)
	}
}

// Locate finds step in the flow of the runner; see the function Locate.
func (r *Runner) Locate(step string) (Position, error) { return Locate(r.flow, step) }

// Version returns the version of the flow; "" if it has none.
func (r *Runner) Version() string { return r.flow.Version }
