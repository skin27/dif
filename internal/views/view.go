// Package views implements DIF's declarative materialized view projection and
// query engine. It has no dependency on the flow execution engine.
package views

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"

	flowimpl "dif/flows/impl"
	"dif/internal/channels"
	"dif/message"
	stepdef "dif/steps/definition"
)

// ErrMaxKeys is returned when a view reaches its configured maxKeys limit and
// cannot admit a new key.
var ErrMaxKeys = errors.New("view key limit reached")

// ErrViewNotFound is returned when querying a view that is not registered.
var ErrViewNotFound = errors.New("view not found")

// Compiler compiles Simple expressions used by a view's key, where and field
// reducers.
type Compiler interface {
	CompileValue(expr string) (func(context.Context, message.Message) (any, error), error)
	CompileBool(expr string) (func(context.Context, message.Message) (bool, error), error)
}

// Status is the operational metadata of a materialized view (safe for /status
// and /metrics; never contains row data or expression text).
type Status struct {
	Name     string `json:"name"`
	Node     string `json:"node"`
	Status   string `json:"status"`
	Start    string `json:"start"`
	Durable  bool   `json:"durable"`
	Mode     string `json:"mode"` // "history" or "live"
	Keys     int    `json:"keys"`
	Events   int64  `json:"events"`
	Dropped  int64  `json:"dropped,omitempty"`
	CaughtUp bool   `json:"caughtUp"`
	Cursor   string `json:"cursor,omitempty"`
}

type compiledField struct {
	spec flowimpl.ViewFieldSpec
	eval func(context.Context, message.Message) (any, error)
}

// View holds the state and compiled projection expressions for one declared
// materialized view. Safe for concurrent reads and writes.
type View struct {
	spec     flowimpl.ViewSpec
	keyEval  func(context.Context, message.Message) (any, error)
	whereFn  func(context.Context, message.Message) (bool, error)
	fields   []compiledField
	maxKeys  int
	store    *channels.ViewStore // nil for in-memory views
	mode     string
	caughtUp atomic.Bool

	mu          sync.RWMutex
	rows        map[string]*rowState
	cursor      string
	lastStateID string
	seenRing    []string
	seenSet     map[string]struct{}
	events      int64
	dropped     int64
}

const dedupWindow = 1024

// New constructs a View from spec using compiler. store is nil for in-memory
// views, or an open *channels.ViewStore for durable views.
func New(spec flowimpl.ViewSpec, compiler Compiler, store *channels.ViewStore) (*View, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	if compiler == nil {
		return nil, fmt.Errorf("view %q: expression compiler is required", spec.Name)
	}
	keyEval, err := compiler.CompileValue(spec.Key)
	if err != nil {
		return nil, fmt.Errorf("view %q: key expression: %w", spec.Name, err)
	}
	var whereFn func(context.Context, message.Message) (bool, error)
	if spec.Where != "" {
		if whereFn, err = compiler.CompileBool(spec.Where); err != nil {
			return nil, fmt.Errorf("view %q: where expression: %w", spec.Name, err)
		}
	}
	fields := make([]compiledField, len(spec.Fields))
	for i, f := range spec.Fields {
		cf := compiledField{spec: f}
		if f.Value != "" {
			eval, err := compiler.CompileValue(f.Value)
			if err != nil {
				return nil, fmt.Errorf("view %q: field %q expression: %w", spec.Name, f.Name, err)
			}
			cf.eval = eval
		}
		fields[i] = cf
	}

	mode := "live"
	if spec.NeedsHistory() {
		mode = "history"
	}
	v := &View{
		spec:    spec,
		keyEval: keyEval,
		whereFn: whereFn,
		fields:  fields,
		maxKeys: spec.EffectiveMaxKeys(),
		store:   store,
		mode:    mode,
		rows:    map[string]*rowState{},
		seenSet: map[string]struct{}{},
	}
	if store != nil {
		if err := v.restoreFromSnapshot(store.Snapshot()); err != nil {
			return nil, err
		}
	}
	return v, nil
}

// Spec returns the view's specification.
func (v *View) Spec() flowimpl.ViewSpec { return v.spec }

// Name returns the view's name.
func (v *View) Name() string { return v.spec.Name }

func (v *View) setMode(mode string) {
	v.mu.Lock()
	v.mode = mode
	v.mu.Unlock()
}

func (v *View) setCaughtUp(caughtUp bool) { v.caughtUp.Store(caughtUp) }

// Cursor returns the view's current history cursor position.
func (v *View) Cursor() string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.cursor
}

// SetCursor updates the cursor (and persists it for durable views) without
// modifying any rows.
func (v *View) SetCursor(cursor string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if cursor == v.cursor {
		return nil
	}
	if v.store != nil {
		if err := v.store.Commit(channels.ViewSnapshot{
			Node:        v.spec.Node(),
			Cursor:      cursor,
			LastStateID: v.lastStateID,
			Events:      v.events,
		}); err != nil {
			return err
		}
	}
	v.cursor = cursor
	return nil
}

func (v *View) restoreFromSnapshot(snap channels.ViewSnapshot) error {
	if snap.Node != "" && snap.Node != v.spec.Node() {
		return fmt.Errorf("view %q: persisted state is for %s, but view now projects %s", v.spec.Name, snap.Node, v.spec.Node())
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.cursor = snap.Cursor
	v.lastStateID = snap.LastStateID
	v.events = snap.Events
	if snap.LastStateID != "" {
		v.rememberStateLocked(snap.LastStateID)
	}
	v.rows = make(map[string]*rowState, len(snap.Rows))
	for k, raw := range snap.Rows {
		var rs rowState
		if err := json.Unmarshal(raw, &rs); err != nil {
			return fmt.Errorf("view %q: corrupt persisted row %q: %w", v.spec.Name, k, err)
		}
		if rs.Key == "" {
			rs.Key = k
		}
		if rs.Fields == nil {
			rs.Fields = map[string]*fieldState{}
		}
		for _, f := range v.spec.Fields {
			if _, ok := rs.Fields[f.Name]; !ok {
				rs.Fields[f.Name] = &fieldState{Op: f.Op}
			} else if rs.Fields[f.Name].Op == "" {
				rs.Fields[f.Name].Op = f.Op
			}
		}
		v.rows[k] = &rs
	}
	return nil
}

func (v *View) rememberStateLocked(stateID string) {
	if stateID == "" {
		return
	}
	if _, ok := v.seenSet[stateID]; ok {
		return
	}
	if len(v.seenRing) >= dedupWindow {
		oldest := v.seenRing[0]
		v.seenRing = v.seenRing[1:]
		delete(v.seenSet, oldest)
	}
	v.seenRing = append(v.seenRing, stateID)
	v.seenSet[stateID] = struct{}{}
}

// Apply projects one message event into the view. If stateID is non-empty and
// was already applied, Apply is a no-op (guaranteeing exactly-once projection
// across restarts and crashes). When the view is durable, the updated row and
// nextCursor+stateID are committed atomically in one channel journal write.
func (v *View) Apply(ctx context.Context, m message.Message, stateID, nextCursor string) error {
	if m == nil {
		if nextCursor != "" {
			return v.SetCursor(nextCursor)
		}
		return nil
	}

	// Fast dedup check before evaluating expressions.
	if stateID != "" {
		v.mu.RLock()
		_, dup := v.seenSet[stateID]
		dup = dup || v.lastStateID == stateID
		v.mu.RUnlock()
		if dup {
			if nextCursor != "" {
				return v.SetCursor(nextCursor)
			}
			return nil
		}
	}

	if v.whereFn != nil {
		ok, err := v.whereFn(ctx, m)
		if err != nil {
			return fmt.Errorf("view %q: where: %w", v.spec.Name, err)
		}
		if !ok {
			return v.advanceOnly(stateID, nextCursor)
		}
	}

	rawKey, err := v.keyEval(ctx, m)
	if err != nil {
		return fmt.Errorf("view %q: key: %w", v.spec.Name, err)
	}
	key := stringifyValue(rawKey)
	if key == "" {
		return v.advanceOnly(stateID, nextCursor)
	}

	// Evaluate all field expressions outside the write lock.
	vals := make([]any, len(v.fields))
	for i, f := range v.fields {
		if f.eval != nil {
			val, err := f.eval(ctx, m)
			if err != nil {
				return fmt.Errorf("view %q: field %q: %w", v.spec.Name, f.spec.Name, err)
			}
			vals[i] = val
		} else if f.spec.Op == flowimpl.ViewOpLatest {
			vals[i] = m[message.Body]
		}
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	if stateID != "" {
		if _, dup := v.seenSet[stateID]; dup || v.lastStateID == stateID {
			if nextCursor != "" {
				v.cursor = nextCursor
			}
			return nil
		}
	}

	existing := v.rows[key]
	if existing == nil && len(v.rows) >= v.maxKeys {
		v.dropped++
		if nextCursor != "" {
			v.cursor = nextCursor
		}
		if stateID != "" {
			v.lastStateID = stateID
			v.rememberStateLocked(stateID)
		}
		return ErrMaxKeys
	}

	var staged *rowState
	if existing != nil {
		staged = existing.clone()
	} else {
		staged = newRowState(key, v.spec.Fields)
	}
	for i, f := range v.fields {
		fs := staged.Fields[f.spec.Name]
		if fs == nil {
			fs = &fieldState{Op: f.spec.Op}
			staged.Fields[f.spec.Name] = fs
		}
		fs.apply(vals[i], f.eval != nil)
	}

	newEvents := v.events + 1
	if v.store != nil {
		encoded, err := json.Marshal(staged)
		if err != nil {
			return fmt.Errorf("view %q: encode row %q: %w", v.spec.Name, key, err)
		}
		if err := v.store.Commit(channels.ViewSnapshot{
			Node:        v.spec.Node(),
			Cursor:      nextCursor,
			LastStateID: stateID,
			Events:      newEvents,
			Rows:        map[string]json.RawMessage{key: encoded},
		}); err != nil {
			return err
		}
	}

	v.rows[key] = staged
	v.events = newEvents
	if nextCursor != "" {
		v.cursor = nextCursor
	}
	if stateID != "" {
		v.lastStateID = stateID
		v.rememberStateLocked(stateID)
	}
	return nil
}

func (v *View) advanceOnly(stateID, nextCursor string) error {
	if stateID == "" && nextCursor == "" {
		return nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.store != nil && nextCursor != "" && nextCursor != v.cursor {
		if err := v.store.Commit(channels.ViewSnapshot{
			Node:        v.spec.Node(),
			Cursor:      nextCursor,
			LastStateID: stateID,
			Events:      v.events,
		}); err != nil {
			return err
		}
	}
	if nextCursor != "" {
		v.cursor = nextCursor
	}
	if stateID != "" {
		v.lastStateID = stateID
		v.rememberStateLocked(stateID)
	}
	return nil
}

// Get returns a fresh materialized row for key, or false if absent.
func (v *View) Get(key string) (map[string]any, bool) {
	v.mu.RLock()
	rs, ok := v.rows[key]
	if !ok {
		v.mu.RUnlock()
		return nil, false
	}
	row := rs.materialize()
	v.mu.RUnlock()
	return row, true
}

// List returns all materialized rows sorted by key ascending.
func (v *View) List() []map[string]any {
	v.mu.RLock()
	keys := slices.Sorted(maps.Keys(v.rows))
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, v.rows[k].materialize())
	}
	v.mu.RUnlock()
	return out
}

// Query filters, sorts and limits materialized rows according to q.
func (v *View) Query(q stepdef.ViewQuery) ([]map[string]any, error) {
	if err := ValidateQuery(q); err != nil {
		return nil, err
	}
	return ExecuteQuery(v.List(), q)
}

// Status returns safe operational metadata for monitoring.
func (v *View) Status() Status {
	v.mu.RLock()
	st := Status{
		Name:     v.spec.Name,
		Node:     v.spec.Node(),
		Status:   v.spec.Status,
		Start:    v.spec.Start,
		Durable:  v.spec.Durable,
		Mode:     v.mode,
		Keys:     len(v.rows),
		Events:   v.events,
		Dropped:  v.dropped,
		CaughtUp: v.caughtUp.Load(),
		Cursor:   v.cursor,
	}
	v.mu.RUnlock()
	return st
}

// DecodeSnapshotRows decodes persisted row blobs from a channels.ViewSnapshot
// into materialized row maps (for offline CLI inspection without a .dil file).
func DecodeSnapshotRows(snap channels.ViewSnapshot) ([]map[string]any, error) {
	keys := slices.Sorted(maps.Keys(snap.Rows))
	rows := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		var rs rowState
		if err := json.Unmarshal(snap.Rows[k], &rs); err != nil {
			return nil, fmt.Errorf("view %q: decode row %q: %w", snap.Name, k, err)
		}
		if rs.Key == "" {
			rs.Key = k
		}
		rows = append(rows, rs.materialize())
	}
	return rows, nil
}
