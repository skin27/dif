package views

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	flowimpl "dif/flows/impl"
	"dif/internal/channels"
	"dif/message"
	stepdef "dif/steps/definition"
)

// stubCompiler evaluates simple header/body expressions for unit tests without
// coupling internal/views tests to steps/impl.
type stubCompiler struct{}

func (stubCompiler) CompileValue(expr string) (func(context.Context, message.Message) (any, error), error) {
	if strings.HasPrefix(expr, "${header.") && strings.HasSuffix(expr, "}") {
		name := expr[len("${header.") : len(expr)-1]
		return func(_ context.Context, m message.Message) (any, error) {
			return m[name], nil
		}, nil
	}
	if expr == "${body}" {
		return func(_ context.Context, m message.Message) (any, error) {
			return m[message.Body], nil
		}, nil
	}
	return func(_ context.Context, _ message.Message) (any, error) {
		return expr, nil
	}, nil
}

func (stubCompiler) CompileBool(expr string) (func(context.Context, message.Message) (bool, error), error) {
	if expr == "${header.amount} > 0" {
		return func(_ context.Context, m message.Message) (bool, error) {
			n, ok := toNumber(m["amount"])
			return ok && n > 0, nil
		}, nil
	}
	return func(_ context.Context, _ message.Message) (bool, error) { return true, nil }, nil
}

func sampleSpec(durable bool) flowimpl.ViewSpec {
	return flowimpl.ViewSpec{
		Name:    "customer-totals",
		Flow:    "orders",
		Step:    "charge",
		Status:  stepdef.NodeCompleted,
		Start:   flowimpl.ViewStartBeginning,
		Durable: durable,
		Key:     "${header.customerId}",
		Where:   "${header.amount} > 0",
		Fields: []flowimpl.ViewFieldSpec{
			{Name: "orders", Op: flowimpl.ViewOpCount},
			{Name: "total", Op: flowimpl.ViewOpSum, Value: "${header.amount}"},
			{Name: "avgOrder", Op: flowimpl.ViewOpAvg, Value: "${header.amount}"},
			{Name: "minOrder", Op: flowimpl.ViewOpMin, Value: "${header.amount}"},
			{Name: "maxOrder", Op: flowimpl.ViewOpMax, Value: "${header.amount}"},
			{Name: "firstOrder", Op: flowimpl.ViewOpFirst, Value: "${header.orderId}"},
			{Name: "lastOrder", Op: flowimpl.ViewOpLast, Value: "${header.orderId}"},
			{Name: "skus", Op: flowimpl.ViewOpSet, Value: "${header.sku}"},
			{Name: "snapshot", Op: flowimpl.ViewOpLatest},
		},
	}
}

func orderMsg(customer, orderID, sku string, amount any, body string) message.Message {
	m := message.New(body)
	m["customerId"] = customer
	m["orderId"] = orderID
	m["sku"] = sku
	m["amount"] = amount
	return m
}

func TestReducersAndQuery(t *testing.T) {
	v, err := New(sampleSpec(false), stubCompiler{}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	events := []struct {
		id  string
		msg message.Message
	}{
		{"s1", orderMsg("alice", "ord-1", "A", 30.0, "b1")},
		{"s2", orderMsg("alice", "ord-2", "B", "50", "b2")},
		{"s3", orderMsg("alice", "ord-3", "A", 40.0, "b3")},      // duplicate SKU A
		{"s4", orderMsg("alice", "ord-0", "Z", -10.0, "refund")}, // filtered out by where
		{"s5", orderMsg("bob", "ord-4", "C", 200.0, "b4")},
		{"s6", orderMsg("carol", "ord-5", "B", 10.0, "b5")},
	}
	for _, ev := range events {
		if err := v.Apply(ctx, ev.msg, ev.id, ""); err != nil {
			t.Fatalf("Apply(%s): %v", ev.id, err)
		}
	}

	alice, ok := v.Get("alice")
	if !ok {
		t.Fatal("alice not found")
	}
	if alice["orders"] != int64(3) || alice["total"] != 120.0 || alice["avgOrder"] != 40.0 ||
		alice["minOrder"] != 30.0 || alice["maxOrder"] != 50.0 ||
		alice["firstOrder"] != "ord-1" || alice["lastOrder"] != "ord-3" ||
		alice["snapshot"] != "b3" {
		t.Fatalf("alice row mismatch: %+v", alice)
	}
	if !reflect.DeepEqual(alice["skus"], []any{"A", "B"}) {
		t.Fatalf("alice skus = %#v, want [A B]", alice["skus"])
	}

	// Query: filter, sort descending, limit.
	rows, err := v.Query(stepdef.ViewQuery{Where: "total >= 100 && orders >= 1", Sort: "-total", Limit: 2})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(rows) != 2 || rows[0]["key"] != "bob" || rows[1]["key"] != "alice" {
		t.Fatalf("top rows = %+v", rows)
	}

	// Query: contains on set field and string field.
	rows, err = v.Query(stepdef.ViewQuery{Where: "skus contains 'B' && key != 'carol'"})
	if err != nil {
		t.Fatalf("Query contains: %v", err)
	}
	if len(rows) != 1 || rows[0]["key"] != "alice" {
		t.Fatalf("contains rows = %+v", rows)
	}

	// Query: invalid where fails cleanly.
	if _, err := v.Query(stepdef.ViewQuery{Where: "total ~ 5"}); err == nil {
		t.Fatal("expected error for invalid operator")
	}
	if _, err := v.Query(stepdef.ViewQuery{Limit: -1}); err == nil {
		t.Fatal("expected error for negative limit")
	}
}

func TestDurableCrashRecoveryNeverDoubleCounts(t *testing.T) {
	dir := t.TempDir()
	cfg := channels.Config{Directory: dir}
	rt, err := channels.Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	vs, err := rt.OpenViewStore("customer-totals")
	if err != nil {
		t.Fatalf("OpenViewStore: %v", err)
	}
	v, err := New(sampleSpec(true), stubCompiler{}, vs)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if err := v.Apply(ctx, orderMsg("alice", "ord-1", "A", 40.0, "b1"), "1.1.1", "1:100"); err != nil {
		t.Fatal(err)
	}
	if err := v.Apply(ctx, orderMsg("alice", "ord-2", "B", 60.0, "b2"), "1.2.1", "1:200"); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate restart: reopen journal and view, then replay overlapping stateId "1.2.1"
	// plus a new event "1.3.1". avg and sum must remain exact with zero double-counting!
	rt2, err := channels.Open(cfg)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer rt2.Close()
	vs2, err := rt2.OpenViewStore("customer-totals")
	if err != nil {
		t.Fatalf("OpenViewStore after restart: %v", err)
	}
	v2, err := New(sampleSpec(true), stubCompiler{}, vs2)
	if err != nil {
		t.Fatalf("New after restart: %v", err)
	}
	if v2.Cursor() != "1:200" {
		t.Fatalf("recovered cursor = %q, want 1:200", v2.Cursor())
	}
	// Re-apply already committed stateId "1.2.1" -> must be ignored!
	if err := v2.Apply(ctx, orderMsg("alice", "ord-2", "B", 60.0, "b2"), "1.2.1", "1:200"); err != nil {
		t.Fatal(err)
	}
	// Apply new stateId "1.3.1" -> total becomes 150, avg becomes 50 (150/3).
	if err := v2.Apply(ctx, orderMsg("alice", "ord-3", "C", 50.0, "b3"), "1.3.1", "1:300"); err != nil {
		t.Fatal(err)
	}
	alice, ok := v2.Get("alice")
	if !ok {
		t.Fatal("alice missing after restart")
	}
	if alice["orders"] != int64(3) || alice["total"] != 150.0 || alice["avgOrder"] != 50.0 {
		t.Fatalf("after restart alice = %+v, want orders=3 total=150 avg=50", alice)
	}

	// Offline LoadFromJournal reads exact materialized rows without .dil file.
	rowsByView, statuses, err := LoadFromJournal(dir)
	if err != nil {
		t.Fatalf("LoadFromJournal: %v", err)
	}
	if len(statuses) != 1 || statuses[0].Name != "customer-totals" || statuses[0].Events != 3 {
		t.Fatalf("offline statuses = %+v", statuses)
	}
	if rows := rowsByView["customer-totals"]; len(rows) != 1 || rows[0]["avgOrder"] != 50.0 {
		t.Fatalf("offline rows = %+v", rows)
	}
}

func TestMaxKeysLimit(t *testing.T) {
	spec := sampleSpec(false)
	spec.MaxKeys = 2
	v, err := New(spec, stubCompiler{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := v.Apply(ctx, orderMsg("k1", "o1", "s", 10, ""), "s1", ""); err != nil {
		t.Fatal(err)
	}
	if err := v.Apply(ctx, orderMsg("k2", "o2", "s", 20, ""), "s2", ""); err != nil {
		t.Fatal(err)
	}
	// Updating existing key k1 must succeed.
	if err := v.Apply(ctx, orderMsg("k1", "o3", "s", 15, ""), "s3", ""); err != nil {
		t.Fatalf("update existing key failed: %v", err)
	}
	// New key k3 must fail with ErrMaxKeys and increment Dropped.
	if err := v.Apply(ctx, orderMsg("k3", "o4", "s", 30, ""), "s4", ""); !errors.Is(err, ErrMaxKeys) {
		t.Fatalf("expected ErrMaxKeys, got %v", err)
	}
	if st := v.Status(); st.Keys != 2 || st.Dropped != 1 {
		t.Fatalf("status = %+v, want keys=2 dropped=1", st)
	}
}

type fakeTap struct {
	mu  sync.Mutex
	fns map[string]func(stepdef.NodeRecord)
}

func (f *fakeTap) Listen(flow, step, status string, fn func(stepdef.NodeRecord)) func() {
	f.mu.Lock()
	if f.fns == nil {
		f.fns = map[string]func(stepdef.NodeRecord){}
	}
	key := flow + "/" + step
	f.fns[key] = fn
	f.mu.Unlock()
	return func() {
		f.mu.Lock()
		delete(f.fns, key)
		f.mu.Unlock()
	}
}

func (f *fakeTap) emit(flow, step string, m message.Message) {
	f.mu.Lock()
	fn := f.fns[flow+"/"+step]
	f.mu.Unlock()
	if fn != nil {
		fn(stepdef.NodeRecord{Flow: flow, Step: step, Status: stepdef.NodeCompleted, Time: time.Now(), Message: m})
	}
}

func TestManagerLiveTapAndReplaceViews(t *testing.T) {
	tap := &fakeTap{}
	mgr := NewManager(nil, nil, tap, stubCompiler{}, nil)
	spec := sampleSpec(false)
	spec.Start = flowimpl.ViewStartLatest
	if _, err := mgr.Register(spec); err != nil {
		t.Fatal(err)
	}
	if err := mgr.StartAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	tap.emit("orders", "charge", orderMsg("alice", "o1", "X", 75.0, "hi"))
	row, ok, err := mgr.Get("customer-totals", "alice")
	if err != nil || !ok || row["total"] != 75.0 {
		t.Fatalf("Get = (%+v, %v, %v)", row, ok, err)
	}

	// ReplaceViews removes old view cleanly.
	if err := mgr.ReplaceViews(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mgr.Get("customer-totals", "alice"); !errors.Is(err, ErrViewNotFound) {
		t.Fatalf("expected ErrViewNotFound after ReplaceViews, got %v", err)
	}
}
