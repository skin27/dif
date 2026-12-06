package history

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"dif/message"
)

// Errors of a Reader.
var (
	// ErrNotFound: there is no such state, or its record cannot be read.
	ErrNotFound = errors.New("history: state not found")
	// ErrExpired: the position or state is older than what is retained.
	ErrExpired = errors.New("history: expired: older than the retained history")
)

// Transition is one record of the history: what happened to a message at a
// step, and the state that made. It is what dif history prints as JSON.
type Transition struct {
	// ID is the id of the state the transition made; Parent is the state the
	// message was in before it ("" if it had none), and Joins are the other
	// states it was made from, as the outcomes a router gathered.
	ID     string   `json:"id"`
	Parent string   `json:"parent,omitempty"`
	Joins  []string `json:"joins,omitempty"`
	// Exec is the id of the first state of the execution the transition is
	// part of: one run of a message through a flow. The first transition of
	// an execution has its own ID here.
	Exec string `json:"exec"`

	MessageID     string `json:"messageId,omitempty"`
	CorrelationID string `json:"correlationId,omitempty"`
	CausationID   string `json:"causationId,omitempty"`
	TraceID       string `json:"traceId,omitempty"`

	Flow    string `json:"flow,omitempty"`
	Version string `json:"version,omitempty"`
	Step    string `json:"step,omitempty"`
	Kind    string `json:"kind,omitempty"`   // source, action, router, sink or error
	Scheme  string `json:"scheme,omitempty"` // the scheme of the step's URI, never the URI
	Link    int    `json:"link"`             // the outbound link of a routed transition; else -1
	Status  string `json:"status"`

	Time     time.Time     `json:"time"` // the start of the step
	Duration time.Duration `json:"durationNanos"`

	Error      string `json:"error,omitempty"`
	ErrorClass string `json:"errorClass,omitempty"`
	Handler    string `json:"handler,omitempty"`
	Attempts   int    `json:"attempts,omitempty"`
	Detached   bool   `json:"detached,omitempty"`
	// Note, of a replayed or resumed transition: why the message continues
	// here and the keys a replay changed, never a value.
	Note string `json:"note,omitempty"`
	// Snapshot: the record holds the whole message, not what changed.
	Snapshot bool `json:"snapshot,omitempty"`

	// Changes is what the transition changed in the message (for a snapshot:
	// every key, set). Only filled when asked for (Filter.Changes, Get,
	// Message, Timeline with Changes).
	Changes []Change `json:"changes,omitempty"`

	// Position is where the record is, and Next where the record after it
	// starts: the cursor to resume a Scan after this transition.
	Position Position `json:"position"`
	Next     Position `json:"next"`
}

// Output reports whether the transition is a message leaving its step: a
// message received at the source or released by a step, a step that is not a
// router completing, or a router sending a message along a link. A replayed
// or resumed transition is not: the message is put back where it was, and
// what left the step then is already an output of the execution it was in.
func (t Transition) Output() bool {
	switch t.Status {
	case StatusReceived, StatusReleased, StatusRouted:
		return true
	case StatusCompleted:
		return t.Kind != kindRouter
	}
	return false
}

// End reports whether the transition is the end of its execution.
func (t Transition) End() bool { return isEnd(t.Status) }

func isEnd(status string) bool {
	return len(status) > len(exchangePrefix) && status[:len(exchangePrefix)] == exchangePrefix
}

// Filter selects transitions; the zero Filter selects all. Every field that
// is set must match.
type Filter struct {
	MessageID, CorrelationID, TraceID string
	Exec                              string // the transitions of this execution
	Flow, Step                        string
	Status                            []string // any of these
	Since, Until                      time.Time
	// Where selects the transitions that set a key of the message to a value
	// (compared as text): a header as a step set it, or, on the first state
	// of an execution and on every other snapshot, as the message had it.
	Where map[string]string
	// Field selects transitions that modified this field path (a top-level key
	// or a dotted path inside an OpPatch such as "body.customer.segment").
	Field string
	// Changes fills Transition.Changes.
	Changes bool
}

// State is a message as it was in a state.
type State struct {
	Transition Transition      // the transition that made the state, with its changes
	Message    message.Message // the message; its metadata.state is the id of the state
	// Incomplete lists the keys whose value is missing, because the history
	// stored it as omitted (too large, or of a type it cannot store).
	Incomplete []string
}

// Reader reads the history in a directory. It takes no lock and keeps no
// file open between calls, so it works beside a Writer in this or another
// process, and on a history nobody writes any more. A Reader is safe for
// concurrent use.
type Reader struct {
	dir        string
	flush      func() error // of the Writer it belongs to; nil for a directory
	activePlan func(segment uint64, f Filter, execs map[string]bool) (segmentPlan, bool)
	disableIdx bool // for testing/benchmarking unindexed parity

	idxMu    sync.Mutex
	idxCache map[uint64]cachedIndex
}

// OpenReader returns a Reader of the history in dir, the history directory
// itself (for a channels directory: its "history" subdirectory).
func OpenReader(dir string) (*Reader, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("history: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("history: %s is not a directory", dir)
	}
	return &Reader{dir: dir}, nil
}

// sync makes the writer of this process, if the Reader belongs to one, write
// what it has buffered. That recording stopped is not a reason not to read.
func (r *Reader) sync() {
	if r.flush != nil {
		_ = r.flush()
	}
}

// Oldest returns the position of the oldest retained record: where to start
// (again) after ErrExpired. It is the zero Position for an empty history.
func (r *Reader) Oldest() (Position, error) {
	segs, err := listSegments(r.dir)
	if err != nil || len(segs) == 0 {
		return Position{}, err
	}
	return Position{Segment: segs[0]}, nil
}

// CheckPosition reports whether p is a position of this history, as Scan
// returns them: the zero Position, the start of a retained segment, the end
// of a segment file, or an offset at which a frame header checks out. In a
// segment that is not the newest it also accepts what a crash can leave
// after the last whole record, which Scan takes as the end of the segment:
// an offset with fewer bytes left than a frame header, an offset beyond the
// size of the file (records lost), and one followed by zeros only. A p in a
// segment older than the retained ones is ErrExpired; any other p is
// ErrNotFound. Scan does not check: it takes a position beyond the newest
// segment as "nothing yet", and one inside a frame as a torn end, so a cursor
// of another history would hide transitions without an error.
func (r *Reader) CheckPosition(p Position) error {
	r.sync()
	if p.IsZero() {
		return nil
	}
	notFound := fmt.Errorf("%w: %s is not a position of this history", ErrNotFound, p)
	if p.Segment == 0 { // segments are numbered from 1
		return notFound
	}
	segs, err := listSegments(r.dir)
	if err != nil {
		return fmt.Errorf("history: %w", err)
	}
	if len(segs) > 0 && p.Segment < segs[0] {
		return ErrExpired
	}
	i := sort.Search(len(segs), func(i int) bool { return segs[i] >= p.Segment })
	if i == len(segs) || segs[i] != p.Segment {
		return notFound
	}
	if p.Offset == 0 {
		return nil
	}
	sealed := i < len(segs)-1
	f, err := openSegmentFile(segmentPath(r.dir, p.Segment))
	if err != nil {
		if os.IsNotExist(err) { // dropped since the listing
			return ErrExpired
		}
		return fmt.Errorf("history: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("history: %w", err)
	}
	size := info.Size()
	switch {
	case p.Offset == size:
		return nil
	case p.Offset > size:
		if sealed {
			return nil // records lost in a crash
		}
		return notFound
	case sealed && size-p.Offset < headerSize:
		return nil // a frame cut off in its header
	}
	var h [headerSize]byte
	if _, err := f.ReadAt(h[:], p.Offset); err != nil {
		if err == io.EOF { // the newest segment: a frame not yet whole
			return notFound
		}
		return fmt.Errorf("history: %w", err)
	}
	if _, _, ok := parseHeader(h[:]); ok {
		return nil
	}
	if sealed {
		zeros, err := onlyZeros(f, p.Offset, size)
		if err != nil {
			return fmt.Errorf("history: %w", err)
		}
		if zeros {
			return nil // a tail the file system filled with zeros in a crash
		}
	}
	return notFound
}

// onlyZeros reports whether the bytes of f from off to size are all zero. It
// stops at the first byte that is not.
func onlyZeros(f *os.File, off, size int64) (bool, error) {
	buf := make([]byte, 64<<10)
	for off < size {
		n, err := f.ReadAt(buf[:min(int64(len(buf)), size-off)], off)
		for _, b := range buf[:n] {
			if b != 0 {
				return false, nil
			}
		}
		off += int64(n)
		if err == io.EOF {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
	return true, nil
}

// Scan calls fn with the transitions that match f, in log order, starting at
// from, until fn returns false, the log ends or ctx is done. It returns the
// position after the last record it examined, matching or not: persist it and
// pass it to the next Scan to continue there, which delivers every transition
// at least once. A from older than the retained history is ErrExpired.
func (r *Reader) Scan(ctx context.Context, from Position, f Filter, fn func(Transition) bool) (Position, error) {
	r.sync()
	mt := newMatcher(f)
	var failed error
	next, err := r.scanFiltered(ctx, from, f, nil, mt.pre, func(pos, next Position, m *meta, data []byte) bool {
		t, ok, err := mt.transition(pos, next, m, data)
		if err != nil {
			failed = err
			return false
		}
		return !ok || fn(t)
	})
	if err == nil {
		err = failed
	}
	return next, err
}

// Last returns the last n transitions that match f, oldest first; all of
// them when n is 0 or less. It reads the newest segments first and stops as
// soon as it has n.
func (r *Reader) Last(ctx context.Context, f Filter, n int) ([]Transition, error) {
	r.sync()
	segs, err := listSegments(r.dir)
	if err != nil {
		return nil, fmt.Errorf("history: %w", err)
	}
	mt := newMatcher(f)
	var out []Transition
	for i := len(segs) - 1; i >= 0 && (n <= 0 || len(out) < n); i-- {
		var part []Transition
		var failed error
		_, _, err := r.scanSegmentFiltered(ctx, segs[i], 0, f, nil, mt.pre, func(pos, next Position, m *meta, data []byte) bool {
			t, ok, err := mt.transition(pos, next, m, data)
			if err != nil {
				failed = err
				return false
			}
			if ok {
				part = append(part, t)
				if n > 0 && len(part) >= 2*n {
					part = append(part[:0], part[len(part)-n:]...)
				}
			}
			return true
		})
		if err == nil {
			err = failed
		}
		if os.IsNotExist(err) {
			continue // dropped since the listing
		}
		if err != nil {
			return nil, err
		}
		out = append(part, out...)
	}
	if n > 0 && len(out) > n {
		out = out[len(out)-n:]
	}
	return out, nil
}

// Get returns the transition that made state id, with its changes.
func (r *Reader) Get(id string) (Transition, error) {
	r.sync()
	pos, _, ok := parseState(id)
	if !ok {
		return Transition{}, fmt.Errorf("%w: %q is not a state id", ErrNotFound, id)
	}
	files := segmentFiles{dir: r.dir}
	defer files.close()
	m, data, next, err := files.readAt(pos)
	if err != nil {
		return Transition{}, err
	}
	return transitionOf(pos, next, m, data, true)
}

// maxChain bounds the records between a state and its snapshot.
const maxChain = 4096

// Message returns the message as it was in state id. It reads the record of
// the state and follows Parent back to the nearest snapshot, which is in the
// same execution, then makes the changes forward. The message it returns has
// id as its metadata.state, so that what is done with it continues from that
// state. Values the history did not store are listed in State.Incomplete.
func (r *Reader) Message(id string) (State, error) {
	r.sync()
	return r.message(id)
}

func (r *Reader) message(id string) (State, error) {
	pos, _, ok := parseState(id)
	if !ok {
		return State{}, fmt.Errorf("%w: %q is not a state id", ErrNotFound, id)
	}
	files := segmentFiles{dir: r.dir}
	defer files.close()
	m, data, next, err := files.readAt(pos)
	if err != nil {
		return State{}, err
	}
	t, err := transitionOf(pos, next, m, data, true)
	if err != nil {
		return State{}, err
	}
	var chain [][]change
	for at := pos; ; {
		cs, err := decodeChanges(data)
		if err != nil {
			return State{}, err
		}
		chain = append(chain, cs)
		if m.Full {
			break
		}
		parent, _, ok := parseState(m.Parent)
		if !ok || !parent.Before(at) || len(chain) > maxChain {
			return State{}, fmt.Errorf("%w: state %s has no snapshot to start from", ErrNotFound, id)
		}
		if m, data, _, err = files.readAt(parent); err != nil {
			return State{}, err
		}
		at = parent
	}
	msg, incomplete := message.Message{}, map[string]bool{}
	for i := len(chain) - 1; i >= 0; i-- {
		if err := apply(msg, incomplete, chain[i]); err != nil {
			return State{}, err
		}
	}
	msg[message.State] = t.ID
	st := State{Transition: t, Message: msg}
	for k := range incomplete {
		st.Incomplete = append(st.Incomplete, k)
	}
	sort.Strings(st.Incomplete)
	return st, nil
}

// Timeline returns every transition of the executions in which a transition
// matches f, in log order: a message from the moment a flow received it to
// the end of that exchange, with the branches, parts and error routes in
// between. With f.Changes each has its changes. It has no bound: see
// TimelineLimit.
func (r *Reader) Timeline(ctx context.Context, f Filter) ([]Transition, error) {
	list, _, err := r.TimelineLimit(ctx, f, 0)
	return list, err
}

// TimelineLimit is Timeline with at most limit transitions: the first limit
// in log order, and truncated true when there are more; no bound when limit
// is 0 or less. It also collects at most limit+1 executions: each has a
// transition, so with more the list is cut anyway. They are the first in which
// a transition matches f. When every execution's first retained transition
// matches f, as it does for a message id (and a flow) that does not change in
// the middle of an execution, the list is a prefix of the one without a
// limit. A filter of only Exec is not searched for: the execution starts at
// that state, or at the oldest retained record when the state was dropped
// already. A segment that retention drops while the timeline is read could
// leave a hole in it: that is ErrExpired, and asking again gives the
// timeline of what is retained then.
func (r *Reader) TimelineLimit(ctx context.Context, f Filter, limit int) (list []Transition, truncated bool, err error) {
	r.sync()
	from, err := r.Oldest() // where a search starts to read
	if err != nil {
		return nil, false, fmt.Errorf("history: %w", err)
	}
	execs, start, err := r.timelineExecs(ctx, f, limit)
	if err != nil {
		return nil, false, err
	}
	if len(execs) > 0 {
		if oldest, err := r.Oldest(); err == nil && start.Before(oldest) {
			start = oldest // the first states of an execution were dropped already
		}
		if onlyExec(f) {
			from = start // nothing was searched
		}
		if list, truncated, err = r.timelineOf(ctx, f, execs, start, limit); err != nil {
			return list, truncated, err
		}
	} else if onlyExec(f) {
		return nil, false, nil // nothing was read
	}
	oldest, err := r.Oldest()
	switch {
	case err != nil:
		return nil, false, fmt.Errorf("history: %w", err)
	case from.Segment < oldest.Segment:
		return nil, false, fmt.Errorf("%w: a segment was dropped while the timeline was read", ErrExpired)
	}
	return list, truncated, nil
}

// timelineOf reads the transitions of execs from start on, in log order: at
// most limit of them when limit is more than 0, and truncated true when there
// are more.
func (r *Reader) timelineOf(ctx context.Context, f Filter, execs map[string]bool, start Position, limit int) (list []Transition, truncated bool, err error) {
	open := len(execs)
	var failed error
	// A scan of an index can deliver a record twice: it starts a segment
	// again from where it entered it when the index of the active segment
	// knows a record that is not written yet. Each is taken once.
	furthest := start
	_, err = r.scanFiltered(ctx, start, Filter{}, execs, nil, func(pos, next Position, m *meta, data []byte) bool {
		if pos.Before(furthest) {
			return true // delivered already
		}
		furthest = next
		exec := m.Exec
		if exec == "" {
			exec = stateID(pos.Segment, pos.Offset, m.Depth)
		}
		if !execs[exec] {
			return true
		}
		if limit > 0 && len(list) == limit {
			truncated = true
			return false
		}
		t, err := transitionOf(pos, next, m, data, f.Changes)
		if err != nil {
			failed = err
			return false
		}
		list = append(list, t)
		if isEnd(m.Status) { // nothing of an execution follows its end
			open--
		}
		return open > 0
	})
	if err == nil {
		err = failed
	}
	return list, truncated, err
}

// timelineExecs returns the executions of a timeline and the position of the
// first state of the oldest of them: of the first limit+1 executions (all of
// them when limit is 0 or less) in which a transition matches f. A filter of
// only Exec is the one execution, without a search.
func (r *Reader) timelineExecs(ctx context.Context, f Filter, limit int) (map[string]bool, Position, error) {
	if onlyExec(f) {
		t, err := r.transitionAt(f.Exec)
		switch {
		case errors.Is(err, ErrExpired): // its first states were dropped: the rest may not be
			return map[string]bool{f.Exec: true}, Position{}, nil
		case errors.Is(err, ErrNotFound):
			return nil, Position{}, nil
		case err != nil:
			return nil, Position{}, err
		case t.Exec != f.Exec: // a state, but not the first of an execution
			return nil, Position{}, nil
		}
		return map[string]bool{f.Exec: true}, t.Position, nil
	}
	probe := f
	probe.Changes = false
	mt := newMatcher(probe)
	execs := map[string]bool{}
	var start Position
	var failed error
	if _, err := r.scanFiltered(ctx, Position{}, probe, nil, mt.pre, func(pos, next Position, m *meta, data []byte) bool {
		t, ok, err := mt.transition(pos, next, m, data)
		if err != nil {
			failed = err
			return false
		}
		if ok && !execs[t.Exec] {
			if p, _, ok := parseState(t.Exec); ok && (len(execs) == 0 || p.Before(start)) {
				start = p
			}
			execs[t.Exec] = true
		}
		return limit <= 0 || len(execs) <= limit
	}); err != nil {
		return nil, Position{}, err
	}
	if failed != nil {
		return nil, Position{}, failed
	}
	return execs, start, nil
}

// transitionAt is Get without the changes: the meta of one record, without
// decoding what it holds.
func (r *Reader) transitionAt(id string) (Transition, error) {
	pos, _, ok := parseState(id)
	if !ok {
		return Transition{}, fmt.Errorf("%w: %q is not a state id", ErrNotFound, id)
	}
	files := segmentFiles{dir: r.dir}
	defer files.close()
	m, data, next, err := files.readAt(pos)
	if err != nil {
		return Transition{}, err
	}
	return transitionOf(pos, next, m, data, false)
}

// onlyExec reports whether f selects by Exec and nothing else.
func onlyExec(f Filter) bool {
	return f.Exec != "" && f.MessageID == "" && f.CorrelationID == "" && f.TraceID == "" && f.Flow == "" && f.Step == "" &&
		len(f.Status) == 0 && f.Since.IsZero() && f.Until.IsZero() && len(f.Where) == 0 && f.Field == ""
}

// Outputs calls fn with every message that left step of flow, in log order,
// starting at from: the transitions for which Output is true, each with the
// message as it was then. An empty flow or step matches every flow or step.
// It returns the position to continue at, as Scan does. An output whose
// message cannot be put together again, because retention already dropped
// its snapshot or the record is damaged, is passed over.
func (r *Reader) Outputs(ctx context.Context, flow, step string, from Position, fn func(Transition, State) bool) (Position, error) {
	return r.Outcomes(ctx, flow, step, Select{Outputs: true}, from, func(t Transition, st State, ok bool) bool {
		return !ok || fn(t, st)
	})
}

// Select says which transitions of a step Outcomes passes on.
type Select struct {
	Outputs  bool // those for which Transition.Output is true: the message left the step
	Failures bool // StatusFailed: the step failed, with the message as it was when it did
}

// Outcomes is Outputs for what s selects: the messages that left step of
// flow, those that failed there, or both, in log order. Unlike Outputs it
// does not pass over a transition whose message cannot be put together again
// (retention dropped its snapshot, or the record is damaged): fn gets it with
// ok false and a State that holds only the transition, so that a reader with
// a position of its own knows that it missed one.
func (r *Reader) Outcomes(ctx context.Context, flow, step string, s Select, from Position, fn func(t Transition, st State, ok bool) bool) (Position, error) {
	r.sync()
	of := Filter{Flow: flow, Step: step}
	if s.Outputs {
		of.Status = append(of.Status, StatusReceived, StatusReleased, StatusRouted, StatusCompleted)
	}
	if s.Failures {
		of.Status = append(of.Status, StatusFailed)
	}
	mt := newMatcher(of)
	return r.scanFiltered(ctx, from, of, nil, mt.pre, func(pos, next Position, m *meta, data []byte) bool {
		t, ok, err := mt.transition(pos, next, m, data)
		if err != nil || !ok || !(s.Outputs && t.Output() || s.Failures && t.Status == StatusFailed) {
			return true
		}
		st, err := r.message(t.ID)
		if err != nil {
			return fn(t, State{Transition: t}, false)
		}
		return fn(t, st, true)
	})
}

// End returns the position after the last whole record: where a Scan that
// is to see only what is written from now on starts. It reads the newest
// segment to find it, and is the zero Position for an empty history.
func (r *Reader) End() (Position, error) {
	r.sync()
	segs, err := listSegments(r.dir)
	if err != nil || len(segs) == 0 {
		return Position{}, err
	}
	none := func(Position, []byte) bool { return false }
	return r.scan(context.Background(), Position{Segment: segs[len(segs)-1]}, none, nil)
}

// scan reads the records from from on and calls fn with each, until fn
// returns false. pre, if not nil, sees the undecoded meta first and passes
// over a record by returning false. It returns the position after the last
// record it read.
func (r *Reader) scan(ctx context.Context, from Position, pre func(Position, []byte) bool, fn func(pos, next Position, m *meta, data []byte) bool) (Position, error) {
	return r.scanFiltered(ctx, from, Filter{}, nil, pre, fn)
}

func (r *Reader) scanFiltered(ctx context.Context, from Position, f Filter, execs map[string]bool, pre func(Position, []byte) bool, fn func(pos, next Position, m *meta, data []byte) bool) (Position, error) {
	segs, err := listSegments(r.dir)
	if err != nil {
		return from, fmt.Errorf("history: %w", err)
	}
	if len(segs) == 0 {
		return from, nil
	}
	pos := from
	if from.IsZero() {
		pos = Position{Segment: segs[0]}
	} else if from.Segment < segs[0] {
		return from, ErrExpired
	}
	i := sort.Search(len(segs), func(i int) bool { return segs[i] >= pos.Segment })
	if i == len(segs) {
		return from, nil // ahead of the log: nothing yet
	}
	if segs[i] != pos.Segment {
		pos = Position{Segment: segs[i]}
	}
	for ; i < len(segs); i++ {
		end, stopped, err := r.scanSegmentFiltered(ctx, segs[i], pos.Offset, f, execs, pre, fn)
		if os.IsNotExist(err) { // dropped since the listing
			if !from.IsZero() && segs[i] == from.Segment {
				return from, ErrExpired
			}
			err = nil
		} else {
			pos = Position{segs[i], end}
		}
		if err != nil || stopped {
			return pos, err
		}
		if i+1 < len(segs) {
			// The segment ended, or its next frame is torn or damaged: with
			// a later segment, nothing more will come of this one.
			pos = Position{Segment: segs[i+1]}
		}
	}
	return pos, nil
}

func (r *Reader) invalidateCachedIndex(seg uint64) {
	r.idxMu.Lock()
	delete(r.idxCache, seg)
	r.idxMu.Unlock()
}

func (r *Reader) segmentPlanFor(segment uint64, f Filter, execs map[string]bool) (segmentPlan, bool) {
	if r.disableIdx {
		return segmentPlan{}, false
	}
	if r.activePlan != nil {
		if p, ok := r.activePlan(segment, f, execs); ok {
			return p, true
		}
	}
	path := indexPath(r.dir, segment)
	fi, err := os.Stat(path)
	if err != nil {
		r.invalidateCachedIndex(segment)
		return segmentPlan{}, false
	}
	r.idxMu.Lock()
	if c, ok := r.idxCache[segment]; ok && c.size == fi.Size() && c.modTime.Equal(fi.ModTime()) {
		idx := c.idx
		r.idxMu.Unlock()
		return idx.plan(f, execs), true
	}
	r.idxMu.Unlock()

	idx, ok := readIndexFile(path, segment)
	if !ok {
		r.invalidateCachedIndex(segment)
		return segmentPlan{}, false
	}
	if dhlInfo, err := os.Stat(segmentPath(r.dir, segment)); err != nil || dhlInfo.Size() > idx.EndOffset {
		r.invalidateCachedIndex(segment)
		return segmentPlan{}, false
	}
	r.idxMu.Lock()
	if r.idxCache == nil {
		r.idxCache = map[uint64]cachedIndex{}
	}
	if len(r.idxCache) >= 256 {
		clear(r.idxCache)
	}
	r.idxCache[segment] = cachedIndex{size: fi.Size(), modTime: fi.ModTime(), idx: idx}
	r.idxMu.Unlock()
	return idx.plan(f, execs), true
}

func (r *Reader) scanSegmentFiltered(ctx context.Context, segment uint64, offset int64, f Filter, execs map[string]bool, pre func(Position, []byte) bool, fn func(pos, next Position, m *meta, data []byte) bool) (end int64, stopped bool, err error) {
	plan, hasIdx := r.segmentPlanFor(segment, f, execs)
	if !hasIdx || (!plan.skip && !plan.indexed) {
		return r.scanSegment(ctx, segment, offset, pre, fn)
	}
	if plan.skip {
		if !plan.live && offset > 0 {
			if _, err := os.Stat(segmentPath(r.dir, segment)); err != nil {
				return offset, false, err
			}
		}
		if plan.endOffset > offset {
			return plan.endOffset, false, nil
		}
		return offset, false, nil
	}
	// Jump directly to candidate offsets inside the segment.
	start := sort.Search(len(plan.offsets), func(i int) bool { return plan.offsets[i] >= offset })
	if start == len(plan.offsets) {
		if !plan.live && offset > 0 {
			if _, err := os.Stat(segmentPath(r.dir, segment)); err != nil {
				return offset, false, err
			}
		}
		if plan.endOffset > offset {
			return plan.endOffset, false, nil
		}
		return offset, false, nil
	}
	file, err := openSegmentFile(segmentPath(r.dir, segment))
	if err != nil {
		return offset, false, err
	}
	if !plan.live {
		if fi, statErr := file.Stat(); statErr == nil && fi.Size() > plan.endOffset {
			file.Close()
			return r.scanSegment(ctx, segment, offset, pre, fn)
		}
	}
	defer file.Close()
	var buf []byte
	for n, off := range plan.offsets[start:] {
		if n&0xff == 0 && ctx.Err() != nil {
			return offset, true, ctx.Err()
		}
		head, data, size, err := readFrame(io.NewSectionReader(file, off, 1<<62), &buf)
		if err == io.EOF || err == errTorn {
			// Index offset did not point to a valid frame: fall back safely.
			file.Close()
			return r.scanSegment(ctx, segment, offset, pre, fn)
		}
		if err != nil {
			return offset, false, fmt.Errorf("history: %w", err)
		}
		pos := Position{segment, off}
		nextOff := off + size
		if pre != nil && !pre(pos, head) {
			continue
		}
		var m meta
		if err := json.Unmarshal(head, &m); err != nil || m.Status == statusSegment {
			continue
		}
		if !fn(pos, Position{segment, nextOff}, &m, data) {
			return nextOff, true, nil
		}
	}
	if plan.endOffset > offset {
		return plan.endOffset, false, nil
	}
	return offset, false, nil
}

// scanSegment reads the records of one segment from offset on. It returns
// the offset after the last whole frame it read, and whether fn stopped it.
// A frame that is cut off or damaged ends the reading there without an error:
// in the newest segment it is what is being written.
func (r *Reader) scanSegment(ctx context.Context, segment uint64, offset int64, pre func(Position, []byte) bool, fn func(pos, next Position, m *meta, data []byte) bool) (end int64, stopped bool, err error) {
	f, err := openSegmentFile(segmentPath(r.dir, segment))
	if err != nil {
		return offset, false, err
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return offset, false, fmt.Errorf("history: %w", err)
		}
	}
	br := bufio.NewReaderSize(f, 64<<10)
	var buf []byte
	for n := 0; ; n++ {
		if n&0xff == 0 && ctx.Err() != nil {
			return offset, true, ctx.Err()
		}
		head, data, size, err := readFrame(br, &buf)
		if err == io.EOF || err == errTorn {
			return offset, false, nil
		}
		if err != nil {
			return offset, false, fmt.Errorf("history: %w", err)
		}
		pos := Position{segment, offset}
		offset += size
		if pre != nil && !pre(pos, head) {
			continue
		}
		var m meta
		if err := json.Unmarshal(head, &m); err != nil || m.Status == statusSegment {
			continue // not a transition; a frame that is whole but unreadable is passed over
		}
		if !fn(pos, Position{segment, offset}, &m, data) {
			return offset, true, nil
		}
	}
}

// openSegmentFile opens a segment for reading. A segment the writer is
// deleting at this moment is waited for: it is gone a moment later, and the
// caller then finds that it does not exist.
func openSegmentFile(path string) (*os.File, error) {
	for attempt := 1; ; attempt++ {
		f, err := os.Open(path)
		if err == nil || !beingDropped(err) || attempt == 25 {
			return f, err
		}
		time.Sleep(time.Duration(attempt) * time.Millisecond)
	}
}

// segmentFiles reads records at positions, keeping the segments it opened
// until close.
type segmentFiles struct {
	dir   string
	files map[uint64]*os.File
}

func (s *segmentFiles) close() {
	for _, f := range s.files {
		f.Close()
	}
}

// readAt reads the record at pos.
func (s *segmentFiles) readAt(pos Position) (*meta, []byte, Position, error) {
	f := s.files[pos.Segment]
	if f == nil {
		var err error
		if f, err = openSegmentFile(segmentPath(s.dir, pos.Segment)); err != nil {
			if os.IsNotExist(err) {
				if segs, lerr := listSegments(s.dir); lerr == nil && len(segs) > 0 && pos.Segment < segs[0] {
					return nil, nil, Position{}, ErrExpired
				}
				return nil, nil, Position{}, ErrNotFound
			}
			return nil, nil, Position{}, fmt.Errorf("history: %w", err)
		}
		if s.files == nil {
			s.files = map[uint64]*os.File{}
		}
		s.files[pos.Segment] = f
	}
	var buf []byte
	head, data, size, err := readFrame(io.NewSectionReader(f, pos.Offset, 1<<62), &buf)
	if err != nil {
		if err == io.EOF || err == errTorn {
			return nil, nil, Position{}, ErrNotFound
		}
		return nil, nil, Position{}, fmt.Errorf("history: %w", err)
	}
	var m meta
	if err := json.Unmarshal(head, &m); err != nil || m.Status == statusSegment {
		return nil, nil, Position{}, ErrNotFound
	}
	return &m, data, Position{pos.Segment, pos.Offset + size}, nil
}

// transitionOf makes the Transition of the record at pos.
func transitionOf(pos, next Position, m *meta, data []byte, withChanges bool) (Transition, error) {
	t := Transition{
		ID: stateID(pos.Segment, pos.Offset, m.Depth), Parent: m.Parent, Joins: m.Joins, Exec: m.Exec,
		MessageID: m.Message, CorrelationID: m.Corr, CausationID: m.Cause, TraceID: m.Trace,
		Flow: m.Flow, Version: m.Version, Step: m.Step, Kind: m.Kind, Scheme: m.Scheme, Link: -1, Status: m.Status,
		Time: time.Unix(0, m.Time), Duration: time.Duration(m.Duration),
		Error: m.Error, ErrorClass: m.Class, Handler: m.Handler, Attempts: m.Attempts, Detached: m.Detached, Note: m.Note,
		Snapshot: m.Full, Position: pos, Next: next,
	}
	if t.Exec == "" {
		t.Exec = t.ID
	}
	if m.Link != nil {
		t.Link = *m.Link
	}
	if withChanges {
		cs, err := decodeChanges(data)
		if err == nil {
			t.Changes, err = publicChanges(cs)
		}
		if err != nil {
			return t, err
		}
	}
	return t, nil
}

// matcher is a Filter prepared for a scan.
type matcher struct {
	f       Filter
	needles [][]byte // texts every matching meta holds, undecoded
	status  map[string]bool
	where   [][]byte // the keys of Where, as they are in the data
}

func newMatcher(f Filter) *matcher {
	mt := &matcher{f: f}
	// An id is in the meta as it is, unless JSON writes it differently.
	for _, s := range []string{f.MessageID, f.CorrelationID, f.TraceID, f.Flow, f.Step} {
		if s != "" && plain(s) {
			mt.needles = append(mt.needles, []byte(`"`+s+`"`))
		}
	}
	if len(f.Status) > 0 {
		mt.status = map[string]bool{}
		for _, s := range f.Status {
			mt.status[s] = true
		}
	}
	for k := range f.Where {
		if plain(k) && !strings.ContainsRune(k, '.') {
			mt.where = append(mt.where, []byte(`"`+k+`"`))
		}
	}
	return mt
}

// plain reports whether JSON writes s as it is.
func plain(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c >= 0x7f || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			return false
		}
	}
	return true
}

// pre passes over a record whose undecoded meta cannot match.
func (mt *matcher) pre(_ Position, head []byte) bool {
	for _, n := range mt.needles {
		if !bytes.Contains(head, n) {
			return false
		}
	}
	return true
}

// transition returns the Transition of a record if it matches the filter.
func (mt *matcher) transition(pos, next Position, m *meta, data []byte) (Transition, bool, error) {
	f := &mt.f
	switch {
	case f.MessageID != "" && m.Message != f.MessageID,
		f.CorrelationID != "" && m.Corr != f.CorrelationID,
		f.TraceID != "" && m.Trace != f.TraceID,
		f.Flow != "" && m.Flow != f.Flow,
		f.Step != "" && m.Step != f.Step,
		mt.status != nil && !mt.status[m.Status],
		!f.Since.IsZero() && m.Time < f.Since.UnixNano(),
		!f.Until.IsZero() && m.Time > f.Until.UnixNano():
		return Transition{}, false, nil
	}
	if f.Exec != "" && m.Exec != f.Exec && (m.Exec != "" || stateID(pos.Segment, pos.Offset, m.Depth) != f.Exec) {
		return Transition{}, false, nil
	}
	if len(f.Where) > 0 || f.Field != "" {
		if len(f.Where) > 0 {
			for _, n := range mt.where {
				if !bytes.Contains(data, n) {
					return Transition{}, false, nil
				}
			}
		}
		cs, err := decodeChanges(data)
		if err != nil {
			return Transition{}, false, nil // a record that cannot be read does not match
		}
		if len(f.Where) > 0 && !setAll(cs, f.Where) {
			return Transition{}, false, nil
		}
		if f.Field != "" && !modifiesField(cs, f.Field) {
			return Transition{}, false, nil
		}
	}
	t, err := transitionOf(pos, next, m, data, f.Changes)
	return t, err == nil, err
}

func modifiesField(cs []change, field string) bool {
	for _, c := range cs {
		if c.Key == field {
			return true
		}
		if c.Op == OpPatch {
			for _, p := range c.Patch {
				if c.Key+"."+p.Path == field {
					return true
				}
			}
		}
	}
	return false
}

// setAll reports whether the changes set every key of where to its value,
// including nested fields set by OpPatch (as "<key>.<path>").
func setAll(cs []change, where map[string]string) bool {
	matched := map[string]bool{}
	for _, c := range cs {
		if want, ok := where[c.Key]; ok && c.Op == OpSet && c.Value != nil {
			pub, err := publicChanges([]change{c})
			if err != nil || valueText(pub[0].Value) != want {
				return false
			}
			matched[c.Key] = true
		}
		if c.Op == OpPatch {
			for _, p := range c.Patch {
				fullPath := c.Key + "." + p.Path
				want, ok := where[fullPath]
				if !ok || p.Op != OpSet || p.Value == nil {
					continue
				}
				v, err := decodePatchValue(p.Value)
				if err != nil || valueText(v) != want {
					return false
				}
				matched[fullPath] = true
			}
		}
	}
	return len(matched) == len(where)
}

// ParseSince reads a point in time as a search takes it: how long ago, as a
// Go duration such as 15m or 24h, or a time in RFC 3339.
func ParseSince(s string, now time.Time) (time.Time, error) {
	if d, err := time.ParseDuration(s); err == nil {
		if d < 0 {
			return time.Time{}, fmt.Errorf("history: %q is in the future", s)
		}
		return now.Add(-d), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("history: %q is neither a duration such as 15m nor an RFC 3339 time", s)
}
