package analytics

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"dif/internal/history"
	"dif/message"
)

func TestAnalyticsComputeAndIncrementalProjector(t *testing.T) {
	dir := t.TempDir()
	w, err := history.Open(dir, history.Options{SnapshotEvery: 16})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })

	base := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	makeBody := func(status, segment string) string {
		b, _ := json.Marshal(map[string]any{
			"customer": map[string]any{"segment": segment, "bio": strings.Repeat("p", 160)},
			"status":   status,
		})
		return string(b)
	}

	writeOrder := func(idx int, ts time.Time, fail, rollback bool) {
		m := message.New(makeBody("new", "standard"))
		m["orderId"] = fmt.Sprintf("ORD-%d", idx)
		m["secretToken"] = "TOP-SECRET-VALUE-NEVER-STORED"
		inID := w.Append(history.Entry{
			Flow: "orders", Step: "in", Kind: "source", Link: -1,
			Status: history.StatusReceived, Time: ts, Duration: time.Millisecond, After: m, Full: true,
		})
		m[message.State] = inID

		before := m.Copy()
		m[message.Body] = makeBody("validated", "premium")
		valID := w.Append(history.Entry{
			Exec: inID, Parent: inID, Flow: "orders", Step: "validate", Kind: "action", Link: -1,
			Status: history.StatusCompleted, Time: ts.Add(time.Millisecond),
			Duration: time.Duration(idx+1) * time.Millisecond, Before: before, After: m,
		})
		m[message.State] = valID

		if fail {
			failID := w.Append(history.Entry{
				Exec: inID, Parent: valID, Flow: "orders", Step: "charge", Kind: "action", Link: -1,
				Status: history.StatusFailed, Time: ts.Add(10 * time.Millisecond),
				Duration: 25 * time.Millisecond, Error: "declined", ErrorClass: "payment", After: m,
			})
			endStatus := history.StatusExchangeFailed
			if rollback {
				endStatus = history.StatusExchangeRolledBack
			}
			w.Append(history.Entry{
				Exec: inID, Parent: failID, Flow: "orders", Step: "charge", Link: -1,
				Status: endStatus, Time: ts.Add(35 * time.Millisecond), Duration: 35 * time.Millisecond,
				Error: "declined", ErrorClass: "payment", MessageID: m[message.MessageID].(string), Commit: true,
			})
			return
		}
		chargeID := w.Append(history.Entry{
			Exec: inID, Parent: valID, Flow: "orders", Step: "charge", Kind: "action", Link: -1,
			Status: history.StatusCompleted, Time: ts.Add(10 * time.Millisecond),
			Duration: 10 * time.Millisecond, After: m,
		})
		w.Append(history.Entry{
			Exec: inID, Parent: chargeID, Flow: "orders", Link: -1,
			Status: history.StatusExchangeCompleted, Time: ts.Add(20 * time.Millisecond), Duration: 20 * time.Millisecond,
			MessageID: m[message.MessageID].(string), Commit: true,
		})
	}

	// Write first 4 orders in hour 10:00 (3 completed, 1 failed).
	for i := 0; i < 4; i++ {
		writeOrder(i, base.Add(time.Duration(i)*time.Minute), i == 3, false)
	}

	r := w.Reader()
	ctx := context.Background()
	proj := NewProjector(r)
	if err := proj.Advance(ctx); err != nil {
		t.Fatal(err)
	}
	rep1 := proj.Snapshot()
	if len(rep1.Flows) != 1 || rep1.Flows[0].Executions != 4 || rep1.Flows[0].Completed != 3 || rep1.Flows[0].Failed != 1 {
		t.Fatalf("rep1 flows = %+v", rep1.Flows)
	}

	// Append 2 more orders in hour 11:00 (1 completed, 1 rolled back), then advance incrementally.
	writeOrder(4, base.Add(time.Hour), false, false)
	writeOrder(5, base.Add(time.Hour+5*time.Minute), true, true)
	if err := proj.Advance(ctx); err != nil {
		t.Fatal(err)
	}
	rep := proj.Snapshot()

	// Verify flow stats.
	if len(rep.Flows) != 1 {
		t.Fatalf("flows = %+v", rep.Flows)
	}
	fs := rep.Flows[0]
	if fs.Executions != 6 || fs.Completed != 4 || fs.Failed != 1 || fs.RolledBack != 1 {
		t.Errorf("flow stats = %+v, want 6 execs (4 completed, 1 failed, 1 rolledBack)", fs)
	}
	if len(fs.TopErrors) != 1 || fs.TopErrors[0].Class != "payment" || fs.TopErrors[0].Count != 2 {
		t.Errorf("top errors = %+v", fs.TopErrors)
	}

	// Verify step stats.
	byStep := map[string]StepStats{}
	for _, s := range rep.Steps {
		byStep[s.Step] = s
	}
	if s := byStep["charge"]; s.Count != 6 || s.Errors != 2 || s.Latency.MaxNanos != int64(25*time.Millisecond) {
		t.Errorf("charge step stats = %+v", s)
	}
	if s := byStep["validate"]; s.Count != 6 || s.Errors != 0 || s.Latency.P50Nanos <= 0 || s.Latency.P95Nanos < s.Latency.P50Nanos {
		t.Errorf("validate step stats = %+v", s)
	}

	// Verify hourly buckets.
	if len(rep.Hours) != 2 {
		t.Fatalf("hours = %+v, want 2 buckets", rep.Hours)
	}
	if rep.Hours[0].Messages != 4 || rep.Hours[0].Errors != 1 || rep.Hours[0].Rollbacks != 0 {
		t.Errorf("hour 0 = %+v", rep.Hours[0])
	}
	if rep.Hours[1].Messages != 2 || rep.Hours[1].Errors != 1 || rep.Hours[1].Rollbacks != 1 {
		t.Errorf("hour 1 = %+v", rep.Hours[1])
	}

	// Verify field mutation leaderboard includes nested patched paths AND never leaks any value!
	fieldMap := map[string]FieldMutationStats{}
	for _, fm := range rep.Fields {
		fieldMap[fm.Field] = fm
	}
	if fm, ok := fieldMap["body.customer.segment"]; !ok || fm.Mutations != 6 {
		t.Errorf("body.customer.segment stats = %+v (ok=%v)", fm, ok)
	}
	if fm, ok := fieldMap["orderId"]; !ok || fm.Mutations != 6 {
		t.Errorf("orderId stats = %+v (ok=%v)", fm, ok)
	}
	rawJSON, _ := json.Marshal(rep)
	if strings.Contains(string(rawJSON), "TOP-SECRET-VALUE-NEVER-STORED") || strings.Contains(string(rawJSON), "ORD-0") {
		t.Fatalf("analytics report leaked message/header values: %s", rawJSON)
	}

	// Verify on-demand Compute with time filter matches only hour 11:00.
	filtered, err := Compute(ctx, r, Filter{Flow: "orders", Since: base.Add(30 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered.Flows) != 1 || filtered.Flows[0].Executions != 2 {
		t.Errorf("filtered Compute = %+v, want 2 executions", filtered.Flows)
	}
}

func TestLatencySamplerBoundedMemory(t *testing.T) {
	s := newLatencySampler()
	for i := 1; i <= 10000; i++ {
		s.add(int64(i) * int64(time.Microsecond))
	}
	if len(s.samples) != maxLatencySamples {
		t.Fatalf("samples len = %d, want bounded %d", len(s.samples), maxLatencySamples)
	}
	st := s.stats()
	if st.MaxNanos != int64(10000*time.Microsecond) {
		t.Errorf("max = %d, want 10ms", st.MaxNanos)
	}
	if st.AvgNanos < int64(4900*time.Microsecond) || st.AvgNanos > int64(5100*time.Microsecond) {
		t.Errorf("avg = %d, want ~5ms", st.AvgNanos)
	}
	if st.P50Nanos < int64(4000*time.Microsecond) || st.P50Nanos > int64(6000*time.Microsecond) {
		t.Errorf("p50 = %d, want ~5ms", st.P50Nanos)
	}
	if st.P95Nanos < int64(8500*time.Microsecond) || st.P99Nanos < st.P95Nanos {
		t.Errorf("p95/p99 out of range: %+v", st)
	}
}
