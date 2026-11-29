package api

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dif/internal/channels"
	"dif/message"
)

func waitForView(t *testing.T, r *Runtime, name string, cond func([]map[string]any) bool) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rows, err := r.ListView(name)
		if err == nil && cond(rows) {
			return rows
		}
		time.Sleep(15 * time.Millisecond)
	}
	rows, _ := r.ListView(name)
	t.Fatalf("view %q did not satisfy condition in time; rows = %+v, status = %+v", name, rows, r.Views())
	return nil
}

const ordersAndViewsDIL = `flow orders(history: true) {
  message as in
    -> setheader(name: "customerId", language: "simple", value: "${jq('.customer')}") as customer
    -> setheader(name: "amount", language: "simple", value: "${jq('.amount')}") as amount
    -> setheader(name: "orderId", language: "simple", value: "${jq('.id')}") as id
    -> passthrough as charge
}

view customer-totals {
  from: "orders/charge"
  durable: true
  key: "${header.customerId}"
  where: "${header.amount} > 0"
  fields: {
    orders:    { op: "count" }
    total:     { op: "sum", value: "${header.amount}" }
    avgOrder:  { op: "avg", value: "${header.amount}" }
    maxOrder:  { op: "max", value: "${header.amount}" }
    lastOrder: { op: "last", value: "${header.orderId}" }
  }
}

flow top-customers {
  message as in
    -> view:customer-totals(operation: "query", where: "total >= 100", sort: "-total", limit: 10) as top
}

flow vip-tier {
  message as in
    -> setheader(name: "tier", language: "simple", value: "${${view:customer-totals:${header.customerId}.total} >= 150 ? 'vip' : 'standard'}") as tier
}
`

func TestDurableViewEndToEndAndRestartIdempotency(t *testing.T) {
	dir := writeFiles(t, map[string]string{"app.dil": ordersAndViewsDIL})
	dataDir := t.TempDir()
	cfg := ChannelConfig{
		Directory: dataDir,
		History:   &HistoryConfig{Record: channels.HistoryRecordAll},
	}

	// Run 1: ingest orders, verify view projection, view:<name> query step,
	// and ${view:...} Simple expression lookup.
	r1 := runtimeNew(t, cfg)
	p := prepare(t, filepath.Join(dir, "app.dil"))
	loaded, err := p.Load(context.Background(), r1, nil, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := loaded.StartViews(context.Background()); err != nil {
		t.Fatalf("StartViews: %v", err)
	}
	flows := map[string]*Flow{}
	for _, f := range loaded.Flows {
		if err := f.Start(); err != nil {
			t.Fatal(err)
		}
		flows[f.ID()] = f
	}

	for _, body := range []string{
		`{"id":"o1","customer":"alice","amount":40}`,
		`{"id":"o2","customer":"alice","amount":60}`,
		`{"id":"o3","customer":"bob","amount":120}`,
		`{"id":"o4","customer":"alice","amount":80}`,
		`{"id":"o5","customer":"alice","amount":-10}`, // filtered by where
	} {
		request(t, flows["orders"], message.New(body))
	}

	waitForView(t, r1, "customer-totals", func(rows []map[string]any) bool {
		if len(rows) != 2 {
			return false
		}
		alice, ok, _ := r1.GetView("customer-totals", "alice")
		return ok && alice["orders"] == int64(3) && alice["total"] == 180.0
	})

	// Query via view:customer-totals action step.
	topOut := request(t, flows["top-customers"], message.New(nil))
	topRows, ok := topOut[Body].([]any)
	if !ok || len(topRows) != 2 {
		t.Fatalf("top-customers body = %#v", topOut[Body])
	}
	if topRows[0].(map[string]any)["key"] != "alice" || topRows[1].(map[string]any)["key"] != "bob" {
		t.Fatalf("unexpected top order: %#v", topRows)
	}

	// Lookup via ${view:...} Simple expression.
	mAlice := message.New(nil)
	mAlice["customerId"] = "alice"
	if out := request(t, flows["vip-tier"], mAlice); out["tier"] != "vip" {
		t.Errorf("alice tier = %v, want vip", out["tier"])
	}
	mBob := message.New(nil)
	mBob["customerId"] = "bob"
	if out := request(t, flows["vip-tier"], mBob); out["tier"] != "standard" {
		t.Errorf("bob tier = %v, want standard", out["tier"])
	}

	// Stop flows & close runtime 1.
	for _, f := range flows {
		f.Stop()
	}
	r1.Close()

	// Run 2: restart on same dataDir, send one more order, verify zero double-counting!
	r2 := runtimeNew(t, cfg)
	loaded2, err := p.Load(context.Background(), r2, nil, nil)
	if err != nil {
		t.Fatalf("Load 2: %v", err)
	}
	if err := loaded2.StartViews(context.Background()); err != nil {
		t.Fatalf("StartViews 2: %v", err)
	}
	flows2 := map[string]*Flow{}
	for _, f := range loaded2.Flows {
		if err := f.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Stop() })
		flows2[f.ID()] = f
	}
	// Immediately after restart, persisted rows are already queryable!
	aliceBefore, found, err := r2.GetView("customer-totals", "alice")
	if err != nil || !found || aliceBefore["orders"] != int64(3) || aliceBefore["total"] != 180.0 {
		t.Fatalf("after restart before new event: alice = (%+v, %v, %v)", aliceBefore, found, err)
	}

	// Send one more order for alice: total must become 200 (4 orders, avg 50) — never double-counted!
	request(t, flows2["orders"], message.New(`{"id":"o6","customer":"alice","amount":20}`))
	waitForView(t, r2, "customer-totals", func(_ []map[string]any) bool {
		a, ok, _ := r2.GetView("customer-totals", "alice")
		return ok && a["orders"] == int64(4)
	})
	aliceAfter, _, _ := r2.GetView("customer-totals", "alice")
	if aliceAfter["total"] != 200.0 || aliceAfter["avgOrder"] != 50.0 || aliceAfter["maxOrder"] != 80.0 || aliceAfter["lastOrder"] != "o6" {
		t.Fatalf("after restart + new event: alice = %+v", aliceAfter)
	}

	// Also verify offline MaterializeViewFromDir matches live view!
	rows, st, err := MaterializeViewFromDir(context.Background(), dataDir, p.Views()[0])
	if err != nil {
		t.Fatalf("MaterializeViewFromDir: %v", err)
	}
	if st.Keys != 2 || len(rows) != 2 || rows[0]["total"] != 200.0 {
		t.Fatalf("offline materialize = (%+v, %+v)", rows, st)
	}
}

func TestLiveInMemoryViewWithoutHistory(t *testing.T) {
	src := `flow orders {
  message as in -> passthrough as charge
}

view live-counts {
  from: "orders/charge"
  start: "latest"
  key: "${header.customerId}"
  fields: {
    orders: { op: "count" }
    total:  { op: "sum", value: "${header.amount}" }
  }
}

flow lookup {
  message as in -> view:live-counts(operation: "get", key: "${header.customerId}") as get
}
`
	dir := writeFiles(t, map[string]string{"live.dil": src})
	p := prepare(t, filepath.Join(dir, "live.dil"))
	r := runtimeNew(t, ChannelConfig{}) // no history, no directory!
	loaded, err := p.Load(context.Background(), r, nil, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := loaded.StartViews(context.Background()); err != nil {
		t.Fatalf("StartViews: %v", err)
	}
	flows := map[string]*Flow{}
	for _, f := range loaded.Flows {
		if err := f.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Stop() })
		flows[f.ID()] = f
	}
	m := message.New(nil)
	m["customerId"] = "alice"
	m["amount"] = 42.5
	request(t, flows["orders"], m)

	// Live tap updates synchronously: immediately visible!
	q := message.New(nil)
	q["customerId"] = "alice"
	out := request(t, flows["lookup"], q)
	row, ok := out[Body].(map[string]any)
	if !ok || row["orders"] != int64(1) || row["total"] != 42.5 {
		t.Fatalf("live lookup = %#v", out[Body])
	}
}

func TestViewStaticDiagnostics(t *testing.T) {
	cases := []struct {
		name     string
		src      string
		history  *HistoryConfig
		wantCode string
		wantHint string
	}{
		{
			name: "view-invalid",
			src: `view bad {
  from: "orders/charge"
  key: "${header.id}"
  fields: { x: { op: "bogus" } }
}
flow orders { message as in -> passthrough as charge }`,
			wantCode: CodeViewInvalid,
		},
		{
			name: "view-unknown-flow",
			src: `view v {
  from: "ordrs/charge"
  start: "latest"
  key: "${header.id}"
  fields: { n: { op: "count" } }
}
flow orders { message as in -> passthrough as charge }`,
			wantCode: CodeViewUnknownFlow,
			wantHint: "orders",
		},
		{
			name: "view-unknown-step",
			src: `view v {
  from: "orders/charg"
  start: "latest"
  key: "${header.id}"
  fields: { n: { op: "count" } }
}
flow orders { message as in -> passthrough as charge }`,
			wantCode: CodeViewUnknownStep,
			wantHint: "charge",
		},
		{
			name: "view-no-history",
			src: `view v {
  from: "orders/charge"
  durable: true
  key: "${header.id}"
  fields: { n: { op: "count" } }
}
flow orders { message as in -> passthrough as charge }`,
			history:  nil,
			wantCode: CodeViewNoHistory,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeFiles(t, map[string]string{"f.dil": tc.src})
			p := prepare(t, filepath.Join(dir, "f.dil"))
			info := p.Info()
			if tc.wantCode == CodeViewNoHistory {
				info.CheckHistory(tc.history)
			}
			var found *Diagnostic
			for i := range info.Diagnostics {
				if info.Diagnostics[i].Code == tc.wantCode {
					found = &info.Diagnostics[i]
					break
				}
			}
			if found == nil {
				t.Fatalf("diagnostics = %+v, want code %s", info.Diagnostics, tc.wantCode)
			}
			if tc.wantHint != "" && !strings.Contains(found.Hint, tc.wantHint) {
				t.Errorf("hint = %q, want containing %q", found.Hint, tc.wantHint)
			}
			if found.Line <= 0 {
				t.Errorf("expected source line > 0 on diagnostic %+v", found)
			}
		})
	}
}
