package history

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"dif/message"
)

func TestBlameNestedAndTopLevelFields(t *testing.T) {
	dir := t.TempDir()
	// SnapshotEvery: 3 forces a periodic snapshot mid-execution so we verify
	// unchanged fields on periodic snapshots do NOT emit spurious blame entries.
	w := openWriter(t, dir, Options{SnapshotEvery: 3})

	makeBody := func(segment, status string, dropTemp bool) string {
		obj := map[string]any{
			"customer": map[string]any{"id": "C042", "segment": segment},
			"pad":      strings.Repeat("padding-", 40),
			"status":   status,
		}
		if !dropTemp {
			obj["temp"] = "v1"
		}
		b, _ := json.Marshal(obj)
		return string(b)
	}

	m := message.New(makeBody("standard", "new", false))
	m["orderId"] = "ORD-42"
	m["status"] = "created"
	m[message.CorrelationID] = "CORR-42"
	msgID := text(m, message.MessageID)

	s := newSim(t, w, "orders", m)
	s.step("noop", func(m message.Message) {
		m["unrelated"] = "yes"
	})
	s.step("enrich", func(m message.Message) {
		m[message.Body] = makeBody("premium", "new", false) // OpPatch
		m["status"] = "enriched"
	})
	// Forces a periodic snapshot (depth 3 -> snapshot), while leaving segment unchanged!
	s.step("audit", func(m message.Message) {
		m["audited"] = true
	})
	// Pretty-printed JSON forces OpSet fallback; Blame must still detect nested field change & deletion!
	s.step("finalize", func(m message.Message) {
		m[message.Body] = "{\n  \"customer\": {\"id\": \"C042\", \"segment\": \"vip\"},\n  \"status\": \"done\"\n}"
		delete(m, "status")
	})
	lastOrderState := s.ids[len(s.ids)-1]
	s.end(StatusExchangeCompleted)

	// Downstream flow receiving the message via a queue: segment is unchanged, so no blame on billing/in.
	m2 := s.msg.Copy()
	m2[message.State] = lastOrderState
	s2 := newSim(t, w, "billing", m2)
	s2.step("bill", func(m message.Message) {
		m["billed"] = true
	})
	s2.end(StatusExchangeCompleted)

	r := w.Reader()
	ctx := context.Background()

	// 1. Nested JSON body field: body.customer.segment
	entries, err := r.Blame(ctx, msgID, "body.customer.segment")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("Blame(body.customer.segment) = %d entries: %+v, want 3 (in, enrich, finalize)", len(entries), entries)
	}
	if entries[0].Step != "in" || entries[0].Op != OpSet || entries[0].Before != nil || entries[0].After != "standard" {
		t.Errorf("entry[0] = %+v", entries[0])
	}
	if entries[1].Step != "enrich" || entries[1].Op != OpSet || entries[1].Before != "standard" || entries[1].After != "premium" {
		t.Errorf("entry[1] = %+v", entries[1])
	}
	if entries[2].Step != "finalize" || entries[2].Op != OpSet || entries[2].Before != "premium" || entries[2].After != "vip" {
		t.Errorf("entry[2] = %+v", entries[2])
	}

	// 2. Deleted nested JSON field: body.temp
	tempEntries, err := r.Blame(ctx, msgID, "body.temp")
	if err != nil {
		t.Fatal(err)
	}
	if len(tempEntries) != 2 || tempEntries[0].Op != OpSet || tempEntries[1].Op != OpDelete || tempEntries[1].Step != "finalize" {
		t.Errorf("Blame(body.temp) = %+v, want set@in then delete@finalize", tempEntries)
	}

	// 3. Top-level header: status (set, set, delete) — queried by CorrelationID!
	statusEntries, err := r.Blame(ctx, "CORR-42", "status")
	if err != nil {
		t.Fatal(err)
	}
	if len(statusEntries) != 3 {
		t.Fatalf("Blame(CORR-42, status) = %d entries: %+v, want 3", len(statusEntries), statusEntries)
	}
	if statusEntries[0].Step != "in" || statusEntries[0].After != "created" ||
		statusEntries[1].Step != "enrich" || statusEntries[1].Before != "created" || statusEntries[1].After != "enriched" ||
		statusEntries[2].Step != "finalize" || statusEntries[2].Op != OpDelete || statusEntries[2].Before != "enriched" {
		t.Errorf("status blame mismatch: %+v", statusEntries)
	}
}

func TestLineageCrossFlowReplayRollbackAndSubscribe(t *testing.T) {
	dir := t.TempDir()
	w := openWriter(t, dir, Options{})
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	m := message.New(`{"order":"ORD-99"}`)
	m[message.CorrelationID] = "ORD-99"
	msgID := text(m, message.MessageID)

	// Execution 1: orders: in -> charge (completed) -> ship (failed) -> compensating charge -> compensated charge -> exchange.rolled_back
	inID := w.Append(Entry{
		Flow: "orders", Step: "in", Kind: "source", Scheme: "rest", Link: -1,
		Status: StatusReceived, Time: now, After: m, Full: true,
	})
	m[message.State] = inID

	before := m.Copy()
	m["chargeId"] = "CHG-1"
	chargeID := w.Append(Entry{
		Exec: inID, Parent: inID, Flow: "orders", Step: "charge", Kind: "action", Scheme: "https", Link: -1,
		Status: StatusCompleted, Time: now.Add(time.Millisecond), Duration: 5 * time.Millisecond, Before: before, After: m,
	})
	m[message.State] = chargeID

	shipFailID := w.Append(Entry{
		Exec: inID, Parent: chargeID, Flow: "orders", Step: "ship", Kind: "action", Scheme: "https", Link: -1,
		Status: StatusFailed, Time: now.Add(10 * time.Millisecond), Duration: 12 * time.Millisecond,
		Error: "carrier offline", ErrorClass: "net", After: m,
	})

	compStartID := w.Append(Entry{
		Exec: inID, Parent: shipFailID, Joins: []string{chargeID}, Flow: "orders", Step: "charge", Kind: "error", Link: -1,
		Status: StatusCompensating, Time: now.Add(12 * time.Millisecond), After: m, Full: true,
	})
	compDoneID := w.Append(Entry{
		Exec: inID, Parent: compStartID, Joins: []string{chargeID}, Flow: "orders", Step: "charge", Kind: "error", Link: -1,
		Status: StatusCompensated, Time: now.Add(20 * time.Millisecond), Duration: 8 * time.Millisecond, After: m,
	})
	w.Append(Entry{
		Exec: inID, Parent: compDoneID, Flow: "orders", Step: "ship", Link: -1,
		Status: StatusExchangeRolledBack, Time: now.Add(21 * time.Millisecond), Duration: 21 * time.Millisecond,
		MessageID: msgID, CorrelationID: "ORD-99", Commit: true,
	})

	// Execution 2: replay from shipFailID (at ship) -> ship succeeds -> exchange.completed
	replayID := w.Append(Entry{
		Parent: shipFailID, Flow: "orders", Step: "ship", Kind: "action", Link: -1,
		Status: StatusReplayed, Time: now.Add(time.Minute), After: m, Full: true, Note: "manual replay",
	})
	shipOKID := w.Append(Entry{
		Exec: replayID, Parent: replayID, Flow: "orders", Step: "ship", Kind: "action", Link: -1,
		Status: StatusCompleted, Time: now.Add(time.Minute + 5*time.Millisecond), Duration: 5 * time.Millisecond, After: m,
	})
	w.Append(Entry{
		Exec: replayID, Parent: shipOKID, Flow: "orders", Link: -1,
		Status: StatusExchangeCompleted, Time: now.Add(time.Minute + 6*time.Millisecond), Duration: 6 * time.Millisecond,
		MessageID: msgID, CorrelationID: "ORD-99", Commit: true,
	})

	// Execution 3: subscriber flow "audit" subscribing to orders/charge (new MessageID, same CorrelationID, Parent = chargeID).
	subMsg := message.New(`{"order":"ORD-99"}`)
	subMsg[message.CorrelationID] = "ORD-99"
	subMsg[message.CausationID] = msgID
	subInID := w.Append(Entry{
		Parent: chargeID, Flow: "audit", Step: "in", Kind: "source", Scheme: "subscribe", Link: -1,
		Status: StatusReceived, Time: now.Add(2 * time.Millisecond), After: subMsg, Full: true,
	})
	w.Append(Entry{
		Exec: subInID, Parent: subInID, Flow: "audit", Link: -1,
		Status: StatusExchangeCompleted, Time: now.Add(3 * time.Millisecond), Duration: time.Millisecond,
		MessageID: text(subMsg, message.MessageID), CorrelationID: "ORD-99", Commit: true,
	})

	r := w.Reader()
	ctx := context.Background()

	// Querying by msgID should automatically pull in replay AND the causally linked subscribe flow!
	graph, err := r.Lineage(ctx, Filter{MessageID: msgID})
	if err != nil {
		t.Fatal(err)
	}
	if len(graph.Nodes) != 11 {
		t.Fatalf("Lineage nodes = %d, want 11: %+v", len(graph.Nodes), graph.Nodes)
	}

	edgeKinds := map[string]bool{}
	for _, e := range graph.Edges {
		edgeKinds[e.Kind] = true
		switch e.Kind {
		case "replayed", "subscribe", "compensating", "compensated", "compensates":
			if !e.Dashed {
				t.Errorf("edge %+v should be dashed", e)
			}
		}
	}
	for _, wantKind := range []string{"next", "replayed", "subscribe", "compensating", "compensated", "compensates"} {
		if !edgeKinds[wantKind] {
			t.Errorf("missing expected edge kind %q in %v", wantKind, edgeKinds)
		}
	}

	mermaid := graph.FormatMermaid()
	if !strings.HasPrefix(mermaid, "flowchart LR\n") {
		t.Errorf("FormatMermaid header mismatch:\n%s", mermaid)
	}
	for _, want := range []string{`"orders: in (received)"`, `"audit: in (received)"`, `-.->|"replayed"|`, `-.->|"subscribe"|`, `-.->|"compensating"|`, `-.->|"compensates"|`} {
		if !strings.Contains(mermaid, want) {
			t.Errorf("FormatMermaid missing %s:\n%s", want, mermaid)
		}
	}

	tree := graph.FormatTree()
	for _, want := range []string{"orders: in (received)", "(replayed)", "(subscribe)", "(compensating)", "audit: in (received)"} {
		if !strings.Contains(tree, want) {
			t.Errorf("FormatTree missing %q:\n%s", want, tree)
		}
	}

	// JSON serialization sanity check.
	if b, err := json.Marshal(graph); err != nil || !strings.Contains(string(b), `"nodes"`) {
		t.Errorf("LineageGraph JSON marshal failed: %v", err)
	}
}
