package history

import (
	"errors"
	"os"
	"testing"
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
		{"past the file size", Position{oldest, info.Size() + 1}, ErrNotFound},
		{"a newer segment", Position{Segment: newest + 1}, ErrNotFound},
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
