// Package history is the message history: an append-only log of the state
// transitions of messages. Every transition a flow makes (a message received,
// a step completed, a route taken, a failure) is one record, with what it
// changed in the message; a whole copy of the message (a snapshot) is written
// at the first state of an execution and regularly after it, so that the
// message at any state is a snapshot and a few changes away.
//
// The log is a directory of segment files. A Writer appends to the newest one
// and drops the oldest ones; any number of Readers, in this process or
// another, read them without a lock and without an index. The package knows
// messages and their encoding (that of the channel journal), never the engine.
//
// docs/message-history.md describes the format and the contract of the Reader.
package history

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Statuses of a transition. The engine defines the same strings; they are
// repeated here because this package does not know the engine.
const (
	StatusReceived           = "received"
	StatusReleased           = "released"
	StatusCompleted          = "completed"
	StatusRouted             = "routed"
	StatusGathered           = "gathered"
	StatusFailed             = "failed"
	StatusCaught             = "caught"
	StatusReplayed           = "replayed"            // the first state of an execution that a replay started
	StatusResumed            = "resumed"             // the first state of an execution that continues one before it
	StatusCompensating       = "compensating"        // compensation of Step started
	StatusCompensated        = "compensated"         // Step was compensated successfully
	StatusCompensationFailed = "compensation.failed" // compensation of Step failed

	StatusExchangeCompleted      = "exchange.completed"
	StatusExchangeHandled        = "exchange.handled"
	StatusExchangeFailed         = "exchange.failed"
	StatusExchangeRolledBack     = "exchange.rolled_back"
	StatusExchangeRollbackFailed = "exchange.rollback_failed"

	exchangePrefix = "exchange."
	statusSegment  = "segment" // the first frame of a segment
)

const (
	magic         = "DIH1"
	headerSize    = 20
	segmentExt    = ".dhl"
	formatVersion = 1
	maxMetaBytes  = 1 << 20
	kindRouter    = "router"
)

// meta is the first part of a frame: everything about a transition but the
// changes, so that a scan can match a record without decoding its data.
type meta struct {
	Status   string   `json:"st"`
	Message  string   `json:"m,omitempty"`
	Corr     string   `json:"c,omitempty"`
	Cause    string   `json:"ca,omitempty"`
	Trace    string   `json:"tr,omitempty"`
	Flow     string   `json:"f,omitempty"`
	Version  string   `json:"fv,omitempty"`
	Step     string   `json:"s,omitempty"`
	Kind     string   `json:"k,omitempty"`
	Scheme   string   `json:"u,omitempty"`
	Link     *int     `json:"l,omitempty"`
	Time     int64    `json:"t,omitempty"` // Unix nanoseconds
	Duration int64    `json:"d,omitempty"` // nanoseconds
	Exec     string   `json:"x,omitempty"`
	Parent   string   `json:"p,omitempty"`
	Joins    []string `json:"j,omitempty"`
	Error    string   `json:"e,omitempty"`
	Class    string   `json:"ec,omitempty"`
	Handler  string   `json:"h,omitempty"`
	Attempts int      `json:"a,omitempty"`
	Detached bool     `json:"dt,omitempty"`
	Note     string   `json:"nt,omitempty"` // of a replayed or resumed transition: why, and which keys were changed
	Full     bool     `json:"full,omitempty"`
	Depth    int      `json:"dp,omitempty"` // changes since the last snapshot; the third part of the state id

	// Of the first frame of a segment only.
	Number uint64 `json:"n,omitempty"`
	Format int    `json:"v,omitempty"`
}

// appendFrame appends the frame of meta and data to b: "DIH1", the length of
// the meta, the length of the data, the CRC of both and the CRC of those 16
// bytes, then the meta and the data.
func appendFrame(b, meta, data []byte) []byte {
	var h [headerSize]byte
	copy(h[:], magic)
	binary.BigEndian.PutUint32(h[4:8], uint32(len(meta)))
	binary.BigEndian.PutUint32(h[8:12], uint32(len(data)))
	crc := crc32.Update(crc32.ChecksumIEEE(meta), crc32.IEEETable, data)
	binary.BigEndian.PutUint32(h[12:16], crc)
	binary.BigEndian.PutUint32(h[16:20], crc32.ChecksumIEEE(h[:16]))
	b = append(b, h[:]...)
	b = append(b, meta...)
	return append(b, data...)
}

// errTorn is a frame that is not whole or not what was written: the end of a
// segment that is being written or was cut off, or damage.
var errTorn = errors.New("history: torn or damaged frame")

// readFrame reads one frame from r into *buf, which it grows as needed, and
// returns its meta and data (both in *buf) and its length. It returns io.EOF
// at a clean end and errTorn for a frame that is cut off or damaged.
func readFrame(r io.Reader, buf *[]byte) (meta, data []byte, n int64, err error) {
	var h [headerSize]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		if err == io.EOF {
			return nil, nil, 0, io.EOF
		}
		if err == io.ErrUnexpectedEOF {
			return nil, nil, 0, errTorn
		}
		return nil, nil, 0, err
	}
	metaLen, dataLen, ok := parseHeader(h[:])
	if !ok {
		return nil, nil, 0, errTorn
	}
	size := metaLen + dataLen
	if cap(*buf) < size {
		*buf = make([]byte, size)
	}
	b := (*buf)[:size]
	if _, err := io.ReadFull(r, b); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil, nil, 0, errTorn
		}
		return nil, nil, 0, err
	}
	if crc32.ChecksumIEEE(b) != binary.BigEndian.Uint32(h[12:16]) {
		return nil, nil, 0, errTorn
	}
	return b[:metaLen], b[metaLen:], int64(headerSize + size), nil
}

// parseHeader checks the 20 bytes of a frame header and returns the lengths
// of its two parts.
func parseHeader(h []byte) (metaLen, dataLen int, ok bool) {
	if string(h[:4]) != magic || crc32.ChecksumIEEE(h[:16]) != binary.BigEndian.Uint32(h[16:20]) {
		return 0, 0, false
	}
	m, d := binary.BigEndian.Uint32(h[4:8]), binary.BigEndian.Uint32(h[8:12])
	if m == 0 || m > maxMetaBytes || d > 1<<31-1 {
		return 0, 0, false
	}
	return int(m), int(d), true
}

func segmentName(n uint64) string { return fmt.Sprintf("%016x%s", n, segmentExt) }

func segmentPath(dir string, n uint64) string { return filepath.Join(dir, segmentName(n)) }

// listSegments returns the numbers of the segments in dir, oldest first.
func listSegments(dir string) ([]uint64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var segs []uint64
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || len(name) != 16+len(segmentExt) || !strings.HasSuffix(name, segmentExt) {
			continue
		}
		n, err := strconv.ParseUint(name[:16], 16, 64)
		if err != nil || n == 0 {
			continue
		}
		segs = append(segs, n)
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i] < segs[j] })
	return segs, nil
}

// Position is a place in the log: a segment and an offset in it. Positions
// order the log: a record with a lower position was written earlier. The zero
// Position stands for the start of what is retained.
type Position struct {
	Segment uint64
	Offset  int64
}

// IsZero reports whether p is the zero Position.
func (p Position) IsZero() bool { return p == Position{} }

// Before reports whether p is earlier in the log than q.
func (p Position) Before(q Position) bool {
	return p.Segment < q.Segment || p.Segment == q.Segment && p.Offset < q.Offset
}

// String returns p as text, "<segment>.<offset>" in hexadecimal, for
// ParsePosition.
func (p Position) String() string {
	return strconv.FormatUint(p.Segment, 16) + "." + strconv.FormatInt(p.Offset, 16)
}

// ParsePosition parses the text of a Position; "" is the zero Position.
func ParsePosition(s string) (Position, error) {
	if s == "" {
		return Position{}, nil
	}
	seg, off, ok := strings.Cut(s, ".")
	n, err1 := strconv.ParseUint(seg, 16, 64)
	o, err2 := strconv.ParseInt(off, 16, 64)
	if !ok || err1 != nil || err2 != nil || o < 0 {
		return Position{}, fmt.Errorf("history: invalid position %q", s)
	}
	return Position{n, o}, nil
}

// MarshalText makes a Position a string in JSON.
func (p Position) MarshalText() ([]byte, error) { return []byte(p.String()), nil }

// UnmarshalText reads what MarshalText wrote.
func (p *Position) UnmarshalText(b []byte) error {
	q, err := ParsePosition(string(b))
	if err == nil {
		*p = q
	}
	return err
}

// stateID is the id of the state the record at segment and offset makes:
// its position, and how many changes it is away from its snapshot.
func stateID(segment uint64, offset int64, depth int) string {
	b := make([]byte, 0, 24)
	b = strconv.AppendUint(b, segment, 16)
	b = append(b, '.')
	b = strconv.AppendInt(b, offset, 16)
	b = append(b, '.')
	b = strconv.AppendInt(b, int64(depth), 16)
	return string(b)
}

// ParseID reports whether id has the form of a state id,
// "<segment>.<offset>.<depth>" in hexadecimal, and returns the position of
// its record. It does not say whether the history holds that state.
func ParseID(id string) (Position, error) {
	p, _, ok := parseState(id)
	if !ok {
		return Position{}, fmt.Errorf("history: %q is not a state id", id)
	}
	return p, nil
}

// parseState returns the position and the depth of a state id.
func parseState(id string) (Position, int, bool) {
	i := strings.LastIndexByte(id, '.')
	if i < 0 {
		return Position{}, 0, false
	}
	p, err := ParsePosition(id[:i])
	d, derr := strconv.ParseInt(id[i+1:], 16, 32)
	if err != nil || derr != nil || d < 0 || p.Segment == 0 {
		return Position{}, 0, false
	}
	return p, int(d), true
}
