package history

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"dif/message"
)

func TestSegmentIndexLifecycleAndParity(t *testing.T) {
	dir := t.TempDir()
	// Small segment size to force multiple sealed segments.
	w := openWriter(t, dir, Options{
		SegmentBytes:  4096,
		MaxBytes:      1 << 20,
		SnapshotEvery: 8,
		IndexKeys:     []string{"orderId", "customerId", "body.customer.segment"},
	})

	baseTime := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	var targetMsgID, targetCorrID string

	makeBody := func(segment, status string) string {
		b, _ := json.Marshal(map[string]any{
			"customer": map[string]any{"segment": segment, "note": strings.Repeat("x", 160)},
			"status":   status,
		})
		return string(b)
	}

	for i := 0; i < 30; i++ {
		flow := "orders"
		if i%3 == 0 {
			flow = "billing"
		}
		m := message.New(makeBody("standard", "new"))
		m["orderId"] = fmt.Sprintf("order-%d", i)
		m["customerId"] = fmt.Sprintf("C%03d", i%5)
		m["region"] = "eu"
		if i%2 == 0 {
			m["region"] = "us"
		}
		m[message.CorrelationID] = fmt.Sprintf("corr-%d", i%10)
		if i == 17 {
			targetMsgID = text(m, message.MessageID)
			targetCorrID = text(m, message.CorrelationID)
		}
		t0 := baseTime.Add(time.Duration(i) * time.Minute)
		execID := w.Append(Entry{
			Flow: flow, Step: "in", Kind: "source", Link: -1,
			Status: StatusReceived, Time: t0, After: m, Full: true,
		})
		m[message.State] = execID

		before := m.Copy()
		if i == 17 {
			m[message.Body] = makeBody("premium", "new")
		} else {
			m[message.Body] = makeBody("standard", "checked")
		}
		st1 := w.Append(Entry{
			Exec: execID, Parent: execID, Flow: flow, Step: "enrich", Kind: "action", Link: -1,
			Status: StatusCompleted, Time: t0.Add(10 * time.Millisecond), Duration: 10 * time.Millisecond,
			Before: before, After: m,
		})
		m[message.State] = st1

		endStatus := StatusExchangeCompleted
		if i%7 == 0 {
			stFail := w.Append(Entry{
				Exec: execID, Parent: st1, Flow: flow, Step: "charge", Kind: "action", Link: -1,
				Status: StatusFailed, Time: t0.Add(20 * time.Millisecond), Duration: 10 * time.Millisecond,
				Error: "payment declined", ErrorClass: "payment", After: m,
			})
			m[message.State] = stFail
			endStatus = StatusExchangeFailed
		}
		w.Append(Entry{
			Exec: execID, Parent: text(m, message.State), Flow: flow, Link: -1,
			Status: endStatus, Time: t0.Add(30 * time.Millisecond), Duration: 30 * time.Millisecond,
			MessageID: text(m, message.MessageID), CorrelationID: text(m, message.CorrelationID), Commit: true,
		})
	}

	// Verify live reader works before Close (active segment in-memory index + sealed .dhi files).
	liveReader := w.Reader()
	segs, err := listSegments(dir)
	if err != nil || len(segs) < 3 {
		t.Fatalf("expected >= 3 segments, got %v (err=%v)", segs, err)
	}
	for _, seg := range segs[:len(segs)-1] {
		if _, err := os.Stat(indexPath(dir, seg)); err != nil {
			t.Errorf("sealed segment %016x missing .dhi: %v", seg, err)
		}
	}

	// Close writer: active segment should also receive a .dhi file.
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	lastSeg := segs[len(segs)-1]
	if _, err := os.Stat(indexPath(dir, lastSeg)); err != nil {
		t.Errorf("closed active segment %016x missing .dhi: %v", lastSeg, err)
	}

	indexedReader, err := OpenReader(dir)
	if err != nil {
		t.Fatal(err)
	}
	plainReader, err := OpenReader(dir)
	if err != nil {
		t.Fatal(err)
	}
	plainReader.disableIdx = true

	filters := []struct {
		name string
		f    Filter
	}{
		{"messageId", Filter{MessageID: targetMsgID}},
		{"correlationId", Filter{CorrelationID: targetCorrID}},
		{"flow", Filter{Flow: "billing"}},
		{"flow+step", Filter{Flow: "orders", Step: "enrich"}},
		{"step-only", Filter{Step: "charge"}},
		{"status-single", Filter{Status: []string{StatusFailed}}},
		{"status-multi", Filter{Status: []string{StatusFailed, StatusExchangeFailed}}},
		{"time-window", Filter{Since: baseTime.Add(10 * time.Minute), Until: baseTime.Add(20 * time.Minute)}},
		{"time-miss-future", Filter{Since: baseTime.Add(2 * time.Hour)}},
		{"where-indexed", Filter{Where: map[string]string{"orderId": "order-17"}}},
		{"where-mixed", Filter{Where: map[string]string{"customerId": "C002", "region": "us"}}},
		{"where-nested-patch", Filter{Where: map[string]string{"body.customer.segment": "premium"}}},
		{"field-nested", Filter{Field: "body.customer.segment"}},
		{"combined", Filter{Flow: "orders", Step: "enrich", Status: []string{StatusCompleted}, Since: baseTime.Add(15 * time.Minute)}},
		{"no-match", Filter{MessageID: "non-existent-id"}},
	}

	ctx := context.Background()
	for _, tc := range filters {
		t.Run("parity/"+tc.name, func(t *testing.T) {
			// Scan parity (including cursor continuation).
			var gotIdx, gotPlain []Transition
			posIdx, errIdx := indexedReader.Scan(ctx, Position{}, tc.f, func(tr Transition) bool {
				gotIdx = append(gotIdx, tr)
				return true
			})
			posPlain, errPlain := plainReader.Scan(ctx, Position{}, tc.f, func(tr Transition) bool {
				gotPlain = append(gotPlain, tr)
				return true
			})
			if errIdx != nil || errPlain != nil {
				t.Fatalf("Scan errs: idx=%v plain=%v", errIdx, errPlain)
			}
			if !reflect.DeepEqual(gotIdx, gotPlain) {
				t.Fatalf("Scan mismatch:\n idx=%d items\n plain=%d items", len(gotIdx), len(gotPlain))
			}
			if posIdx != posPlain {
				t.Errorf("Scan final cursor idx=%v != plain=%v", posIdx, posPlain)
			}

			// Last parity.
			lastIdx, err1 := indexedReader.Last(ctx, tc.f, 5)
			lastPlain, err2 := plainReader.Last(ctx, tc.f, 5)
			if err1 != nil || err2 != nil {
				t.Fatalf("Last errs: idx=%v plain=%v", err1, err2)
			}
			if !reflect.DeepEqual(lastIdx, lastPlain) {
				t.Fatalf("Last mismatch: idx=%d plain=%d", len(lastIdx), len(lastPlain))
			}

			// Timeline parity.
			tlIdx, err1 := indexedReader.Timeline(ctx, tc.f)
			tlPlain, err2 := plainReader.Timeline(ctx, tc.f)
			if err1 != nil || err2 != nil {
				t.Fatalf("Timeline errs: idx=%v plain=%v", err1, err2)
			}
			if !reflect.DeepEqual(tlIdx, tlPlain) {
				t.Fatalf("Timeline mismatch: idx=%d plain=%d", len(tlIdx), len(tlPlain))
			}
		})
	}

	// Outcomes parity (both outputs and failures).
	for _, sel := range []Select{{Outputs: true}, {Failures: true}, {Outputs: true, Failures: true}} {
		var outIdx, outPlain []string
		posIdx, err1 := indexedReader.Outcomes(ctx, "orders", "charge", sel, Position{}, func(tr Transition, _ State, ok bool) bool {
			outIdx = append(outIdx, fmt.Sprintf("%s:%v", tr.ID, ok))
			return true
		})
		posPlain, err2 := plainReader.Outcomes(ctx, "orders", "charge", sel, Position{}, func(tr Transition, _ State, ok bool) bool {
			outPlain = append(outPlain, fmt.Sprintf("%s:%v", tr.ID, ok))
			return true
		})
		if err1 != nil || err2 != nil || !reflect.DeepEqual(outIdx, outPlain) || posIdx != posPlain {
			t.Errorf("Outcomes(%+v) mismatch: idx=(%v,%v,%v) plain=(%v,%v,%v)", sel, outIdx, posIdx, err1, outPlain, posPlain, err2)
		}
	}

	// Verify liveReader (now backed by closed .dhi files) also matches.
	liveHits, err := liveReader.Last(ctx, Filter{MessageID: targetMsgID}, 10)
	if err != nil || len(liveHits) == 0 {
		t.Fatalf("liveReader Last = %d, %v", len(liveHits), err)
	}
}

func TestSegmentIndexCorruptMissingFallbackAndRebuild(t *testing.T) {
	dir := t.TempDir()
	w := openWriter(t, dir, Options{SegmentBytes: 2048, MaxBytes: 1 << 20, IndexKeys: []string{"orderId"}})

	var targetID string
	for i := 0; i < 12; i++ {
		m := message.New(strings.Repeat("payload-", 40))
		m["orderId"] = fmt.Sprintf("ord-%d", i)
		if i == 7 {
			targetID = text(m, message.MessageID)
		}
		s := newSim(t, w, "orders", m)
		s.end(StatusExchangeCompleted)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	segs, err := listSegments(dir)
	if err != nil || len(segs) < 2 {
		t.Fatalf("expected >= 2 segments, got %v", segs)
	}
	// Delete first .dhi and corrupt second .dhi.
	_ = os.Remove(indexPath(dir, segs[0]))
	if err := os.WriteFile(indexPath(dir, segs[1]), []byte("DHI1corrupt-garbage"), 0600); err != nil {
		t.Fatal(err)
	}

	r, err := OpenReader(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tl, err := r.Timeline(ctx, Filter{MessageID: targetID})
	if err != nil || len(tl) != 2 {
		t.Fatalf("fallback Timeline = %d, err = %v, want 2", len(tl), err)
	}
	hits, err := r.Last(ctx, Filter{Where: map[string]string{"orderId": "ord-7"}}, 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("fallback Where = %d, err = %v, want 1", len(hits), err)
	}

	// Rebuild indexes and verify all .dhi files are valid and readable.
	rebuilt, err := r.RebuildIndexes(ctx, "orderId")
	if err != nil || rebuilt != len(segs) {
		t.Fatalf("RebuildIndexes = %d, %v, want %d", rebuilt, err, len(segs))
	}
	for _, seg := range segs {
		idx, ok := readIndexFile(indexPath(dir, seg), seg)
		if !ok || idx.RecordCount == 0 {
			t.Errorf("rebuilt index %016x invalid: ok=%v", seg, ok)
		}
	}
	hits, err = r.Last(ctx, Filter{Where: map[string]string{"orderId": "ord-7"}}, 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("rebuilt Where = %d, err = %v, want 1", len(hits), err)
	}
}

func TestSegmentIndexCleanupOnExpiry(t *testing.T) {
	dir := t.TempDir()
	// MaxBytes small enough to force oldest segments (and their .dhi files) to expire.
	w := openWriter(t, dir, Options{SegmentBytes: 2048, MaxBytes: 6144})
	for i := 0; i < 40; i++ {
		m := message.New(strings.Repeat("x", 300))
		m["orderId"] = fmt.Sprintf("ord-%d", i)
		s := newSim(t, w, "expire", m)
		s.end(StatusExchangeCompleted)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	segs, err := listSegments(dir)
	if err != nil || len(segs) == 0 {
		t.Fatalf("listSegments = %v, %v", segs, err)
	}
	if segs[0] <= 1 {
		t.Fatalf("expected segment 1 to be expired, oldest segment is %d", segs[0])
	}
	// Segment 1's .dhi must have been deleted alongside segment 1's .dhl.
	if _, err := os.Stat(indexPath(dir, 1)); !os.IsNotExist(err) {
		t.Errorf("expired segment 1 still has .dhi file: err=%v", err)
	}
	// Remaining segments must have .dhi files.
	for _, seg := range segs {
		if _, err := os.Stat(indexPath(dir, seg)); err != nil {
			t.Errorf("retained segment %016x missing .dhi: %v", seg, err)
		}
	}
}

func BenchmarkHistoryIndex(b *testing.B) {
	dir := b.TempDir()
	w, err := Open(dir, Options{
		SegmentBytes:  256 << 10,
		MaxBytes:      64 << 20,
		SnapshotEvery: 16,
		IndexKeys:     []string{"orderId"},
	})
	if err != nil {
		b.Fatal(err)
	}
	const totalMessages = 4000
	var needleMsgID string
	payload := strings.Repeat("order-item-data-", 40) // ~640B per snapshot
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < totalMessages; i++ {
		m := message.New(payload)
		m["orderId"] = fmt.Sprintf("ORD-%06d", i)
		if i == 100 { // early segment so sequential scan must walk through many segments
			needleMsgID = text(m, message.MessageID)
		}
		ts := t0.Add(time.Duration(i) * time.Second)
		execID := w.Append(Entry{
			Flow: "orders", Step: "in", Kind: "source", Link: -1,
			Status: StatusReceived, Time: ts, After: m, Full: true,
		})
		m[message.State] = execID
		before := m.Copy()
		m["status"] = "validated"
		st1 := w.Append(Entry{
			Exec: execID, Parent: execID, Flow: "orders", Step: "validate", Kind: "action", Link: -1,
			Status: StatusCompleted, Time: ts.Add(time.Millisecond), Duration: time.Millisecond,
			Before: before, After: m,
		})
		w.Append(Entry{
			Exec: execID, Parent: st1, Flow: "orders", Link: -1,
			Status: StatusExchangeCompleted, Time: ts.Add(2 * time.Millisecond), Duration: 2 * time.Millisecond,
			MessageID: text(m, message.MessageID),
		})
	}
	if err := w.Close(); err != nil {
		b.Fatal(err)
	}

	idxReader, err := OpenReader(dir)
	if err != nil {
		b.Fatal(err)
	}
	plainReader, err := OpenReader(dir)
	if err != nil {
		b.Fatal(err)
	}
	plainReader.disableIdx = true
	ctx := context.Background()

	// Warm OS page cache and Reader's sealed .dhi cache equally before timing.
	_, _ = idxReader.Timeline(ctx, Filter{MessageID: needleMsgID})
	_, _ = plainReader.Timeline(ctx, Filter{MessageID: needleMsgID})

	b.Run("TimelineByMessageID/Indexed", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			tl, err := idxReader.Timeline(ctx, Filter{MessageID: needleMsgID})
			if err != nil || len(tl) != 3 {
				b.Fatalf("Timeline = %d, %v", len(tl), err)
			}
		}
	})
	b.Run("TimelineByMessageID/Unindexed", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			tl, err := plainReader.Timeline(ctx, Filter{MessageID: needleMsgID})
			if err != nil || len(tl) != 3 {
				b.Fatalf("Timeline = %d, %v", len(tl), err)
			}
		}
	})
	b.Run("WhereOrderID/Indexed", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			hits, err := idxReader.Last(ctx, Filter{Where: map[string]string{"orderId": "ORD-000100"}}, 10)
			if err != nil || len(hits) != 1 {
				b.Fatalf("Last = %d, %v", len(hits), err)
			}
		}
	})
	b.Run("WhereOrderID/Unindexed", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			hits, err := plainReader.Last(ctx, Filter{Where: map[string]string{"orderId": "ORD-000100"}}, 10)
			if err != nil || len(hits) != 1 {
				b.Fatalf("Last = %d, %v", len(hits), err)
			}
		}
	})
}
