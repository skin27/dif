package history

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"dif/message"
)

// Options are the limits of a Writer. The zero value of every field is its
// default.
type Options struct {
	MaxBytes     int64 // the size of the history; default 1 GiB
	SegmentBytes int64 // the size of a segment; 0 means MaxBytes/16, between 1 MiB and 64 MiB
	// Retention drops segments older than this; 0 keeps them until MaxBytes.
	Retention time.Duration
	// SyncInterval is how often what was written is fsynced; default 1 second.
	SyncInterval  time.Duration
	SnapshotEvery int // a snapshot at least every this many records of a message; default 32
	MaxValueBytes int // larger values are stored as omitted; default 1 MiB
	// SyncEveryExchange also fsyncs when an Entry with Commit is appended.
	SyncEveryExchange bool
	// IndexKeys lists message keys (and optional dotted paths such as
	// "body.orderId") whose key=value pairs are indexed in companion .dhi
	// segment indexes to accelerate Filter.Where queries.
	IndexKeys []string
	// OnError is called once, when recording stops because of a write error.
	OnError func(error)
}

// flushInterval is how long a record that nobody asked to flush stays in memory.
const flushInterval = 200 * time.Millisecond

// flushBytes is how much is buffered at most before it is written.
const flushBytes = 256 << 10

// Entry is a transition to append: what the engine reports, without its types.
type Entry struct {
	Exec   string   // the id of the first state of the execution; "" for that first one
	Parent string   // the state the message was in
	Joins  []string // other states it was made from

	Flow, Version, Step, Kind, Scheme string
	Link                              int // the outbound link of a routed transition; else -1
	Status                            string
	Time                              time.Time // the start of the step
	Duration                          time.Duration
	Error, ErrorClass, Handler        string
	Attempts                          int
	Detached                          bool
	Note                              string // of a replayed or resumed transition

	// Before is the message before the transition and After the message
	// after it; the record holds what changed. Without Before (and not Full)
	// nothing changed. Full records the whole of After. Both are only read
	// during Append.
	Before, After message.Message
	Full          bool

	// The identity of the message, for an entry without After (the end of an
	// exchange); with After it is taken from the message.
	MessageID, CorrelationID, CausationID, TraceID string

	// Commit writes the record, and everything before it, to the file now;
	// with SyncEveryExchange it is also fsynced before Append returns.
	Commit bool
}

// Stats is what a Writer has on disk and what it did.
type Stats struct {
	Segments int   `json:"segments"`
	Bytes    int64 `json:"bytes"`
	Records  int64 `json:"records"` // appended by this writer
	Dropped  int64 `json:"dropped"` // not recorded, after a write error
	Failed   bool  `json:"failed"`  // a write error stopped recording
	// Oldest is when the oldest retained segment was started: how far back
	// the history goes. Zero when unknown.
	Oldest time.Time `json:"oldest"`
}

type sealedSegment struct {
	number   uint64
	size     int64
	modified time.Time
}

// Writer appends transitions to the history in a directory. There is one
// Writer per directory: its owner holds the lock of the channels directory.
// A Writer is safe for concurrent use. A write error stops recording for
// good (see Options.OnError); it never fails an Append.
type Writer struct {
	dir         string
	o           Options
	indexKeySet map[string]bool

	mu          sync.Mutex
	file        *os.File
	segment     uint64
	offset      int64  // the end of the active segment, what is buffered included
	inSegment   int    // records in the active segment
	buf         []byte // appended but not yet written to the file
	activeIdx   *segmentIndex
	sealed      []sealedSegment
	sealedBytes int64
	records     int64
	dropped     int64
	failed      bool
	closed      bool
	err         error // why recording stopped
	report      error // err, until OnError was called with it
	changed     chan struct{}
	oldestSeg   uint64 // the segment oldest is the start time of
	oldest      time.Time
	written     int64 // bytes handed to the operating system, over all segments
	synced      int64 // of those, the bytes known to be fsynced

	stopped atomic.Bool // failed or closed: Append does no work

	syncMu sync.Mutex // one fsync at a time; held without mu while it runs
	stop   chan struct{}
	done   chan struct{}
}

// Open opens the history in dir for writing, creating the directory if needed.
// It drops the segments the limits no longer allow and always starts a new
// segment: what an earlier writer left, a torn end included, is never changed.
func Open(dir string, o Options) (*Writer, error) {
	if o.MaxBytes <= 0 {
		o.MaxBytes = 1 << 30
	}
	if o.SegmentBytes <= 0 {
		o.SegmentBytes = min(max(o.MaxBytes/16, 1<<20), 64<<20)
	}
	if o.SyncInterval <= 0 {
		o.SyncInterval = time.Second
	}
	if o.SnapshotEvery <= 0 {
		o.SnapshotEvery = 32
	}
	if o.MaxValueBytes <= 0 {
		o.MaxValueBytes = 1 << 20
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("history: %w", err)
	}
	segs, err := listSegments(dir)
	if err != nil {
		return nil, fmt.Errorf("history: %w", err)
	}
	w := &Writer{dir: dir, o: o, changed: make(chan struct{}), stop: make(chan struct{}), done: make(chan struct{})}
	if len(o.IndexKeys) > 0 {
		w.indexKeySet = make(map[string]bool, len(o.IndexKeys))
		for _, k := range o.IndexKeys {
			if k != "" {
				w.indexKeySet[k] = true
			}
		}
	}
	next := uint64(1)
	for _, n := range segs {
		info, err := os.Stat(segmentPath(dir, n))
		if err != nil {
			continue // gone since the listing
		}
		w.sealed = append(w.sealed, sealedSegment{n, info.Size(), info.ModTime()})
		w.sealedBytes += info.Size()
		next = n + 1
	}
	if err := w.openSegment(next); err != nil {
		return nil, fmt.Errorf("history: %w", err)
	}
	w.retain(time.Now())
	go w.run()
	return w, nil
}

// openSegment starts segment n as the active one, with its first frame.
func (w *Writer) openSegment(n uint64) error {
	f, err := os.OpenFile(segmentPath(w.dir, n), os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	head := (&meta{Status: statusSegment, Number: n, Time: time.Now().UnixNano(), Format: formatVersion}).appendJSON(nil)
	frame := appendFrame(nil, head, nil)
	if _, err := f.Write(frame); err != nil {
		f.Close()
		return err
	}
	w.file, w.segment, w.offset, w.inSegment = f, n, int64(len(frame)), 0
	w.activeIdx = newSegmentIndex(n, int64(len(frame)), w.o.IndexKeys)
	w.written += int64(len(frame))
	return nil
}

// Append records e and returns the id of the state it makes: the position of
// its record. It returns "" when nothing was recorded, which happens only
// after a write error or Close.
func (w *Writer) Append(e Entry) string {
	if w.stopped.Load() {
		w.mu.Lock()
		w.dropped++
		w.unlock()
		return ""
	}
	// The record is made before the lock is taken: flows encode side by side
	// and only queue to place their records.
	_, parentDepth, hasParent := parseState(e.Parent)
	unchanged := e.Before == nil && !e.Full
	full := e.Full
	if e.After != nil && !full {
		switch {
		case !hasParent, parentDepth+1 >= w.o.SnapshotEvery:
			full = true
		case !unchanged && text(e.Before, message.MessageID) != text(e.After, message.MessageID):
			full = true // another message: it does not continue the one before
		}
	}
	m := meta{
		Status: e.Status, Flow: e.Flow, Version: e.Version, Step: e.Step, Kind: e.Kind, Scheme: e.Scheme,
		Time: e.Time.UnixNano(), Duration: int64(e.Duration), Exec: e.Exec, Parent: e.Parent, Joins: e.Joins,
		Error: e.Error, Class: e.ErrorClass, Handler: e.Handler, Attempts: e.Attempts, Detached: e.Detached, Note: e.Note,
		Message: e.MessageID, Corr: e.CorrelationID, Cause: e.CausationID, Trace: e.TraceID,
	}
	if e.Link >= 0 {
		link := e.Link
		m.Link = &link
	}
	var changes []change
	switch {
	case e.After == nil:
		if hasParent {
			m.Depth = parentDepth + 1
		}
	case full:
		m.Full = true
		changes = snapshot(e.After, w.o.MaxValueBytes)
	case unchanged:
		m.Depth = parentDepth + 1
	default:
		m.Depth = parentDepth + 1
		changes = diff(e.Before, e.After, w.o.MaxValueBytes)
	}
	if e.After != nil {
		m.Message, m.Corr = text(e.After, message.MessageID), text(e.After, message.CorrelationID)
		m.Cause, m.Trace = text(e.After, message.CausationID), text(e.After, message.TraceID)
	}
	// Meta and data in one buffer, one after the other.
	record := m.appendJSON(make([]byte, 0, 512))
	head := len(record)
	if len(changes) > 0 {
		record = appendChanges(record, changes)
	}
	var err error
	if head > maxMetaBytes {
		err = errors.New("history: record too large")
	}
	size := int64(headerSize + len(record))
	idxRec := extractIndexRecord(&m, changes, w.indexKeySet)

	w.mu.Lock()
	if err == nil && w.offset+size > w.o.SegmentBytes && w.inSegment > 0 && !w.failed && !w.closed {
		w.rotate() // a record larger than a segment gets a segment of its own
	}
	if err != nil || w.failed || w.closed {
		w.dropped++ // a record that cannot be encoded is dropped alone; the next one may be written
		w.unlock()
		return ""
	}
	recOffset := w.offset
	id := stateID(w.segment, recOffset, m.Depth)
	w.buf = appendFrame(w.buf, record[:head], record[head:])
	w.offset += size
	w.inSegment++
	w.records++
	if w.activeIdx != nil {
		execID := m.Exec
		if execID == "" {
			execID = id
		}
		w.activeIdx.add(recOffset, w.offset, execID, idxRec)
	}
	if e.Commit || e.Status == StatusFailed || e.Status == StatusCompensated || e.Status == StatusCompensationFailed || len(w.buf) >= flushBytes {
		w.flush()
	}
	target := w.written
	sync := e.Commit && w.o.SyncEveryExchange && !w.failed
	w.unlock()
	if sync {
		w.syncTo(target)
	}
	return id
}

func text(m message.Message, key string) string {
	s, _ := m[key].(string)
	return s
}

// unlock releases mu and reports a write error that stopped recording.
func (w *Writer) unlock() {
	err := w.report
	w.report = nil
	w.mu.Unlock()
	if err != nil && w.o.OnError != nil {
		w.o.OnError(err)
	}
}

// fail stops recording. mu must be held.
func (w *Writer) fail(err error) {
	if w.failed {
		return
	}
	w.failed, w.buf = true, nil
	w.stopped.Store(true)
	w.err = fmt.Errorf("history: %w", err)
	w.report = w.err
}

// flush writes what is buffered to the file and tells who waits for it. mu
// must be held.
func (w *Writer) flush() {
	if len(w.buf) == 0 || w.failed {
		return
	}
	if _, err := w.file.Write(w.buf); err != nil {
		w.fail(err)
		return
	}
	w.written += int64(len(w.buf))
	w.buf = w.buf[:0]
	close(w.changed)
	w.changed = make(chan struct{})
}

// rotate seals the active segment and starts the next one, then drops the
// segments the limits no longer allow. mu must be held.
func (w *Writer) rotate() {
	w.flush()
	if w.failed {
		return
	}
	err := errors.Join(w.file.Sync(), w.file.Close())
	w.file = nil
	if err != nil {
		w.fail(err)
		return
	}
	w.synced = w.written
	if w.activeIdx != nil && w.inSegment > 0 {
		_ = writeIndexFile(w.dir, w.activeIdx)
	}
	w.activeIdx = nil
	w.sealed = append(w.sealed, sealedSegment{w.segment, w.offset, time.Now()})
	w.sealedBytes += w.offset
	if err := w.openSegment(w.segment + 1); err != nil {
		w.fail(err)
		return
	}
	w.retain(time.Now())
}

// retain drops the oldest sealed segments while the history, with room for
// the active segment, is larger than MaxBytes or they are older than
// Retention. A segment that cannot be removed, as one a reader has open on
// Windows, stays until the next time. mu must be held (or w not yet shared).
func (w *Writer) retain(now time.Time) {
	removedAny := false
	for len(w.sealed) > 0 {
		s := w.sealed[0]
		tooLarge := w.sealedBytes+max(w.offset, w.o.SegmentBytes) > w.o.MaxBytes
		tooOld := w.o.Retention > 0 && now.Sub(s.modified) > w.o.Retention
		if !tooLarge && !tooOld {
			break
		}
		if err := os.Remove(segmentPath(w.dir, s.number)); err != nil && !os.IsNotExist(err) {
			break
		}
		_ = os.Remove(indexPath(w.dir, s.number))
		w.sealed = w.sealed[1:]
		w.sealedBytes -= s.size
		removedAny = true
	}
	if removedAny {
		live := make(map[uint64]bool, len(w.sealed)+1)
		for _, s := range w.sealed {
			live[s.number] = true
		}
		live[w.segment] = true
		removeOrphanIndexes(w.dir, live)
	}
}

// syncTo fsyncs the active segment unless everything up to target (a value of
// written) already is. Concurrent callers share an fsync: the one that waited
// finds its bytes synced by the one before it.
func (w *Writer) syncTo(target int64) {
	w.syncMu.Lock()
	defer w.syncMu.Unlock()
	w.mu.Lock()
	if w.synced >= target || w.failed || w.closed {
		w.mu.Unlock()
		return
	}
	f, segment, written := w.file, w.segment, w.written
	w.mu.Unlock()
	err := f.Sync()
	w.mu.Lock()
	switch {
	case err == nil:
		w.synced = max(w.synced, written)
	case w.segment == segment && !w.closed: // else the segment was sealed meanwhile, which fsyncs it
		w.fail(err)
	}
	w.unlock()
}

// run flushes, fsyncs and applies the retention in the background.
func (w *Writer) run() {
	defer close(w.done)
	tick := time.NewTicker(flushInterval)
	defer tick.Stop()
	lastSync, lastRetain := time.Now(), time.Now()
	for {
		select {
		case <-w.stop:
			return
		case now := <-tick.C:
			w.mu.Lock()
			w.flush()
			if w.o.Retention > 0 && now.Sub(lastRetain) >= time.Minute {
				lastRetain = now
				w.retain(now)
			}
			target := w.written
			due := w.synced < target && now.Sub(lastSync) >= w.o.SyncInterval
			w.unlock()
			if due {
				lastSync = now
				w.syncTo(target)
			}
		}
	}
}

// Flush writes what is buffered to the file, so that readers see it. It
// returns why recording stopped, if it did.
func (w *Writer) Flush() error {
	w.mu.Lock()
	defer w.unlock()
	if !w.closed {
		w.flush()
	}
	return w.err
}

// Close writes and fsyncs what is buffered and closes the history. Records
// appended afterwards are dropped.
func (w *Writer) Close() error {
	w.mu.Lock()
	if w.closed {
		defer w.unlock()
		return w.err
	}
	w.flush()
	w.closed = true
	w.stopped.Store(true)
	var err error
	if w.file != nil {
		if !w.failed {
			err = w.file.Sync()
		}
		err = errors.Join(err, w.file.Close())
	}
	var finalIdx *segmentIndex
	if w.activeIdx != nil && w.inSegment > 0 && !w.failed {
		finalIdx = w.activeIdx
	}
	w.activeIdx = nil
	close(w.changed) // wakes who waits; nothing will follow
	w.changed = make(chan struct{})
	werr := w.err
	w.unlock()
	if finalIdx != nil {
		_ = writeIndexFile(w.dir, finalIdx)
	}
	close(w.stop)
	<-w.done
	return errors.Join(werr, err)
}

// Stats returns what the history holds and what the writer did.
func (w *Writer) Stats() Stats {
	w.mu.Lock()
	defer w.unlock()
	s := Stats{Segments: len(w.sealed) + 1, Bytes: w.sealedBytes + w.offset, Records: w.records, Dropped: w.dropped, Failed: w.failed}
	first := w.segment
	if len(w.sealed) > 0 {
		first = w.sealed[0].number
	}
	if w.oldestSeg != first {
		w.oldestSeg, w.oldest = first, segmentTime(segmentPath(w.dir, first))
	}
	s.Oldest = w.oldest
	return s
}

// segmentTime returns when the segment at path was started, from its first
// frame; the zero time if that cannot be read.
func segmentTime(path string) time.Time {
	f, err := openSegmentFile(path)
	if err != nil {
		return time.Time{}
	}
	defer f.Close()
	var buf []byte
	head, _, _, err := readFrame(bufio.NewReaderSize(f, 512), &buf)
	var m meta
	if err != nil || json.Unmarshal(head, &m) != nil || m.Status != statusSegment {
		return time.Time{}
	}
	return time.Unix(0, m.Time)
}

// queryActiveIndex computes an index plan from the active segment's in-memory
// index if segment is currently active.
func (w *Writer) queryActiveIndex(segment uint64, f Filter, execs map[string]bool) (segmentPlan, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.segment != segment || w.activeIdx == nil {
		return segmentPlan{}, false
	}
	p := w.activeIdx.plan(f, execs)
	p.live = true
	return p, true
}

// Reader returns a Reader of the history of w that sees every record
// appended before a call: it flushes w first.
func (w *Writer) Reader() *Reader {
	return &Reader{dir: w.dir, flush: w.Flush, activePlan: w.queryActiveIndex}
}

// Changed returns a channel that is closed the next time records are written
// to the file (and when w is closed): the signal to read on. Ask for a new
// one after each.
func (w *Writer) Changed() <-chan struct{} {
	w.mu.Lock()
	defer w.unlock()
	return w.changed
}
