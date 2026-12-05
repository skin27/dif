package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Engine is the registry of flows, by flow id. Every flow runs independently
// in its own Runner; the engine only finds them and lists them.
//
// mu guards the map only. It is never held while a Runner method runs, so a
// slow lifecycle call on one flow never blocks another.
type Engine struct {
	mu    sync.RWMutex
	flows map[string]*Runner
}

// FlowStatus is a flow id with its lifecycle state, the start of its current
// run, the number of messages it has processed and how long they took.
type FlowStatus struct {
	ID    string
	Group string `json:"group,omitempty"`
	State State
	Since time.Time // when the current run started; zero when stopped

	Completed     int64  // messages processed to the end, including those an error route handled
	Failed        int64  // messages that failed
	Source        string // starting, ready, running, completed, failed or cancelled
	InFlight      int64
	DurationNanos int64

	LastCompleted     time.Time // when the last message completed; zero when never
	LastFailed        time.Time // when the last message failed; zero when never
	MaxDurationNanos  int64     // the longest a message took
	LastDurationNanos int64     // what the most recent message took
}

// GroupStatus summarizes the flows belonging to a named integration group.
type GroupStatus struct {
	Group     string `json:"group"`
	Flows     int    `json:"flows"`
	Started   int    `json:"started"`
	Paused    int    `json:"paused"`
	Stopped   int    `json:"stopped"`
	Completed int64  `json:"completed"`
	Failed    int64  `json:"failed"`
}

// GroupNotFoundError is returned for an unknown integration group name, with
// the registered group names that look like it.
type GroupNotFoundError struct {
	Group       string
	Suggestions []string
}

func (e *GroupNotFoundError) Error() string {
	if len(e.Suggestions) > 0 {
		return fmt.Sprintf("integration group %s not found. Do you mean: %s?", e.Group, strings.Join(e.Suggestions, ", "))
	}
	return fmt.Sprintf("integration group %s not found", e.Group)
}

// NotFoundError is returned for an unknown flow id, with the registered ids
// that look like it.
type NotFoundError struct {
	ID          string
	Suggestions []string
}

func (e *NotFoundError) Error() string {
	if len(e.Suggestions) > 0 {
		return fmt.Sprintf("flow %s not found. Do you mean: %s?", e.ID, strings.Join(e.Suggestions, ", "))
	}
	return fmt.Sprintf("flow %s not found", e.ID)
}

// New returns an empty engine.
func New() *Engine {
	return &Engine{flows: map[string]*Runner{}}
}

// Add registers r under its flow id, which must be set and unique.
func (e *Engine) Add(r *Runner) error {
	return e.AddAll([]*Runner{r})
}

// AddAll registers a stopped group atomically, or leaves the registry unchanged.
func (e *Engine) AddAll(runners []*Runner) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	seen := map[string]bool{}
	for _, r := range runners {
		if r == nil || r.ID() == "" {
			return fmt.Errorf("flow has no id")
		}
		id := r.ID()
		if _, dup := e.flows[id]; dup {
			return fmt.Errorf("flow %s is already registered", id)
		}
		if seen[id] {
			return fmt.Errorf("duplicate flow id %q", id)
		}
		seen[id] = true
	}
	for _, r := range runners {
		e.flows[r.ID()] = r
	}
	return nil
}

// GetFlow returns the flow with the given id. If there is none, the error
// suggests registered flows with a similar id: "flow time not found. Do you mean: timer?"
func (e *Engine) GetFlow(id string) (*Runner, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if r, ok := e.flows[id]; ok {
		return r, nil
	}

	ids := make([]string, 0, len(e.flows))
	for known := range e.flows {
		ids = append(ids, known)
	}
	return nil, &NotFoundError{ID: id, Suggestions: suggest(id, ids)}
}

func (e *Engine) StartFlow(id string) error  { return e.do(id, (*Runner).Start) }
func (e *Engine) PauseFlow(id string) error  { return e.do(id, (*Runner).Pause) }
func (e *Engine) ResumeFlow(id string) error { return e.do(id, (*Runner).Resume) }
func (e *Engine) StopFlow(id string) error   { return e.do(id, (*Runner).Stop) }

// ForceStopFlow stops the flow immediately; a message in progress may be lost.
func (e *Engine) ForceStopFlow(id string) error { return e.do(id, (*Runner).ForceStop) }

func (e *Engine) do(id string, op func(*Runner) error) error {
	r, err := e.GetFlow(id)
	if err != nil {
		return err
	}
	return op(r)
}

// ListFlows returns the flows in the given state, or all flows if state is
// empty, sorted by id.
func (e *Engine) ListFlows(state State) []FlowStatus {
	rs := e.runners()
	list := make([]FlowStatus, 0, len(rs))
	for _, r := range rs {
		if s := r.Status(); state == "" || s.State == state {
			list = append(list, s)
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	return list
}

// Shutdown stops every running flow, waits until they have finished and
// returns the errors of their sources. It is unbounded: a step that ignores
// its context keeps it waiting for ever. A host with a deadline uses
// ShutdownContext.
func (e *Engine) Shutdown() error {
	var errs []error
	for _, r := range e.runners() {
		if r.State() != Stopped {
			r.Stop() // an error only means it was stopped meanwhile
		}
		if err := r.Wait(); err != nil {
			errs = append(errs, fmt.Errorf("flow %s: %w", r.ID(), err))
		}
	}
	return errors.Join(errs...)
}

// ShutdownContext stops every running flow at the same time, each with
// Runner.StopContext, and waits until they have finished or ctx is done. It
// returns the errors of their sources and, for a flow that did not stop in
// time, ctx's error, each with the flow's id. Such a flow is cancelled and
// ends in the background once the step that holds it returns; ShutdownContext
// itself leaves no goroutine behind.
func (e *Engine) ShutdownContext(ctx context.Context) error {
	rs := e.runners()
	sort.Slice(rs, func(i, j int) bool { return rs[i].ID() < rs[j].ID() })
	errs := make([]error, len(rs))
	var wg sync.WaitGroup
	for i, r := range rs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := r.StopContext(ctx); err != nil {
				errs[i] = fmt.Errorf("flow %s: %w", r.ID(), err)
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// SummarizeGroups aggregates flow statuses by their non-empty Group name,
// sorted by group name. Returns nil when no flow belongs to a named group.
func SummarizeGroups(flows []FlowStatus) []GroupStatus {
	byGroup := map[string]*GroupStatus{}
	for _, f := range flows {
		if f.Group == "" {
			continue
		}
		g := byGroup[f.Group]
		if g == nil {
			g = &GroupStatus{Group: f.Group}
			byGroup[f.Group] = g
		}
		g.Flows++
		switch f.State {
		case Started:
			g.Started++
		case Paused:
			g.Paused++
		case Stopped:
			g.Stopped++
		}
		g.Completed += f.Completed
		g.Failed += f.Failed
	}
	if len(byGroup) == 0 {
		return nil
	}
	out := make([]GroupStatus, 0, len(byGroup))
	for _, g := range byGroup {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Group < out[j].Group })
	return out
}

// ListGroups returns status rollups for every named integration group, sorted
// by group name. Ungrouped flows (Group == "") are excluded.
func (e *Engine) ListGroups() []GroupStatus {
	return SummarizeGroups(e.ListFlows(""))
}

// GroupFlows returns all registered runners belonging to group, sorted by flow id.
func (e *Engine) GroupFlows(group string) []*Runner {
	rs := e.runners()
	out := []*Runner{}
	for _, r := range rs {
		if r.Group() == group {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID() < out[j].ID() })
	return out
}

// runners returns a snapshot of the registered flows.
func (e *Engine) runners() []*Runner {
	e.mu.RLock()
	defer e.mu.RUnlock()
	rs := make([]*Runner, 0, len(e.flows))
	for _, r := range e.flows {
		rs = append(rs, r)
	}
	return rs
}
