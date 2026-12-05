package views

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	flowimpl "dif/flows/impl"
	"dif/internal/channels"
	"dif/internal/history"
	stepdef "dif/steps/definition"
)

// TapSource registers live in-process listeners for step executions.
// Implemented by *stepimpl.Taps.
type TapSource interface {
	Listen(flow, step, status string, fn func(stepdef.NodeRecord)) (unsubscribe func())
}

// historyBatch is how many records a history-backed view reads per scan batch.
const historyBatch = 64

// retryDelay is how long a history-backed projector waits after a transient
// history read error before retrying.
var retryDelay = 500 * time.Millisecond

// Manager owns the materialized views of a Runtime, runs their background
// projectors, and implements stepdef.ViewReader.
type Manager struct {
	channels *channels.Runtime
	nodes    stepdef.NodeLog
	taps     TapSource
	compiler Compiler
	logger   *slog.Logger

	mu      sync.RWMutex
	views   map[string]*View
	running map[string]*runningProjector
}

type runningProjector struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// NewManager creates a view manager bound to ch, optional history NodeLog,
// optional live TapSource, and Simple expression compiler. It logs projector
// warnings to logger; nil means slog.Default().
func NewManager(ch *channels.Runtime, nodes stepdef.NodeLog, taps TapSource, compiler Compiler, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	return &Manager{
		channels: ch,
		nodes:    nodes,
		taps:     taps,
		compiler: compiler,
		logger:   logger,
		views:    map[string]*View{},
		running:  map[string]*runningProjector{},
	}
}

// SetNodeLog updates the history NodeLog used by history-backed views.
func (m *Manager) SetNodeLog(nodes stepdef.NodeLog) {
	m.mu.Lock()
	m.nodes = nodes
	m.mu.Unlock()
}

// Register declares spec in the manager (opening its durable ViewStore if
// spec.Durable). Re-registering an identical spec returns the existing view;
// a conflicting spec returns an error.
func (m *Manager) Register(spec flowimpl.ViewSpec) (*View, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing := m.views[spec.Name]; existing != nil {
		if !existing.spec.Equal(spec) {
			return nil, fmt.Errorf("view %q is already declared with a different definition", spec.Name)
		}
		return existing, nil
	}
	var store *channels.ViewStore
	if spec.Durable {
		if m.channels == nil {
			return nil, fmt.Errorf("view %q is durable: the channel runtime has no storage directory; configure channels.directory", spec.Name)
		}
		var err error
		if store, err = m.channels.OpenViewStore(spec.Name); err != nil {
			return nil, err
		}
	}
	v, err := New(spec, m.compiler, store)
	if err != nil {
		return nil, err
	}
	m.views[spec.Name] = v
	return v, nil
}

// StartAll starts projectors for every registered view that is not yet running.
// It waits until each projector has initialized its cursor/tap (and for live
// taps, registered its listener) before returning.
func (m *Manager) StartAll(ctx context.Context) error {
	m.mu.Lock()
	names := slices.Sorted(maps.Keys(m.views))
	toStart := make([]*View, 0, len(names))
	for _, name := range names {
		if _, active := m.running[name]; !active {
			toStart = append(toStart, m.views[name])
		}
	}
	nodes := m.nodes
	taps := m.taps
	logger := m.logger
	m.mu.Unlock()

	for _, v := range toStart {
		if err := m.startOne(ctx, v, nodes, taps, logger); err != nil {
			return err
		}
	}
	return nil
}

// ReplaceViews reconciles the running set of views to match specs (used on
// service --watch reloads): stops views removed or changed, registers and
// starts new/updated views, and keeps unchanged views running seamlessly!
func (m *Manager) ReplaceViews(ctx context.Context, specs []flowimpl.ViewSpec) error {
	desired := make(map[string]flowimpl.ViewSpec, len(specs))
	for _, sp := range specs {
		if err := sp.Validate(); err != nil {
			return err
		}
		desired[sp.Name] = sp
	}

	// Stop views that were removed or whose definition changed.
	m.mu.Lock()
	var toStop []*runningProjector
	for name, v := range m.views {
		sp, keep := desired[name]
		if !keep || !v.spec.Equal(sp) {
			if rp := m.running[name]; rp != nil {
				rp.cancel()
				toStop = append(toStop, rp)
				delete(m.running, name)
			}
			delete(m.views, name)
		}
	}
	m.mu.Unlock()
	for _, rp := range toStop {
		<-rp.done
	}

	// Register any new or replaced views.
	for _, sp := range specs {
		if _, err := m.Register(sp); err != nil {
			return err
		}
	}
	return m.StartAll(ctx)
}

func (m *Manager) startOne(parent context.Context, v *View, nodes stepdef.NodeLog, taps TapSource, logger *slog.Logger) error {
	useHistory := v.spec.NeedsHistory()
	if !useHistory && nodes != nil {
		// In-memory start: "latest" prefers live taps when available so it
		// stays zero-latency and requires no history, falling back to history
		// only if no TapSource is configured.
		if taps == nil {
			useHistory = true
		}
	}

	if useHistory {
		if nodes == nil {
			return fmt.Errorf("view %q: requires message history (configure channels.history), or set durable: false and start: \"latest\" for a live in-memory view", v.spec.Name)
		}
		if recorded, known := nodes.Recorded(v.spec.Flow); known && !recorded {
			return fmt.Errorf("view %q: flow %s is not recorded in message history", v.spec.Name, v.spec.Flow)
		}
		v.setMode("history")
		// Initialize starting cursor before returning so latest starts from now.
		cursor := v.Cursor()
		if cursor == "" && v.spec.Start == flowimpl.ViewStartLatest {
			_, end, err := nodes.Bounds()
			if err != nil {
				return fmt.Errorf("view %q: %w", v.spec.Name, err)
			}
			if err := v.SetCursor(end); err != nil {
				return fmt.Errorf("view %q: %w", v.spec.Name, err)
			}
		}
		pctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		rp := &runningProjector{cancel: cancel, done: done}
		m.mu.Lock()
		m.running[v.spec.Name] = rp
		m.mu.Unlock()
		go func() {
			defer close(done)
			runHistoryProjector(pctx, v, nodes, logger)
		}()
		return nil
	}

	if taps == nil {
		return fmt.Errorf("view %q: no live tap source available", v.spec.Name)
	}
	v.setMode("live")
	v.setCaughtUp(true)
	pctx, cancel := context.WithCancel(context.Background())
	unsub := taps.Listen(v.spec.Flow, v.spec.Step, v.spec.Status, func(rec stepdef.NodeRecord) {
		if err := v.Apply(pctx, rec.Message, rec.State, ""); err != nil && !errors.Is(err, ErrMaxKeys) {
			logger.Warn("view projection failed", "view", v.spec.Name, stepdef.ErrorAttr(err))
		}
	})
	done := make(chan struct{})
	rp := &runningProjector{
		cancel: func() {
			unsub()
			cancel()
		},
		done: done,
	}
	m.mu.Lock()
	m.running[v.spec.Name] = rp
	m.mu.Unlock()
	go func() {
		defer close(done)
		<-pctx.Done()
		unsub()
	}()
	return nil
}

func runHistoryProjector(ctx context.Context, v *View, nodes stepdef.NodeLog, logger *slog.Logger) {
	type item struct {
		rec  stepdef.NodeRecord
		next string
	}
	var batch []item
	for {
		changed := nodes.Changed()
		cursor := v.Cursor()
		batch = batch[:0]
		next, err := nodes.Scan(ctx, v.spec.Flow, v.spec.Step, v.spec.Status, cursor, func(rec stepdef.NodeRecord, next string) bool {
			batch = append(batch, item{rec: rec, next: next})
			return len(batch) < historyBatch
		})
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, stepdef.ErrCursorExpired) {
			oldest, _, berr := nodes.Bounds()
			if berr == nil {
				logger.Warn("view position older than the retained history; it advances to the oldest", "view", v.spec.Name, "position", cursor, "oldest", oldest)
				_ = v.SetCursor(oldest)
				v.setCaughtUp(false)
				continue
			}
			err = berr
		}
		for _, it := range batch {
			if ctx.Err() != nil {
				return
			}
			if aerr := v.Apply(ctx, it.rec.Message, it.rec.State, it.next); aerr != nil && !errors.Is(aerr, ErrMaxKeys) {
				logger.Warn("view did not apply a state", "view", v.spec.Name, "state", it.rec.State, stepdef.ErrorAttr(aerr))
				_ = v.SetCursor(it.next)
			}
		}
		if err != nil {
			logger.Warn("view history not read, trying again", "view", v.spec.Name, stepdef.ErrorAttr(err))
			select {
			case <-ctx.Done():
				return
			case <-time.After(retryDelay):
			}
			continue
		}
		if len(batch) == historyBatch {
			v.setCaughtUp(false)
			continue
		}
		if next != "" && next != v.Cursor() {
			_ = v.SetCursor(next)
		}
		v.setCaughtUp(true)
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
	}
}

// Stop stops all running view projectors and waits for them to finish.
func (m *Manager) Stop() {
	m.mu.Lock()
	running := make([]*runningProjector, 0, len(m.running))
	for name, rp := range m.running {
		rp.cancel()
		running = append(running, rp)
		delete(m.running, name)
	}
	m.mu.Unlock()
	for _, rp := range running {
		<-rp.done
	}
}

// View returns the registered view by name, or nil.
func (m *Manager) View(name string) *View {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.views[name]
}

// Statuses returns operational metadata for all registered views, sorted by name.
func (m *Manager) Statuses() []Status {
	m.mu.RLock()
	names := slices.Sorted(maps.Keys(m.views))
	out := make([]Status, 0, len(names))
	for _, name := range names {
		out = append(out, m.views[name].Status())
	}
	m.mu.RUnlock()
	return out
}

// Get implements stepdef.ViewReader.
func (m *Manager) Get(viewName, key string) (map[string]any, bool, error) {
	v := m.View(viewName)
	if v == nil {
		return nil, false, fmt.Errorf("%w: %q", ErrViewNotFound, viewName)
	}
	row, ok := v.Get(key)
	return row, ok, nil
}

// List implements stepdef.ViewReader.
func (m *Manager) List(viewName string) ([]map[string]any, error) {
	v := m.View(viewName)
	if v == nil {
		return nil, fmt.Errorf("%w: %q", ErrViewNotFound, viewName)
	}
	return v.List(), nil
}

// Query implements stepdef.ViewReader.
func (m *Manager) Query(viewName string, q stepdef.ViewQuery) ([]map[string]any, error) {
	v := m.View(viewName)
	if v == nil {
		return nil, fmt.Errorf("%w: %q", ErrViewNotFound, viewName)
	}
	return v.Query(q)
}

// MaterializeFromHistory builds an in-memory View directly from a history
// Reader on disk (used by offline `dif view --dir ... --file ...`).
func MaterializeFromHistory(ctx context.Context, spec flowimpl.ViewSpec, compiler Compiler, r *history.Reader) (*View, error) {
	v, err := New(spec, compiler, nil)
	if err != nil {
		return nil, err
	}
	v.setMode("history")
	sel := history.Select{
		Outputs:  spec.Status != stepdef.NodeFailed,
		Failures: spec.Status != stepdef.NodeCompleted,
	}
	var applyErr error
	next, err := r.Outcomes(ctx, spec.Flow, spec.Step, sel, history.Position{}, func(t history.Transition, st history.State, ok bool) bool {
		if !ok || st.Message == nil {
			return true
		}
		if aerr := v.Apply(ctx, st.Message, t.ID, t.Next.String()); aerr != nil && !errors.Is(aerr, ErrMaxKeys) {
			applyErr = aerr
			return false
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	if applyErr != nil {
		return nil, applyErr
	}
	_ = v.SetCursor(next.String())
	v.setCaughtUp(true)
	return v, nil
}

// LoadFromJournal reads all persisted durable views from channels.journal in
// directory without locking or modifying the directory.
func LoadFromJournal(directory string) (map[string][]map[string]any, []Status, error) {
	snaps, err := channels.ReadViews(directory)
	if err != nil {
		return nil, nil, err
	}
	names := slices.Sorted(maps.Keys(snaps))
	rowsByView := make(map[string][]map[string]any, len(names))
	statuses := make([]Status, 0, len(names))
	for _, name := range names {
		snap := snaps[name]
		rows, err := DecodeSnapshotRows(snap)
		if err != nil {
			return nil, nil, err
		}
		rowsByView[name] = rows
		statuses = append(statuses, Status{
			Name:     name,
			Node:     snap.Node,
			Durable:  true,
			Mode:     "history",
			Keys:     len(rows),
			Events:   snap.Events,
			CaughtUp: true,
			Cursor:   snap.Cursor,
		})
	}
	return rowsByView, statuses, nil
}
