package engine

import (
	"context"
	"reflect"
	"sync"
	"time"

	flowdef "dif/flows/definition"
	stepdef "dif/steps/definition"
)

// processorStopTimeout bounds how long the stop hooks (stepdef.Stopper) of a
// flow's processors may take together when a run of the flow ends.
const processorStopTimeout = 10 * time.Second

// stopHook is a processor of a flow that has a stop hook, with the id of the
// (first) step that has it.
type stopHook struct {
	step    string
	stopper stepdef.Stopper
}

// stoppers returns the processors of f that are stepdef.Stoppers, each once,
// even when several steps share it.
func stoppers(f *flowdef.Flow) []stopHook {
	var found []stopHook
	seen := map[any]bool{}
	walkNodes(f, func(n *flowdef.Node) {
		s, ok := n.Processor.(stepdef.Stopper)
		if !ok {
			return
		}
		// Only a pointer identifies a shared processor; hashing another
		// value could panic on a field that is not comparable.
		if v := reflect.ValueOf(s); v.Kind() == reflect.Pointer {
			key := v.Pointer()
			if seen[key] {
				return
			}
			seen[key] = true
		}
		found = append(found, stopHook{step: n.ID, stopper: s})
	})
	return found
}

// stopProcessors calls the stop hook of every processor of the flow that has
// one, all at once, and waits until they have returned or timeout has passed,
// or deadline, when it is set and comes first: the deadline of a caller of
// StopContext, so the hooks are told to stop when that caller gives up. A
// failing hook is logged and does not keep the others from running. A hook
// that ignores its context is left behind when the bound passes; it no longer
// logs after stopProcessors has returned.
func (r *Runner) stopProcessors(ctx context.Context, timeout time.Duration, deadline time.Time) {
	hooks := stoppers(r.flow)
	if len(hooks) == 0 {
		return
	}
	if !deadline.IsZero() {
		timeout = max(min(timeout, time.Until(deadline)), 0)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	logger := stepdef.Logger(ctx)

	var (
		mu        sync.Mutex // guards abandoned and serializes the log writes of the hooks
		abandoned bool
		wg        sync.WaitGroup
	)
	report := func(step string, err error) {
		mu.Lock()
		defer mu.Unlock()
		if !abandoned {
			logger.Warn("step did not stop cleanly", stepdef.LogStep, step, stepdef.ErrorAttr(err))
		}
	}
	for _, h := range hooks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := h.stopper.Stop(ctx); err != nil {
				report(h.step, err)
			}
		}()
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		select {
		case <-done: // they all returned just in time
			return
		default:
		}
		mu.Lock()
		abandoned = true
		mu.Unlock()
		logger.Warn("processors did not stop in time", stepdef.Millis("timeout_ms", timeout))
	}
}
