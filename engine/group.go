package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	stepdef "dif/steps/definition"
)

// StartGroup initializes consumers first and activates only after all sources
// are ready. On failure it cancels only runners started by this attempt.
// Callers serialize lifecycle operations on the supplied stopped runners.
func StartGroup(ctx context.Context, runners []*Runner) (err error) {
	seen := map[string]bool{}
	for _, r := range runners {
		if r == nil {
			return fmt.Errorf("group contains a nil runner")
		}
		if seen[r.ID()] {
			return fmt.Errorf("duplicate flow id %q in startup group", r.ID())
		}
		seen[r.ID()] = true
		if r.State() != Stopped {
			return fmt.Errorf("flow %q must be stopped before group startup", r.ID())
		}
	}
	activate := make(chan struct{})
	ctx = stepdef.WithActivation(ctx, activate)
	started := []*Runner{}
	defer func() {
		if err == nil {
			return
		}
		for _, r := range started {
			r.Cancel()
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, r := range started {
			err = errors.Join(err, r.StopContext(cleanup))
		}
	}()
	for _, internal := range []bool{true, false} {
		for _, r := range runners {
			input, _ := r.LocalChannels()
			if (input != "") != internal {
				continue
			}
			started = append(started, r)
			if err := r.StartContext(ctx); err != nil {
				return fmt.Errorf("flow %q startup failed: %w", r.ID(), err)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, r := range runners {
		if r.SourceError() != nil {
			return fmt.Errorf("flow %q source failed during startup", r.ID())
		}
	}
	close(activate)
	return nil
}

func (e *Engine) requireGroup(group string) ([]*Runner, error) {
	if group != "" {
		if rs := e.GroupFlows(group); len(rs) > 0 {
			return rs, nil
		}
	}
	seen := map[string]bool{}
	var known []string
	for _, r := range e.runners() {
		if g := r.Group(); g != "" && !seen[g] {
			seen[g] = true
			known = append(known, g)
		}
	}
	return nil, &GroupNotFoundError{Group: group, Suggestions: suggest(group, known)}
}

// StartGroupByID starts all stopped flows in the named integration group using
// StartGroup's consumer-before-producer ordering and partial-start rollback,
// and resumes any paused flows in the group. Returns an error if the group
// does not exist or every flow in the group is already started.
func (e *Engine) StartGroupByID(ctx context.Context, group string) error {
	rs, err := e.requireGroup(group)
	if err != nil {
		return err
	}
	var stopped, paused []*Runner
	for _, r := range rs {
		switch r.State() {
		case Stopped:
			stopped = append(stopped, r)
		case Paused:
			paused = append(paused, r)
		}
	}
	if len(stopped) == 0 && len(paused) == 0 {
		return fmt.Errorf("cannot start: integration group %q is already started", group)
	}
	if len(stopped) > 0 {
		if err := StartGroup(ctx, stopped); err != nil {
			return err
		}
	}
	// Resume internal consumers before external producers.
	var errs []error
	for _, internal := range []bool{true, false} {
		for _, r := range paused {
			input, _ := r.LocalChannels()
			if (input != "") != internal {
				continue
			}
			if err := r.Resume(); err != nil {
				errs = append(errs, fmt.Errorf("flow %s: %w", r.ID(), err))
			}
		}
	}
	return errors.Join(errs...)
}

// PauseGroup pauses all started flows in the named integration group, pausing
// external producers before internal consumers.
func (e *Engine) PauseGroup(group string) error {
	rs, err := e.requireGroup(group)
	if err != nil {
		return err
	}
	var started []*Runner
	for _, r := range rs {
		if r.State() == Started {
			started = append(started, r)
		}
	}
	if len(started) == 0 {
		return fmt.Errorf("cannot pause: integration group %q has no started flows", group)
	}
	var errs []error
	for _, internal := range []bool{false, true} {
		for _, r := range started {
			input, _ := r.LocalChannels()
			if (input != "") != internal {
				continue
			}
			if err := r.Pause(); err != nil {
				errs = append(errs, fmt.Errorf("flow %s: %w", r.ID(), err))
			}
		}
	}
	return errors.Join(errs...)
}

// ResumeGroup resumes all paused flows in the named integration group,
// resuming internal consumers before external producers.
func (e *Engine) ResumeGroup(group string) error {
	rs, err := e.requireGroup(group)
	if err != nil {
		return err
	}
	var paused []*Runner
	for _, r := range rs {
		if r.State() == Paused {
			paused = append(paused, r)
		}
	}
	if len(paused) == 0 {
		return fmt.Errorf("cannot resume: integration group %q has no paused flows", group)
	}
	var errs []error
	for _, internal := range []bool{true, false} {
		for _, r := range paused {
			input, _ := r.LocalChannels()
			if (input != "") != internal {
				continue
			}
			if err := r.Resume(); err != nil {
				errs = append(errs, fmt.Errorf("flow %s: %w", r.ID(), err))
			}
		}
	}
	return errors.Join(errs...)
}

// StopGroup gracefully stops all non-stopped flows in the named integration
// group. External-source runners stop and drain first; internal-channel
// consumers stop afterward (upstream consumers before downstream consumers)
// so in-flight handoffs complete cleanly without spurious channel errors.
func (e *Engine) StopGroup(group string) error {
	rs, err := e.requireGroup(group)
	if err != nil {
		return err
	}
	var external, internal []*Runner
	for _, r := range rs {
		if r.State() == Stopped {
			continue
		}
		if input, _ := r.LocalChannels(); input == "" {
			external = append(external, r)
		} else {
			internal = append(internal, r)
		}
	}
	if len(external) == 0 && len(internal) == 0 {
		return fmt.Errorf("cannot stop: integration group %q is already stopped", group)
	}
	var errs []error
	if len(external) > 0 {
		if err := stopWave(external, false); err != nil {
			errs = append(errs, err)
		}
	}
	// Stop internal consumers in topological waves: any internal runner whose
	// input channel is not produced by another remaining internal runner stops
	// first. If a cycle remains, stop the remaining set together.
	remaining := internal
	for len(remaining) > 0 {
		produced := map[string]bool{}
		for _, r := range remaining {
			_, outputs := r.LocalChannels()
			for _, out := range outputs {
				produced[out] = true
			}
		}
		var wave, next []*Runner
		for _, r := range remaining {
			input, _ := r.LocalChannels()
			if !produced[input] {
				wave = append(wave, r)
			} else {
				next = append(next, r)
			}
		}
		if len(wave) == 0 {
			wave = remaining
			next = nil
		}
		if err := stopWave(wave, false); err != nil {
			errs = append(errs, err)
		}
		remaining = next
	}
	return errors.Join(errs...)
}

// ForceStopGroup immediately aborts all non-stopped flows in the named
// integration group. In-progress messages may be lost.
func (e *Engine) ForceStopGroup(group string) error {
	rs, err := e.requireGroup(group)
	if err != nil {
		return err
	}
	var active []*Runner
	for _, r := range rs {
		if r.State() != Stopped {
			active = append(active, r)
		}
	}
	if len(active) == 0 {
		return fmt.Errorf("cannot stop: integration group %q is already stopped", group)
	}
	return stopWave(active, true)
}

func stopWave(runners []*Runner, force bool) error {
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for _, r := range runners {
		wg.Add(1)
		go func(r *Runner) {
			defer wg.Done()
			var err error
			if force {
				err = r.ForceStop()
			} else {
				err = r.Stop()
			}
			if err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("flow %s: %w", r.ID(), err))
				mu.Unlock()
			}
		}(r)
	}
	wg.Wait()
	return errors.Join(errs...)
}
