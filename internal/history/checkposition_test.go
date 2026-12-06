package history

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"

	"dif/message"
)

func TestCheckPosition(t *testing.T) {
	dir := t.TempDir()
	w := openWriter(t, dir, Options{SegmentBytes: 4 << 10, MaxBytes: 16 << 10})
	fill(t, w, 8)
	r := w.Reader()
	segs, err := listSegments(dir)
	if err != nil || len(segs) < 2 || segs[0] == 1 {
		t.Fatalf("segments = %v, %v; want some dropped and at least two left", segs, err)
	}
	oldest, newest := segs[0], segs[len(segs)-1]
	info, err := os.Stat(segmentPath(dir, oldest))
	if err != nil {
		t.Fatal(err)
	}
	newestInfo, err := os.Stat(segmentPath(dir, newest))
	if err != nil {
		t.Fatal(err)
	}
	var record Transition
	for _, tr := range all(t, r, Filter{}) {
		if tr.Position.Segment == oldest && tr.Position.Offset > 0 {
			record = tr
			break
		}
	}
	if record.ID == "" {
		t.Fatalf("no record in segment %d", oldest)
	}
	end, err := r.End()
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name string
		p    Position
		want error
	}{
		{"the zero position", Position{}, nil},
		{"the start of a segment", Position{Segment: oldest}, nil},
		{"the start of the newest segment", Position{Segment: newest}, nil},
		{"a record boundary", record.Position, nil},
		{"the boundary after a record", record.Next, nil},
		{"the end of a segment", Position{oldest, info.Size()}, nil},
		{"the end of the log", end, nil},
		{"an offset inside a frame", Position{oldest, record.Position.Offset + 1}, ErrNotFound},
		{"an offset inside a frame header", Position{oldest, record.Position.Offset + headerSize/2}, ErrNotFound},
		{"past the file size of the newest segment", Position{newest, newestInfo.Size() + 1}, ErrNotFound},
		{"past the file size of a sealed segment", Position{oldest, info.Size() + 1}, nil}, // records lost in a crash
		{"a newer segment", Position{Segment: newest + 1}, ErrNotFound},
		{"segment 0", Position{0, record.Position.Offset}, ErrNotFound},
		{"a dropped segment", Position{oldest - 1, record.Position.Offset}, ErrExpired},
		{"the start of a dropped segment", Position{Segment: 1}, ErrExpired},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := r.CheckPosition(c.p)
			if c.want == nil && err != nil || c.want != nil && !errors.Is(err, c.want) {
				t.Errorf("CheckPosition(%v) = %v, want %v", c.p, err, c.want)
			}
		})
	}
}

func TestCheckPositionOfAnEmptyHistory(t *testing.T) {
	r, err := OpenReader(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := r.CheckPosition(Position{}); err != nil {
		t.Errorf("CheckPosition of the zero position = %v", err)
	}
	if err := r.CheckPosition(Position{1, 0x40}); !errors.Is(err, ErrNotFound) {
		t.Errorf("CheckPosition of a cursor in an empty history = %v, want ErrNotFound", err)
	}
}

// TestCheckPositionAfterACrash: what a crash leaves after the last whole
// record of a segment. The cursor a client kept, the end of the whole
// records, is refused while the segment is the newest (it may still be
// written) and accepted once a later segment exists, where Scan goes on.
func TestCheckPositionAfterACrash(t *testing.T) {
	for _, c := range []struct {
		name   string
		damage func(t *testing.T, path string, end int64)
	}{
		{"a frame cut off in its header", func(t *testing.T, path string, end int64) {
			appendBytes(t, path, []byte(magic+"\x00\x00\x01"))
		}},
		{"a tail of zeros", func(t *testing.T, path string, end int64) {
			appendBytes(t, path, make([]byte, 4096))
		}},
		{"records lost", func(t *testing.T, path string, end int64) {
			if err := os.Truncate(path, end-7); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			w, err := Open(dir, Options{})
			if err != nil {
				t.Fatal(err)
			}
			s := newSim(t, w, "f", message.New("a"))
			s.step("one", func(m message.Message) { m["h"] = 1 })
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			r, err := OpenReader(dir)
			if err != nil {
				t.Fatal(err)
			}
			cursor, err := r.End()
			if err != nil || cursor.Segment != 1 {
				t.Fatalf("End = %v, %v", cursor, err)
			}
			c.damage(t, segmentPath(dir, 1), cursor.Offset)
			if err := r.CheckPosition(cursor); !errors.Is(err, ErrNotFound) {
				t.Errorf("in the newest segment: CheckPosition(%v) = %v, want ErrNotFound", cursor, err)
			}
			w2 := openWriter(t, dir, Options{})
			s2 := newSim(t, w2, "f", message.New("b"))
			w2.Flush()
			if err := r.CheckPosition(cursor); err != nil {
				t.Errorf("in a sealed segment: CheckPosition(%v) = %v, want nil", cursor, err)
			}
			var got []string
			if _, err := r.Scan(context.Background(), cursor, Filter{}, func(tr Transition) bool { got = append(got, tr.ID); return true }); err != nil || len(got) != 1 || got[0] != s2.exec {
				t.Errorf("Scan from the cursor = %v, %v; want the record of the new segment", got, err)
			}
		})
	}
}

func appendBytes(t *testing.T, path string, b []byte) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Join([][]byte{data, b}, nil), 0600); err != nil {
		t.Fatal(err)
	}
}
