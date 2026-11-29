package channels

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestViewStorePersistenceAndCompaction(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{Directory: dir, MaxMessageBytes: 64 << 10, MaxDiskBytes: 512 << 10}
	rt, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	vs, err := rt.OpenViewStore("totals")
	if err != nil {
		t.Fatalf("OpenViewStore: %v", err)
	}
	// Write enough updates to force journal compaction as well.
	for i := 1; i <= 120; i++ {
		key := fmt.Sprintf("cust-%02d", i%20)
		raw := json.RawMessage(fmt.Sprintf(`{"key":%q,"count":%d}`, key, i))
		if err := vs.Commit(ViewSnapshot{
			Node:        "orders/charge",
			Cursor:      fmt.Sprintf("1:%d", i*100),
			LastStateID: fmt.Sprintf("1.%d.1", i),
			Events:      int64(i),
			Rows:        map[string]json.RawMessage{key: raw},
		}); err != nil {
			t.Fatalf("Commit %d: %v", i, err)
		}
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// ReadViews offline without opening Runtime.
	offline, err := ReadViews(dir)
	if err != nil {
		t.Fatalf("ReadViews: %v", err)
	}
	snap, ok := offline["totals"]
	if !ok {
		t.Fatalf("offline views missing totals: %+v", offline)
	}
	if snap.Node != "orders/charge" || snap.Cursor != "1:12000" || snap.LastStateID != "1.120.1" || snap.Events != 120 || len(snap.Rows) != 20 {
		t.Fatalf("unexpected offline snapshot: node=%s cursor=%s last=%s events=%d rows=%d", snap.Node, snap.Cursor, snap.LastStateID, snap.Events, len(snap.Rows))
	}

	// Reopen Runtime and verify exact recovery.
	rt2, err := Open(cfg)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer rt2.Close()
	vs2, err := rt2.OpenViewStore("totals")
	if err != nil {
		t.Fatalf("OpenViewStore after restart: %v", err)
	}
	got := vs2.Snapshot()
	if got.Cursor != "1:12000" || got.LastStateID != "1.120.1" || got.Events != 120 || len(got.Rows) != 20 {
		t.Fatalf("recovered snapshot mismatch: %+v", got)
	}
	if string(got.Rows["cust-00"]) != `{"key":"cust-00","count":120}` {
		t.Errorf("cust-00 = %s", got.Rows["cust-00"])
	}

	// Clear resets state durably.
	if err := vs2.Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if len(vs2.Snapshot().Rows) != 0 {
		t.Fatalf("rows after Clear = %d, want 0", len(vs2.Snapshot().Rows))
	}
}

func TestViewStoreRequiresDirectory(t *testing.T) {
	rt, err := Open(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	if _, err := rt.OpenViewStore("totals"); err == nil {
		t.Fatal("expected error opening durable view store without directory")
	}
}
