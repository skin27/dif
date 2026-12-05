// Running a message that a step passed on by itself (stepdef.Releaser).

package engine

import (
	"context"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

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
