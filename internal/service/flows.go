package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"dif/api"
	"dif/engine"
	stepdef "dif/steps/definition"
)

// ErrNotInstalled is the error of an operation on a flow id nothing is
// installed under.
var ErrNotInstalled = errors.New("flow is not installed")

// ErrStopping is the error of an operation that arrives while the service
// stops.
var ErrStopping = errors.New("service is stopping")

// The stages of an install besides those of prepare: the flow did not start,
// or the version it replaces did not stop.
const (
	stageStart = "start"
	stageStop  = "stop"
)

// minStopTimeout is the least time a flow gets to stop gracefully before what
// it is doing is cancelled.
const minStopTimeout = 100 * time.Millisecond

// flows are the installed flows of a gateway: each installed, replaced,
// started, stopped, paused, resumed and uninstalled on its own, in any order,
// in the runtime the service shares between them. Operations on one id are
// serialized; those on different ids run side by side.
//
// Locks, in this order: entry.op (held across a build, start or stop), then
// viewsMu, then mu (a leaf). The monitor may take mu under Service.mu; nothing
// here takes Service.mu.
type flows struct {
	svc     *Service // logger, options and work: read-only after Run set them
	runtime *api.Runtime
	policy  *api.Policy
	ctx     context.Context // lifetime; done once the service drains
	cancel  context.CancelFunc
	mu      sync.RWMutex   // entries, closing and the fields of an entry
	viewsMu sync.Mutex     // one SyncViews at a time
	ops     sync.WaitGroup // operations in flight
	entries map[string]*entry
	closing bool
}

// entry is a flow id of the registry. Until its first install succeeds it has
// no runner, and Get and List do not show it.
type entry struct {
	id string
	op sync.Mutex // serializes the operations on this id

	// Guarded by flows.mu; written only by the holder of op.
	runner  *engine.Runner
	dil     []byte         // the document it was installed from
	info    *api.FlowInfo  // its name, version and steps
	views   []api.ViewSpec // the views it declares
	input   string         // the local channel it consumes; "" for none
	failure string         // why its source (or a start) failed; "" otherwise
	run     int            // the token of its current run, for the failure watch
	cancel  context.CancelFunc
	removed bool

	unwatch func() // ends the failure watch of the current run; held by op
}

// FlowState is what the registry reports about an installed flow.
type FlowState struct {
	engine.FlowStatus
	Info    *api.FlowInfo // the flow as it was installed: name, version, steps
	Failure string        // why its source failed; "" otherwise
}

// InstallReport is the outcome of an install. Err is nil when the flow is
// installed and started; otherwise Stage says what failed.
type InstallReport struct {
	Flow        *api.FlowInfo    // nil when the document could not be prepared
	Stage       string           // "" on success; else resolve, policy, load, stop or start
	Diagnostics []api.Diagnostic // the problems found, with their flow, step and option where known
	Warnings    []string         // what the install tolerated, such as a flowlink target not installed yet
	Step        string           // the step a failure belongs to when no diagnostic says: the source for a start
	Err         error
}

// fail records that the install failed at stage with err, and the
// diagnostics err carries when ds is nil; it returns err.
func (r *InstallReport) fail(stage string, err error, ds []api.Diagnostic) error {
	if ds == nil {
		ds = api.ErrorDiagnostics(err)
	}
	r.Stage, r.Err, r.Diagnostics = stage, err, ds
	return err
}

func newFlows(s *Service, runtime *api.Runtime, policy *api.Policy) *flows {
	ctx, cancel := context.WithCancel(context.Background())
	return &flows{svc: s, runtime: runtime, policy: policy, ctx: ctx, cancel: cancel, entries: map[string]*entry{}}
}

// end ends the lifetime of the registry: what is in flight fails fast.
func (f *flows) end() { f.cancel() }

// acquire locks the operations on id and counts one in flight; release ends
// it. With create, an id without an entry gets one.
func (f *flows) acquire(id string, create bool) (*entry, error) {
	for {
		f.mu.Lock()
		if f.closing {
			f.mu.Unlock()
			return nil, ErrStopping
		}
		e := f.entries[id]
		if e == nil {
			if !create {
				f.mu.Unlock()
				return nil, ErrNotInstalled
			}
			e = &entry{id: id}
			f.entries[id] = e
		}
		f.ops.Add(1)
		f.mu.Unlock()
		e.op.Lock()
		f.mu.RLock()
		removed := e.removed
		f.mu.RUnlock()
		if !removed {
			return e, nil
		}
		e.op.Unlock()
		f.ops.Done()
		if !create {
			return nil, ErrNotInstalled
		}
	}
}

// release ends an operation acquire began. An entry that never got a runner
// is forgotten.
func (f *flows) release(e *entry) {
	f.mu.Lock()
	if e.runner == nil && !e.removed {
		e.removed = true
		delete(f.entries, e.id)
	}
	f.mu.Unlock()
	e.op.Unlock()
	f.ops.Done()
}

// interrupt cancels the start in flight on id, if there is one, so that a
// stop or uninstall does not wait for a source that is still activating.
func (f *flows) interrupt(id string) {
	f.mu.RLock()
	var cancel context.CancelFunc
	if e := f.entries[id]; e != nil {
		cancel = e.cancel
	}
	f.mu.RUnlock()
	if cancel != nil {
		cancel()
	}
}

// Install builds the flow of a DIL document with exactly one flow, whose id
// is id, and starts it in place of the flow installed under id, if any.
// timeout bounds stopping the flow it replaces. Until that flow is stopped,
// nothing touches it: when the document cannot be built it keeps running.
// When the new flow does not start, nothing stays installed under id.
func (f *flows) Install(id string, dil []byte, timeout time.Duration) *InstallReport {
	rep := &InstallReport{}
	if strings.TrimSpace(id) == "" {
		rep.fail(stageResolve, errors.New("flow id must not be empty"), nil)
		return rep
	}
	e, err := f.acquire(id, true)
	if err != nil {
		rep.Err = err
		return rep
	}
	defer f.release(e)
	began := time.Now()
	ctx, cancel := context.WithTimeout(f.ctx, duration(f.svc.options.StartupTimeout))
	defer cancel()
	r, views, input, err := f.build(ctx, e, dil, rep)
	if err != nil {
		f.svc.logger.Warn("install rejected", "flow_id", id, "stage", rep.Stage, "error", err.Error())
		return rep
	}
	// Only now is the installed version touched: it releases its ports and
	// queues before the new one takes them.
	old := e.runner
	if old != nil {
		e.stopWatch()
		if !stopRunner(old, timeout) {
			err := fmt.Errorf("flow %q: the installed version did not stop", id)
			rep.fail(stageStop, err, []api.Diagnostic{})
			f.svc.logger.Error("install failed", "flow_id", id, "stage", stageStop)
			return rep
		}
	}
	f.viewsMu.Lock()
	err = f.conflictingViews(e, views)
	if err == nil {
		f.mu.Lock()
		e.views = views
		f.mu.Unlock()
		err = f.runtime.SyncViews(ctx, f.viewUnion())
	}
	f.viewsMu.Unlock()
	if err == nil {
		if err = f.start(e, r); err != nil {
			rep.Step = rep.Flow.Source
		}
	}
	if err != nil {
		awaitStopped([]*engine.Runner{r}, stopWait)
		f.viewsMu.Lock()
		f.mu.Lock()
		e.removed = true
		delete(f.entries, id)
		f.mu.Unlock()
		if syncErr := f.runtime.SyncViews(f.ctx, f.viewUnion()); syncErr != nil {
			f.svc.logger.Warn("views not restored after a failed install", "error", syncErr.Error())
		}
		f.viewsMu.Unlock()
		rep.fail(stageStart, fmt.Errorf("flow %q did not start, and nothing is installed under its id: %w", id, err), []api.Diagnostic{})
		f.svc.logger.Error("install failed", "flow_id", id, "stage", stageStart, "error", err.Error())
		return rep
	}
	f.mu.Lock()
	e.runner, e.dil, e.info, e.input, e.failure = r, slices.Clone(dil), rep.Flow, input, ""
	e.run++
	run := e.run
	f.mu.Unlock()
	f.watch(e, r, run)
	for _, w := range rep.Warnings {
		f.svc.logger.Warn("install warning", "flow_id", id, "warning", w)
	}
	f.svc.logger.Info("flow installed", "flow_id", id, "replaced", old != nil, "duration_ms", time.Since(began).Milliseconds())
	return rep
}

// build prepares, checks and loads the flow of an install without touching
// what runs: the stopped runner, its views and the local channel it consumes.
func (f *flows) build(ctx context.Context, e *entry, dil []byte, rep *InstallReport) (*engine.Runner, []api.ViewSpec, string, error) {
	id, o := e.id, f.svc.options
	// An anonymous source: no path, so it cannot import a file.
	prepared, err := api.PrepareProgram(ctx, []api.ProgramSource{{Name: "flow " + id, Data: dil}}, api.ProgramLimits{MaxBytes: o.MaxBytes, Mapping: o.MappingLimits})
	if err != nil {
		return nil, nil, "", rep.fail(stageResolve, fmt.Errorf("static validation failed: %w", err), nil)
	}
	info := prepared.Info()
	if n := len(info.Flows); n != 1 {
		return nil, nil, "", rep.fail(stageResolve, fmt.Errorf("document has %d flows, expected one", n), nil)
	}
	rep.Flow = info.Flows[0].Flow
	if got := rep.Flow.ID; got != id {
		return nil, nil, "", rep.fail(stageResolve, fmt.Errorf("configured flow id %q does not match flow id %q", id, got), nil)
	}
	if ds := info.CheckPolicy(f.policy); len(ds) > 0 {
		return nil, nil, "", rep.fail(stagePolicy, fmt.Errorf("flow %q: the policy does not permit what it can do: %s", id, ds[0].String()), ds)
	}
	others := f.others(e)
	runners := make([]*engine.Runner, 0, len(others))
	consumers := map[string]bool{}
	for _, other := range others {
		runners = append(runners, other.runner)
		if other.input != "" {
			consumers[other.input] = true
		}
	}
	// Flows are installed one at a time, in any order: a flowlink to a flow
	// that is not installed yet waits on its queue until it is.
	existing := api.FlowBindings(runners)
	awaited := map[string]bool{}
	for _, target := range prepared.MissingFlowLinks(existing) {
		existing[target] = true
		awaited["queue:flowlink:"+target] = true
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("flowlink target %q is not installed", target))
	}
	loaded, err := prepared.Load(ctx, f.runtime, f.svc.onResult, existing)
	if err != nil {
		if f.ctx.Err() != nil {
			err = ErrStopping
		}
		return nil, nil, "", rep.fail(stageLoad, err, nil)
	}
	flow := loaded.Flows[0]
	flow.SetLogger(slog.NewLogLogger(f.svc.logger.With("flow_id", id).Handler(), slog.LevelInfo))
	input, targets := flow.LocalChannels()
	if input != "" {
		consumers[input] = true
	}
	for _, target := range targets {
		if consumers[target] || awaited[target] || f.svc.consumerOptional(target) {
			continue
		}
		consumers[target] = true // one warning per channel
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("no installed flow consumes %q: what the flow sends there waits", target))
	}
	if err := f.conflictingViews(e, loaded.Views); err != nil {
		return nil, nil, "", rep.fail(stageLoad, err, []api.Diagnostic{})
	}
	return flow.Runner, loaded.Views, input, nil
}

// others returns the installed entries besides e, sorted by id.
func (f *flows) others(e *entry) []*entry {
	f.mu.RLock()
	defer f.mu.RUnlock()
	var list []*entry
	for _, other := range f.sorted() {
		if other != e {
			list = append(list, other)
		}
	}
	return list
}

// sorted returns the installed entries, those with a runner, sorted by id.
// f.mu must be held.
func (f *flows) sorted() []*entry {
	list := make([]*entry, 0, len(f.entries))
	for _, e := range f.entries {
		if e.runner != nil {
			list = append(list, e)
		}
	}
	slices.SortFunc(list, func(a, b *entry) int { return strings.Compare(a.id, b.id) })
	return list
}

// conflictingViews returns an error when another entry than e declares a view
// of one of these names differently: the runtime has one view per name.
func (f *flows) conflictingViews(e *entry, views []api.ViewSpec) error {
	f.mu.RLock()
	defer f.mu.RUnlock()
	for _, other := range f.entries {
		if other == e {
			continue
		}
		for _, theirs := range other.views {
			for _, ours := range views {
				if ours.Name == theirs.Name && !ours.Equal(theirs) {
					return fmt.Errorf("view %q is declared differently by installed flow %q", ours.Name, other.id)
				}
			}
		}
	}
	return nil
}

// viewUnion returns the views of all entries, each name once. f.viewsMu must
// be held.
func (f *flows) viewUnion() []api.ViewSpec {
	f.mu.RLock()
	defer f.mu.RUnlock()
	ids := make([]string, 0, len(f.entries))
	for id := range f.entries {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var union []api.ViewSpec
	seen := map[string]bool{}
	for _, id := range ids {
		for _, v := range f.entries[id].views {
			if !seen[v.Name] {
				seen[v.Name] = true
				union = append(union, v)
			}
		}
	}
	return union
}

// start starts the stopped runner of e within the startup budget, as the
// service starts its flows; interrupt cancels it.
func (f *flows) start(e *entry, r *engine.Runner) error {
	ctx, cancel := context.WithTimeout(f.ctx, duration(f.svc.options.StartupTimeout))
	f.mu.Lock()
	e.cancel = cancel
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		e.cancel = nil
		f.mu.Unlock()
		cancel()
	}()
	return engine.StartGroup(stepdef.WithWorkTracker(api.WithPolicy(ctx, f.policy), &f.svc.work), []*engine.Runner{r})
}

// stopRunner stops r gracefully within timeout (at least minStopTimeout),
// then cancels what it still does, and reports whether it stopped.
func stopRunner(r *engine.Runner, timeout time.Duration) bool {
	timeout = max(timeout, minStopTimeout)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	r.StopContext(ctx)
	cancel()
	return awaitStopped([]*engine.Runner{r}, stopWait)
}

// watch marks e failed and stops its runner when the source of run r fails;
// the process keeps running. e.op must be held.
func (f *flows) watch(e *entry, r *engine.Runner, run int) {
	detached := make(chan struct{})
	e.unwatch = sync.OnceFunc(func() { close(detached) })
	failed, done := r.SourceFailed(), r.SourceDone()
	go func() {
		select {
		case <-failed:
		case <-done:
			if r.SourceError() == nil {
				if r.Status().Source == "completed" {
					f.svc.logger.Info("source completed", "flow_id", e.id)
				}
				return
			}
		case <-detached:
			return
		case <-f.ctx.Done():
			return
		}
		select {
		case <-detached: // stopped on purpose meanwhile
			return
		default:
		}
		f.sourceFailed(e, r, run, detached)
	}()
}

// stopWatch ends the failure watch of the current run of e. e.op must be held.
func (e *entry) stopWatch() {
	if e.unwatch != nil {
		e.unwatch()
	}
}

// sourceFailed records that the source of run r of e failed and stops it,
// unless e was stopped, replaced or uninstalled meanwhile.
func (f *flows) sourceFailed(e *entry, r *engine.Runner, run int, detached <-chan struct{}) {
	current, err := f.acquire(e.id, false)
	if err != nil {
		return
	}
	defer f.release(current)
	select {
	case <-detached: // stopped on purpose while this waited
		return
	default:
	}
	if current != e || e.run != run || e.runner != r {
		return
	}
	reason := "source failed"
	if err := r.SourceError(); err != nil {
		reason += ": " + err.Error()
	}
	f.mu.Lock()
	e.failure = reason
	f.mu.Unlock()
	e.stopWatch()
	f.svc.logger.Error("installed flow failed; it is stopped", "flow_id", e.id)
	stopRunner(r, duration(f.svc.options.ShutdownTimeout))
}

// Uninstall stops the flow installed under id within timeout, gracefully and
// then by cancelling what it still does, and forgets it.
func (f *flows) Uninstall(id string, timeout time.Duration) error {
	f.interrupt(id)
	e, err := f.acquire(id, false)
	if err != nil {
		return err
	}
	defer f.release(e)
	if e.runner == nil {
		return ErrNotInstalled
	}
	e.stopWatch()
	if !stopRunner(e.runner, timeout) {
		return fmt.Errorf("flow %q did not stop; it stays installed", id)
	}
	f.viewsMu.Lock()
	f.mu.Lock()
	e.removed = true
	delete(f.entries, id)
	f.mu.Unlock()
	err = f.runtime.SyncViews(f.ctx, f.viewUnion())
	f.viewsMu.Unlock()
	f.svc.logger.Info("flow uninstalled", "flow_id", id)
	if err != nil {
		return fmt.Errorf("flow %q is uninstalled, but its views did not stop: %w", id, err)
	}
	return nil
}

// Start starts the stopped flow installed under id, and resumes it when it
// is paused. A started flow is left as it is.
func (f *flows) Start(id string) error {
	e, err := f.acquire(id, false)
	if err != nil {
		return err
	}
	defer f.release(e)
	r := e.runner
	if r == nil {
		return ErrNotInstalled
	}
	switch r.State() {
	case engine.Started:
		return nil
	case engine.Paused:
		return r.Resume()
	}
	if err := f.start(e, r); err != nil {
		f.mu.Lock()
		e.failure = "start failed: " + err.Error()
		f.mu.Unlock()
		f.svc.logger.Error("flow did not start", "flow_id", id, "error", err.Error())
		return fmt.Errorf("flow %q did not start: %w", id, err)
	}
	f.mu.Lock()
	e.failure = ""
	e.run++
	run := e.run
	f.mu.Unlock()
	f.watch(e, r, run)
	f.svc.logger.Info("flow started", "flow_id", id)
	return nil
}

// Stop stops the flow installed under id within timeout, gracefully and then
// by cancelling what it still does; it stays installed. A stopped flow is
// left as it is.
func (f *flows) Stop(id string, timeout time.Duration) error {
	f.interrupt(id)
	e, err := f.acquire(id, false)
	if err != nil {
		return err
	}
	defer f.release(e)
	r := e.runner
	if r == nil {
		return ErrNotInstalled
	}
	if r.State() == engine.Stopped {
		return nil
	}
	e.stopWatch()
	if !stopRunner(r, timeout) {
		return fmt.Errorf("flow %q did not stop", id)
	}
	f.svc.logger.Info("flow stopped", "flow_id", id)
	return nil
}

// Pause makes the started flow installed under id take no new messages.
func (f *flows) Pause(id string) error {
	return f.lifecycle(id, (*engine.Runner).Pause)
}

// Resume lets the paused flow installed under id take messages again.
func (f *flows) Resume(id string) error {
	return f.lifecycle(id, (*engine.Runner).Resume)
}

func (f *flows) lifecycle(id string, change func(*engine.Runner) error) error {
	e, err := f.acquire(id, false)
	if err != nil {
		return err
	}
	defer f.release(e)
	if e.runner == nil {
		return ErrNotInstalled
	}
	return change(e.runner)
}

// Get returns the state of the flow installed under id.
func (f *flows) Get(id string) (FlowState, bool) {
	if f == nil {
		return FlowState{}, false
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	e := f.entries[id]
	if e == nil || e.runner == nil {
		return FlowState{}, false
	}
	return e.state(), true
}

// List returns the states of the installed flows, sorted by id.
func (f *flows) List() []FlowState {
	if f == nil {
		return nil
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	sorted := f.sorted()
	list := make([]FlowState, 0, len(sorted))
	for _, e := range sorted {
		list = append(list, e.state())
	}
	return list
}

// state is what Get reports about e. flows.mu must be held.
func (e *entry) state() FlowState {
	return FlowState{FlowStatus: e.runner.Status(), Info: e.info, Failure: e.failure}
}

// runner returns the runner of the flow installed under id.
func (f *flows) runner(id string) (*engine.Runner, bool) {
	if f == nil {
		return nil, false
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	if e := f.entries[id]; e != nil && e.runner != nil {
		return e.runner, true
	}
	return nil, false
}

// ids returns the ids of the installed flows, sorted.
func (f *flows) ids() []string {
	if f == nil {
		return nil
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	var ids []string
	for _, e := range f.sorted() {
		ids = append(ids, e.id)
	}
	return ids
}

// consumes reports whether an installed flow consumes the local channel.
func (f *flows) consumes(channel string) bool {
	if f == nil {
		return false
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	for _, e := range f.entries {
		if e.runner != nil && e.input == channel {
			return true
		}
	}
	return false
}

// close refuses new operations, waits within ctx for those in flight and
// returns the runners of the installed flows that are not stopped, for the
// drain of the service.
func (f *flows) close(ctx context.Context) []*engine.Runner {
	f.mu.Lock()
	f.closing = true
	f.mu.Unlock()
	f.cancel()
	idle := make(chan struct{})
	go func() { f.ops.Wait(); close(idle) }()
	select {
	case <-idle:
	case <-ctx.Done():
		f.svc.logger.Warn("drain does not wait for the gateway operations in flight")
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	var runners []*engine.Runner
	for _, e := range f.sorted() {
		if e.runner.State() != engine.Stopped {
			runners = append(runners, e.runner)
		}
	}
	return runners
}

// installed returns the registry of the installed flows: nil unless the
// service runs in gateway mode.
func (s *Service) installed() *flows {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.flows
}
