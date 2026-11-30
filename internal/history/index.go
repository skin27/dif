package history

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"dif/message"
)

const (
	indexMagic      = "DHI1"
	indexVersion    = 1
	indexHeaderSize = 16 // 4B magic + 4B version + 4B payloadLen + 4B CRC32
	indexExt        = ".dhi"
	maxIndexBytes   = 64 << 20
)

func indexName(n uint64) string { return fmt.Sprintf("%016x%s", n, indexExt) }

func indexPath(dir string, n uint64) string { return filepath.Join(dir, indexName(n)) }

// segmentIndex is the companion secondary index of one .dhl segment.
// Every posting list is strictly sorted in ascending record byte-offset order.
type segmentIndex struct {
	Segment       uint64             `json:"seg"`
	RecordCount   int                `json:"n"`
	EndOffset     int64              `json:"end"`
	MinTime       int64              `json:"minT,omitempty"`
	MaxTime       int64              `json:"maxT,omitempty"`
	IndexKeys     []string           `json:"ik,omitempty"`
	MessageID     map[string][]int64 `json:"m,omitempty"`
	CorrelationID map[string][]int64 `json:"c,omitempty"`
	TraceID       map[string][]int64 `json:"tr,omitempty"`
	Exec          map[string][]int64 `json:"x,omitempty"`
	Flow          map[string][]int64 `json:"f,omitempty"`
	Step          map[string][]int64 `json:"s,omitempty"`
	FlowStep      map[string][]int64 `json:"fs,omitempty"` // "flow/step"
	Status        map[string][]int64 `json:"st,omitempty"`
	Fields        map[string][]int64 `json:"fld,omitempty"` // modified field paths
	Keys          map[string][]int64 `json:"kv,omitempty"`  // "key=value" for configured IndexKeys

	indexKeySet map[string]bool
}

func newSegmentIndex(segment uint64, startOffset int64, indexKeys []string) *segmentIndex {
	var keys []string
	var keySet map[string]bool
	if len(indexKeys) > 0 {
		keySet = make(map[string]bool, len(indexKeys))
		for _, k := range indexKeys {
			if k != "" && !keySet[k] {
				keySet[k] = true
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
	}
	return &segmentIndex{
		Segment:       segment,
		EndOffset:     startOffset,
		IndexKeys:     keys,
		MessageID:     map[string][]int64{},
		CorrelationID: map[string][]int64{},
		TraceID:       map[string][]int64{},
		Exec:          map[string][]int64{},
		Flow:          map[string][]int64{},
		Step:          map[string][]int64{},
		FlowStep:      map[string][]int64{},
		Status:        map[string][]int64{},
		Fields:        map[string][]int64{},
		Keys:          map[string][]int64{},
		indexKeySet:   keySet,
	}
}

// indexRecord carries the pre-extracted fields of one transition so extraction
// can run outside the Writer lock.
type indexRecord struct {
	msg, corr, trace, exec, flow, step, status string
	t                                          int64
	fields                                     []string
	keyVals                                    []string
}

func extractIndexRecord(m *meta, cs []change, indexKeySet map[string]bool) indexRecord {
	rec := indexRecord{
		msg:    m.Message,
		corr:   m.Corr,
		trace:  m.Trace,
		exec:   m.Exec,
		flow:   m.Flow,
		step:   m.Step,
		status: m.Status,
		t:      m.Time,
	}
	if len(cs) == 0 {
		return rec
	}
	var seenFields map[string]bool
	addField := func(name string) {
		if name == "" {
			return
		}
		if seenFields == nil {
			seenFields = make(map[string]bool, len(cs))
		}
		if !seenFields[name] {
			seenFields[name] = true
			rec.fields = append(rec.fields, name)
		}
	}
	var seenKV map[string]bool
	addKV := func(k, v string) {
		entry := k + "=" + v
		if seenKV == nil {
			seenKV = make(map[string]bool, len(indexKeySet))
		}
		if !seenKV[entry] {
			seenKV[entry] = true
			rec.keyVals = append(rec.keyVals, entry)
		}
	}
	for _, c := range cs {
		if !message.IsMetadata(c.Key) {
			addField(c.Key)
		}
		if c.Op == OpSet && c.Value != nil && len(indexKeySet) > 0 && indexKeySet[c.Key] {
			if v, err := decodePatchValue(c.Value); err == nil {
				addKV(c.Key, valueText(v))
			}
		}
		if c.Op == OpPatch {
			for _, p := range c.Patch {
				full := c.Key + "." + p.Path
				if !message.IsMetadata(c.Key) {
					addField(full)
				}
				if p.Op == OpSet && p.Value != nil && len(indexKeySet) > 0 && indexKeySet[full] {
					if v, err := decodePatchValue(p.Value); err == nil {
						addKV(full, valueText(v))
					}
				}
			}
		}
	}
	return rec
}

func (idx *segmentIndex) add(offset, nextOffset int64, execID string, rec indexRecord) {
	if idx.RecordCount == 0 || rec.t < idx.MinTime {
		idx.MinTime = rec.t
	}
	if idx.RecordCount == 0 || rec.t > idx.MaxTime {
		idx.MaxTime = rec.t
	}
	idx.RecordCount++
	if nextOffset > idx.EndOffset {
		idx.EndOffset = nextOffset
	}
	if rec.msg != "" {
		idx.MessageID[rec.msg] = append(idx.MessageID[rec.msg], offset)
	}
	if rec.corr != "" {
		idx.CorrelationID[rec.corr] = append(idx.CorrelationID[rec.corr], offset)
	}
	if rec.trace != "" {
		idx.TraceID[rec.trace] = append(idx.TraceID[rec.trace], offset)
	}
	if execID != "" {
		idx.Exec[execID] = append(idx.Exec[execID], offset)
	}
	if rec.flow != "" {
		idx.Flow[rec.flow] = append(idx.Flow[rec.flow], offset)
	}
	if rec.step != "" {
		idx.Step[rec.step] = append(idx.Step[rec.step], offset)
	}
	if rec.flow != "" && rec.step != "" {
		fs := rec.flow + "/" + rec.step
		idx.FlowStep[fs] = append(idx.FlowStep[fs], offset)
	}
	if rec.status != "" {
		idx.Status[rec.status] = append(idx.Status[rec.status], offset)
	}
	for _, fld := range rec.fields {
		idx.Fields[fld] = append(idx.Fields[fld], offset)
	}
	for _, kv := range rec.keyVals {
		idx.Keys[kv] = append(idx.Keys[kv], offset)
	}
}

func (idx *segmentIndex) initKeySet() {
	if len(idx.IndexKeys) == 0 {
		idx.indexKeySet = nil
		return
	}
	idx.indexKeySet = make(map[string]bool, len(idx.IndexKeys))
	for _, k := range idx.IndexKeys {
		idx.indexKeySet[k] = true
	}
}

// segmentPlan is what an index tells a Reader about scanning one segment.
type segmentPlan struct {
	endOffset int64
	skip      bool    // true when no record in the segment can possibly match
	indexed   bool    // true when offsets lists all candidate record offsets
	offsets   []int64 // sorted ascending candidate offsets (owned by caller)
	live      bool    // true when produced from the in-process Writer's active index
}

// plan narrows a segment scan using time bounds and posting lists.
// execs, when non-empty, restricts results to transitions whose Exec is in execs.
func (idx *segmentIndex) plan(f Filter, execs map[string]bool) segmentPlan {
	p := segmentPlan{endOffset: idx.EndOffset}
	if idx.RecordCount == 0 {
		p.skip = true
		return p
	}
	if !f.Since.IsZero() && idx.MaxTime < f.Since.UnixNano() {
		p.skip = true
		return p
	}
	if !f.Until.IsZero() && idx.MinTime > f.Until.UnixNano() {
		p.skip = true
		return p
	}

	var lists [][]int64
	addList := func(l []int64) {
		lists = append(lists, l)
	}

	if f.MessageID != "" {
		addList(idx.MessageID[f.MessageID])
	}
	if f.CorrelationID != "" {
		addList(idx.CorrelationID[f.CorrelationID])
	}
	if f.TraceID != "" {
		addList(idx.TraceID[f.TraceID])
	}
	if f.Exec != "" {
		addList(idx.Exec[f.Exec])
	}
	if len(execs) > 0 {
		var unionLists [][]int64
		for e := range execs {
			if l := idx.Exec[e]; len(l) > 0 {
				unionLists = append(unionLists, l)
			}
		}
		addList(unionSorted(unionLists))
	}
	switch {
	case f.Flow != "" && f.Step != "":
		addList(idx.FlowStep[f.Flow+"/"+f.Step])
	case f.Flow != "":
		addList(idx.Flow[f.Flow])
	case f.Step != "":
		addList(idx.Step[f.Step])
	}
	if len(f.Status) == 1 {
		addList(idx.Status[f.Status[0]])
	} else if len(f.Status) > 1 {
		var unionLists [][]int64
		for _, st := range f.Status {
			if l := idx.Status[st]; len(l) > 0 {
				unionLists = append(unionLists, l)
			}
		}
		addList(unionSorted(unionLists))
	}
	if f.Field != "" && !message.IsMetadata(f.Field) {
		addList(idx.Fields[f.Field])
	}
	if len(f.Where) > 0 && len(idx.indexKeySet) > 0 {
		for k, v := range f.Where {
			if idx.indexKeySet[k] {
				addList(idx.Keys[k+"="+v])
			}
		}
	}

	if len(lists) == 0 {
		return p
	}
	p.indexed = true
	for _, l := range lists {
		if len(l) == 0 {
			p.skip = true
			return p
		}
	}
	// Intersect starting from the shortest posting list.
	slices.SortFunc(lists, func(a, b []int64) int { return len(a) - len(b) })
	cur := append([]int64(nil), lists[0]...)
	for _, next := range lists[1:] {
		cur = intersectSorted(cur, next)
		if len(cur) == 0 {
			p.skip = true
			return p
		}
	}
	p.offsets = cur
	return p
}

func intersectSorted(a, b []int64) []int64 {
	var out []int64
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] < b[j]:
			i++
		case a[i] > b[j]:
			j++
		default:
			out = append(out, a[i])
			i++
			j++
		}
	}
	return out
}

func unionSorted(lists [][]int64) []int64 {
	if len(lists) == 0 {
		return nil
	}
	if len(lists) == 1 {
		return append([]int64(nil), lists[0]...)
	}
	total := 0
	for _, l := range lists {
		total += len(l)
	}
	out := make([]int64, 0, total)
	for _, l := range lists {
		out = append(out, l...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// writeIndexFile atomically writes idx as <16-hex>.dhi in dir.
func writeIndexFile(dir string, idx *segmentIndex) error {
	payload, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	if len(payload) > maxIndexBytes {
		return fmt.Errorf("history: index payload exceeds %d bytes", maxIndexBytes)
	}
	var hdr [indexHeaderSize]byte
	copy(hdr[0:4], indexMagic)
	binary.BigEndian.PutUint32(hdr[4:8], indexVersion)
	binary.BigEndian.PutUint32(hdr[8:12], uint32(len(payload)))
	binary.BigEndian.PutUint32(hdr[12:16], crc32.ChecksumIEEE(payload))

	tmp, err := os.CreateTemp(dir, ".dhi-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(hdr[:]); err != nil {
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, indexPath(dir, idx.Segment)); err != nil {
		return err
	}
	ok = true
	return nil
}

// readIndexFile reads and validates <16-hex>.dhi in dir.
// Returns nil, false when missing, damaged, or mismatched.
func readIndexFile(path string, segment uint64) (*segmentIndex, bool) {
	f, err := openSegmentFile(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	var hdr [indexHeaderSize]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return nil, false
	}
	if string(hdr[0:4]) != indexMagic {
		return nil, false
	}
	if binary.BigEndian.Uint32(hdr[4:8]) != indexVersion {
		return nil, false
	}
	payloadLen := binary.BigEndian.Uint32(hdr[8:12])
	if payloadLen == 0 || payloadLen > maxIndexBytes {
		return nil, false
	}
	wantCRC := binary.BigEndian.Uint32(hdr[12:16])
	payload := make([]byte, payloadLen)
	if _, err := io.ReadFull(f, payload); err != nil {
		return nil, false
	}
	if crc32.ChecksumIEEE(payload) != wantCRC {
		return nil, false
	}
	// Reject trailing garbage.
	var extra [1]byte
	if n, _ := f.Read(extra[:]); n != 0 {
		return nil, false
	}
	var idx segmentIndex
	if err := json.Unmarshal(payload, &idx); err != nil {
		return nil, false
	}
	if idx.Segment != segment {
		return nil, false
	}
	idx.initKeySet()
	return &idx, true
}

// buildSegmentIndex scans one .dhl segment file and constructs its segmentIndex.
func buildSegmentIndex(ctx context.Context, dir string, segment uint64, indexKeys []string) (*segmentIndex, error) {
	f, err := openSegmentFile(segmentPath(dir, segment))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	idx := newSegmentIndex(segment, 0, indexKeys)
	br := bufio.NewReaderSize(f, 64<<10)
	var buf []byte
	var offset int64
	for n := 0; ; n++ {
		if n&0xff == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		head, data, size, err := readFrame(br, &buf)
		if err == io.EOF || err == errTorn {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("history: %w", err)
		}
		pos := offset
		offset += size
		if offset > idx.EndOffset {
			idx.EndOffset = offset
		}
		var m meta
		if err := json.Unmarshal(head, &m); err != nil || m.Status == statusSegment {
			continue
		}
		cs, _ := decodeChanges(data)
		execID := m.Exec
		if execID == "" {
			execID = stateID(segment, pos, m.Depth)
		}
		rec := extractIndexRecord(&m, cs, idx.indexKeySet)
		idx.add(pos, offset, execID, rec)
	}
	return idx, nil
}

// RebuildIndexes scans every retained .dhl segment in r's directory and
// writes a fresh companion .dhi index file for each. It returns the number
// of index files written.
func (r *Reader) RebuildIndexes(ctx context.Context, indexKeys ...string) (int, error) {
	r.sync()
	segs, err := listSegments(r.dir)
	if err != nil {
		return 0, fmt.Errorf("history: %w", err)
	}
	built := 0
	for _, seg := range segs {
		if err := ctx.Err(); err != nil {
			return built, err
		}
		idx, err := buildSegmentIndex(ctx, r.dir, seg, indexKeys)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return built, err
		}
		if err := writeIndexFile(r.dir, idx); err != nil {
			return built, fmt.Errorf("history: write index %016x: %w", seg, err)
		}
		r.invalidateCachedIndex(seg)
		built++
	}
	return built, nil
}

// removeOrphanIndexes removes any .dhi files whose corresponding .dhl segment
// no longer exists. Errors are ignored (e.g. a reader holding the file open on Windows).
func removeOrphanIndexes(dir string, liveSegments map[uint64]bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || len(name) != 16+len(indexExt) || !strings.HasSuffix(name, indexExt) {
			continue
		}
		n, err := strconv.ParseUint(name[:16], 16, 64)
		if err != nil || n == 0 {
			continue
		}
		if !liveSegments[n] {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

type cachedIndex struct {
	size    int64
	modTime time.Time
	idx     *segmentIndex
}
