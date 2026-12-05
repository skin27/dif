// Running the routes a router or looper chose, and detached observer chains.

package engine

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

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
