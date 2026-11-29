package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	"dif/api"
	"dif/engine"
)

// The results of a reload, as /status shows them.
const (
	reloadOK         = "ok"
	reloadRejected   = "rejected"
	reloadRolledBack = "rolled-back"
)

// The stages of prepare, of a stageError.
const (
	stageResolve   = "resolve"   // reading, static validation, flow links
	stageLoad      = "load"      // stores and processor construction
	stagePolicy    = "policy"    // the policy does not grant the program
	stageConsumers = "consumers" // a local channel without a consumer
	stageTimeout   = "timeout"   // the startup budget ran out
)

// maxDeferrals is how often a reload is put off because the files changed
// while they were read, or one could not be opened, before it is decided on
// what was read.
const maxDeferrals = 3

// stopWait is how long the runners of the old generation get to stop after a
// forced drain cancelled them.
const stopWait = 5 * time.Second

// reloadStatus is the reload field of /status of a watching service: the
// generation that runs (1 is the one the service started with), and the time,
// result and error of the last load. Error never holds a value of a document.
type reloadStatus struct {
	Generation int    `json:"generation"`
	Time       string `json:"time"`
	Result     string `json:"result"`
	Error      string `json:"error,omitempty"`
}

// setReload records the result of a reload and returns the generation that
// runs; advance makes it the next one.
func (s *Service) setReload(result, problem string, advance bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	generation := s.reload.Generation
	if advance {
		generation++
	}
	s.reload = &reloadStatus{Generation: generation, Time: time.Now().UTC().Format(time.RFC3339), Result: result, Error: problem}
	return generation
}

// reloadError describes why a candidate was rejected without a value of its
// documents: the code, flow, step and option name of its first diagnostic and
// where it is, or else the stage that failed. The log has the error itself.
func reloadError(err error) string {
	var staged *stageError
	errors.As(err, &staged)
	ds := api.ErrorDiagnostics(err)
	if staged != nil && len(staged.diagnostics) > 0 {
		ds = staged.diagnostics
	}
	if len(ds) > 0 {
		d := ds[0]
		var b strings.Builder
		if d.File != "" {
			b.WriteString(d.File)
			if d.Line > 0 {
				fmt.Fprintf(&b, ":%d", d.Line)
			}
			b.WriteString(": ")
		}
		b.WriteString(d.Code)
		var about []string
		for _, part := range [][2]string{{"flow", d.Flow}, {"step", d.Step}, {"option", d.Option}} {
			if part[1] != "" {
				about = append(about, part[0]+" "+part[1])
			}
		}
		if len(about) > 0 {
			b.WriteString(": " + strings.Join(about, ", "))
		}
		if len(ds) > 1 {
			fmt.Fprintf(&b, " (and %d more)", len(ds)-1)
		}
		return b.String()
	}
	stage := ""
	if staged != nil {
		stage = staged.stage
	}
	switch stage {
	case stageTimeout:
		return "preparation timed out"
	case stagePolicy:
		return "policy check failed"
	case stageConsumers:
		return "local consumer check failed"
	case stageLoad:
		return "load failed"
	}
	if strings.HasPrefix(err.Error(), "static validation failed") {
		return "static validation failed"
	}
	return "input resolution failed"
}

// supervise runs until the service must stop: nil on termination, else the
// failure. With a watcher it also reloads the program when its files change,
// which leaves every other case of the select live while a candidate is
// prepared; without one those cases are nil and it waits once.
func (s *Service) supervise(ctx context.Context, current *generation, runtime *api.Runtime, monitorFailure <-chan error, stompServer *api.STOMPServer, stompDone <-chan struct{}, w *watcher) error {
	failures, detach := s.watchFailures(current.runners)
	defer func() { detach() }()
	var (
		changes   <-chan struct{} // nil while a candidate is prepared
		prepared  chan candidate  // non-nil while a candidate is prepared
		preparing context.Context // bounds its preparation by the startup budget
		abandon   = func() {}     // releases preparing
		expired   <-chan struct{} // preparing is done
		attempt   stamps          // the files the candidate is built from
		quiet     bool            // a rejected program tried again: say nothing when nothing changed
		began     time.Time       // when this reload started
		deferrals int             // how often this reload was put off
		rejection string          // the error of the last rejection
		watched   = func() []string { return nil }
		resume    <-chan struct{}
	)
	if w != nil {
		watching, stop := context.WithCancel(ctx)
		stopped := make(chan struct{})
		go func() { defer close(stopped); w.run(watching) }()
		defer func() { stop(); <-stopped }()
		changes, resume, watched = w.changes, w.changes, w.documents
	}
	defer func() { abandon() }()
	for {
		var result candidate
		select {
		case <-ctx.Done():
			return nil
		case <-runtime.Failed():
			return runtime.Err()
		case err := <-failures:
			return err
		case <-monitorFailure:
			return errors.New("monitor listener failed")
		case <-stompDone:
			return fmt.Errorf("STOMP listener failed: %w", stompServer.Err())
		case <-changes:
			fingerprint, again, ok := w.begin()
			if !ok {
				continue
			}
			if deferrals == 0 {
				quiet, began = again, time.Now()
				if !quiet {
					s.logger.Info("reload started")
				}
			}
			attempt = fingerprint
			// Constructors may not support cancellation: bound the wait, and
			// never start what an abandoned preparation still builds.
			bounded, cancel := context.WithTimeout(ctx, duration(s.options.StartupTimeout))
			preparing, abandon = bounded, cancel
			built := make(chan candidate, 1)
			mode := resolveMode{allowEmpty: true, skipMissing: true, remote: current.remote}
			go func(ctx context.Context) { gen, err := s.prepare(ctx, mode); built <- candidate{gen, err} }(preparing)
			prepared, expired, changes = built, preparing.Done(), nil
			continue
		case result = <-prepared:
		case <-expired:
			result.err = context.DeadlineExceeded
		}
		timedOut := preparing.Err() != nil
		abandon()
		prepared, expired, changes = nil, nil, resume
		if ctx.Err() != nil {
			return nil // termination: the candidate is never started
		}
		if result.err != nil && timedOut {
			result.err = &stageError{stage: stageTimeout, err: fmt.Errorf("preparation exceeded the startup timeout: %w", result.err)}
		}
		// The files changed while they were read, or one could not be opened
		// (a writer holds it, or a rename is half done): look again before
		// deciding on a program nobody saved.
		now, readable := scanInputs(s.options, watched())
		moved := !readable || !slices.Equal(now, attempt)
		var pathErr *fs.PathError
		if (moved || errors.As(result.err, &pathErr)) && deferrals < maxDeferrals {
			if deferrals++; deferrals == 1 && !quiet {
				s.logger.Info("reload deferred")
			}
			w.retry()
			continue
		}
		deferrals = 0
		if result.err != nil {
			if text := result.err.Error(); !quiet || text != rejection {
				rejection = text
				s.setReload(reloadRejected, reloadError(result.err), false)
				s.logger.Warn("reload rejected", "error", text)
			}
			w.reject(!timedOut)
			continue
		}
		rejection = ""
		select {
		case err := <-failures:
			return err // of the flows that run: not something a reload hides
		default:
		}
		// What the candidate was built from, as later scans will see it.
		base, baseOK := scanInputs(s.options, result.gen.documents)
		detach()
		active, startErr, fatal := s.swap(ctx, current, result.gen)
		if fatal != nil {
			s.logger.Error("reload failed", "error", fatal.Error())
			return fatal
		}
		if ctx.Err() != nil {
			return nil // termination during the swap: the shutdown drains what is left
		}
		failures, detach = s.watchFailures(active.runners)
		if startErr != nil {
			s.setReload(reloadRolledBack, "start failed", false)
			s.logger.Warn("reload rolled back", "error", startErr.Error())
			w.reject(false)
			continue
		}
		added, removed, kept := compareFlows(current.runners, active.runners)
		generation := s.setReload(reloadOK, "", true)
		s.logger.Info("reload completed", "generation", generation, "flows", len(active.runners), "added", added, "removed", removed, "kept", kept, "duration_ms", time.Since(began).Milliseconds())
		w.loaded(active.documents, base, baseOK && !moved)
		current = active
	}
}

// swap replaces the running generation old by next, which is built: it drains
// old within the shutdown budget and starts next. It returns the generation
// that runs afterwards: next, or old when next did not start (startErr) and
// old was started again. fatal is set when nothing runs any more: old did not
// stop, or did not start again. On termination (ctx) it starts nothing and
// returns no error: whatever it returns is stopped and can be drained again.
func (s *Service) swap(ctx context.Context, old, next *generation) (active *generation, startErr, fatal error) {
	s.mu.Lock()
	s.ready, s.swapping = false, true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.swapping = false
		s.mu.Unlock()
	}()
	budget, cancel := context.WithTimeout(context.Background(), duration(s.options.ShutdownTimeout))
	err := s.drainRunners(budget, old.runners, true)
	forced := budget.Err() != nil
	cancel()
	if forced {
		s.logger.Error("reload drain forced")
	} else if err != nil {
		s.logger.Warn("reload source cleanup failed")
	}
	// A cancelled runner stops when its processors return; the new flows need
	// its queues and ports, and a rollback needs it stopped.
	if !awaitStopped(old.runners, stopWait) {
		return old, nil, errors.New("reload: the running flows did not stop after a forced drain")
	}
	if ctx.Err() != nil {
		return old, nil, nil
	}
	s.setGeneration(next)
	if startErr = s.runtime.SyncViews(ctx, next.views); startErr == nil {
		startErr = s.startBounded(ctx, next.runners)
	}
	if startErr == nil {
		s.setReady()
		return next, nil, nil
	}
	// StartGroup stopped what it started of next. The runners of old all ran
	// before, so that they can be started again, and drained when stopped.
	s.setGeneration(old)
	if ctx.Err() != nil {
		return old, nil, nil
	}
	if err := s.runtime.SyncViews(ctx, old.views); err != nil {
		if ctx.Err() != nil {
			return old, nil, nil
		}
		return old, startErr, fmt.Errorf("reload: the new flows did not start (%v) and the previous views did not start again: %w", startErr, err)
	}
	if err := s.startBounded(ctx, old.runners); err != nil {
		if ctx.Err() != nil {
			return old, nil, nil
		}
		return old, startErr, fmt.Errorf("reload: the new flows did not start (%v) and the previous flows did not start again: %w", startErr, err)
	}
	s.setReady()
	return old, startErr, nil
}

// startBounded starts runners within the startup budget.
func (s *Service) startBounded(ctx context.Context, runners []*engine.Runner) error {
	starting, cancel := context.WithTimeout(ctx, duration(s.options.StartupTimeout))
	defer cancel()
	return s.startRunners(starting, runners)
}

func (s *Service) setReady() {
	s.mu.Lock()
	s.ready = true
	s.mu.Unlock()
}

// awaitStopped waits at most limit for runners that are stopping (or
// cancelled) to stop, and reports whether all did.
func awaitStopped(runners []*engine.Runner, limit time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	for _, r := range runners {
		r.StopContext(ctx)
	}
	for _, r := range runners {
		if r.State() != engine.Stopped {
			return false
		}
	}
	return true
}

// compareFlows counts the flows of next that old did not have, those of old
// that next does not have, and those in both, by id.
func compareFlows(old, next []*engine.Runner) (added, removed, kept int) {
	ids := map[string]bool{}
	for _, r := range old {
		ids[r.ID()] = true
	}
	for _, r := range next {
		if ids[r.ID()] {
			kept++
		} else {
			added++
		}
	}
	return added, len(old) - kept, kept
}
