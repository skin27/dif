package channels

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

// ViewSnapshot holds the durable checkpoint and row states of a materialized
// view. Row values are opaque JSON blobs owned by the view engine.
type ViewSnapshot struct {
	Name        string                     `json:"name,omitempty"`
	Node        string                     `json:"node,omitempty"`
	Cursor      string                     `json:"cursor,omitempty"`
	LastStateID string                     `json:"lastStateId,omitempty"`
	Events      int64                      `json:"events,omitempty"`
	Rows        map[string]json.RawMessage `json:"rows,omitempty"`
}

// ViewStore provides crash-safe, atomic persistence for a durable materialized
// view in the channel journal. Each Commit writes updated rows together with
// the new history cursor and lastStateId in a single synced journal frame.
//
// Locks: mutations hold r.mu and then vs.mu, so compaction under r.mu can read
// state without re-acquiring vs.mu.
type ViewStore struct {
	r     *Runtime
	name  string
	mu    sync.RWMutex
	state ViewSnapshot
}

// HasJournal reports whether the channel runtime has an open durable journal.
func (r *Runtime) HasJournal() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.file != nil
}

// OpenViewStore opens or returns the durable ViewStore for name, taking over
// any state replayed from the channel journal.
func (r *Runtime) OpenViewStore(name string) (*ViewStore, error) {
	if name == "" {
		return nil, fmt.Errorf("invalid view name %q", name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.viewsMu.Lock()
	defer r.viewsMu.Unlock()
	if vs := r.views[name]; vs != nil {
		return vs, nil
	}
	if r.file == nil {
		return nil, fmt.Errorf("view %q is durable: the channel runtime has no storage directory; configure channels.directory", name)
	}
	state := ViewSnapshot{Name: name, Rows: map[string]json.RawMessage{}}
	if pending := r.pendingViews[name]; pending != nil {
		state = cloneViewSnapshot(*pending)
		state.Name = name
		if state.Rows == nil {
			state.Rows = map[string]json.RawMessage{}
		}
		delete(r.pendingViews, name)
	}
	vs := &ViewStore{r: r, name: name, state: state}
	if r.views == nil {
		r.views = map[string]*ViewStore{}
	}
	r.views[name] = vs
	return vs, nil
}

// Name returns the view name.
func (vs *ViewStore) Name() string { return vs.name }

// Snapshot returns a copy of the view's persisted state.
func (vs *ViewStore) Snapshot() ViewSnapshot {
	vs.mu.RLock()
	defer vs.mu.RUnlock()
	return cloneViewSnapshot(vs.state)
}

// Commit atomically writes delta (row updates + cursor + lastStateId + events)
// to the channel journal in a single synced frame and applies it in memory.
func (vs *ViewStore) Commit(delta ViewSnapshot) error {
	payload := delta
	payload.Name = "" // carried in record.Queue
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("view %s: %w", vs.name, err)
	}
	if len(data) > vs.r.config.MaxMessageBytes {
		return fmt.Errorf("view %s: update exceeds maxMessageBytes", vs.name)
	}
	vs.r.mu.Lock()
	defer vs.r.mu.Unlock()
	if err := vs.r.status(); err != nil {
		return err
	}
	vs.mu.Lock()
	defer vs.mu.Unlock()
	if err := vs.r.append(record{Op: "view.update", Queue: vs.name, Data: data}); err != nil {
		return err
	}
	applyViewDelta(&vs.state, delta)
	return nil
}

// Clear removes all persisted rows and resets the checkpoint for this view.
func (vs *ViewStore) Clear() error {
	vs.r.mu.Lock()
	defer vs.r.mu.Unlock()
	if err := vs.r.status(); err != nil {
		return err
	}
	vs.mu.Lock()
	defer vs.mu.Unlock()
	if err := vs.r.append(record{Op: "view.clear", Queue: vs.name}); err != nil {
		return err
	}
	vs.state = ViewSnapshot{Name: vs.name, Rows: map[string]json.RawMessage{}}
	return nil
}

func applyViewDelta(dst *ViewSnapshot, delta ViewSnapshot) {
	if delta.Node != "" {
		dst.Node = delta.Node
	}
	if delta.Cursor != "" {
		dst.Cursor = delta.Cursor
	}
	if delta.LastStateID != "" {
		dst.LastStateID = delta.LastStateID
	}
	if delta.Events > dst.Events {
		dst.Events = delta.Events
	}
	if len(delta.Rows) > 0 {
		if dst.Rows == nil {
			dst.Rows = map[string]json.RawMessage{}
		}
		for k, raw := range delta.Rows {
			if len(raw) == 0 || string(raw) == "null" {
				delete(dst.Rows, k)
				continue
			}
			dst.Rows[k] = append(json.RawMessage(nil), raw...)
		}
	}
}

func cloneViewSnapshot(src ViewSnapshot) ViewSnapshot {
	out := ViewSnapshot{
		Name:        src.Name,
		Node:        src.Node,
		Cursor:      src.Cursor,
		LastStateID: src.LastStateID,
		Events:      src.Events,
	}
	if src.Rows != nil {
		out.Rows = make(map[string]json.RawMessage, len(src.Rows))
		for k, raw := range src.Rows {
			out.Rows[k] = append(json.RawMessage(nil), raw...)
		}
	}
	return out
}

func (r *Runtime) replayView(rec record) error {
	if rec.Queue == "" {
		return fmt.Errorf("journal view record without a view name")
	}
	if r.pendingViews == nil {
		r.pendingViews = map[string]*ViewSnapshot{}
	}
	if rec.Op == "view.clear" {
		delete(r.pendingViews, rec.Queue)
		return nil
	}
	var delta ViewSnapshot
	if err := json.Unmarshal(rec.Data, &delta); err != nil {
		return fmt.Errorf("journal view %q: %w", rec.Queue, err)
	}
	dst := r.pendingViews[rec.Queue]
	if dst == nil {
		dst = &ViewSnapshot{Name: rec.Queue, Rows: map[string]json.RawMessage{}}
		r.pendingViews[rec.Queue] = dst
	}
	applyViewDelta(dst, delta)
	return nil
}

// compactViews writes the current state of all durable views (both opened and
// not yet opened) in chunked records bounded below MaxMessageBytes.
// The caller holds r.mu.
func (r *Runtime) compactViews(write func(record) error) error {
	chunkLimit := min(256<<10, max(16<<10, r.config.MaxMessageBytes/2))
	emit := func(name string, snap ViewSnapshot) error {
		keys := slices.Sorted(maps.Keys(snap.Rows))
		base := ViewSnapshot{
			Node:        snap.Node,
			Cursor:      snap.Cursor,
			LastStateID: snap.LastStateID,
			Events:      snap.Events,
		}
		if len(keys) == 0 {
			if base.Node == "" && base.Cursor == "" && base.LastStateID == "" && base.Events == 0 {
				return nil
			}
			data, err := json.Marshal(base)
			if err != nil {
				return err
			}
			return write(record{Op: "view.update", Queue: name, Data: data})
		}
		chunk := base
		chunk.Rows = map[string]json.RawMessage{}
		approx := 128
		flush := func() error {
			data, err := json.Marshal(chunk)
			if err != nil {
				return err
			}
			if err := write(record{Op: "view.update", Queue: name, Data: data}); err != nil {
				return err
			}
			chunk = ViewSnapshot{Rows: map[string]json.RawMessage{}}
			approx = 32
			return nil
		}
		for _, k := range keys {
			raw := snap.Rows[k]
			entrySize := len(k) + len(raw) + 8
			if len(chunk.Rows) > 0 && approx+entrySize > chunkLimit {
				if err := flush(); err != nil {
					return err
				}
			}
			chunk.Rows[k] = raw
			approx += entrySize
		}
		if len(chunk.Rows) > 0 {
			return flush()
		}
		return nil
	}

	r.viewsMu.RLock()
	defer r.viewsMu.RUnlock()
	for _, name := range slices.Sorted(maps.Keys(r.views)) {
		if err := emit(name, r.views[name].state); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(r.pendingViews)) {
		if err := emit(name, *r.pendingViews[name]); err != nil {
			return err
		}
	}
	return nil
}

// ReadViews reads persisted durable view snapshots from channels.journal in
// directory without acquiring the directory lock or modifying the file. It
// returns an empty map when channels.journal does not exist.
func ReadViews(directory string) (map[string]ViewSnapshot, error) {
	path := filepath.Join(directory, "channels.journal")
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]ViewSnapshot{}, nil
		}
		return nil, err
	}
	defer f.Close()

	out := map[string]*ViewSnapshot{}
	const maxReadRecord = 64<<20 + 64<<10
	for {
		var header [16]byte
		_, err := io.ReadFull(f, header[:])
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if string(header[:4]) != "DIF1" || crc32.ChecksumIEEE(header[:12]) != binary.BigEndian.Uint32(header[12:]) {
			return nil, fmt.Errorf("corrupt journal header")
		}
		size := binary.BigEndian.Uint32(header[4:8])
		if size > maxReadRecord {
			return nil, fmt.Errorf("journal record exceeds maximum size")
		}
		data := make([]byte, size)
		_, err = io.ReadFull(f, data)
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if crc32.ChecksumIEEE(data) != binary.BigEndian.Uint32(header[8:12]) {
			return nil, fmt.Errorf("corrupt journal record")
		}
		var rec record
		if err := json.Unmarshal(data, &rec); err != nil {
			return nil, err
		}
		switch rec.Op {
		case "view.clear":
			delete(out, rec.Queue)
		case "view.update":
			var delta ViewSnapshot
			if err := json.Unmarshal(rec.Data, &delta); err != nil {
				return nil, err
			}
			dst := out[rec.Queue]
			if dst == nil {
				dst = &ViewSnapshot{Name: rec.Queue, Rows: map[string]json.RawMessage{}}
				out[rec.Queue] = dst
			}
			applyViewDelta(dst, delta)
		}
	}
	res := make(map[string]ViewSnapshot, len(out))
	for k, v := range out {
		res[k] = cloneViewSnapshot(*v)
	}
	return res, nil
}
