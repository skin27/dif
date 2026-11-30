package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRuntimeLiveAnalyticsAndFilteredCompute(t *testing.T) {
	dir := t.TempDir()
	rt, err := NewRuntime(ChannelConfig{
		Directory: dir,
		History:   &HistoryConfig{IndexKeys: []string{"orderId"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	const dil = `
flow orders {
  message as in
    -> setheader(name: "status", value: "validated") as validate
    -> simplevalidator(expression: "${header.ok} == 'yes'") as check
    -> passthrough as done
}
`
	flowPath := filepath.Join(t.TempDir(), "orders.dil")
	if err := os.WriteFile(flowPath, []byte(dil), 0600); err != nil {
		t.Fatal(err)
	}
	prog, err := rt.LoadProgram(flowPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	flow := prog.Flows[0]
	if err := flow.Start(); err != nil {
		t.Fatal(err)
	}
	defer flow.Stop()

	send := func(orderID, okVal string) {
		m := flow.NewMessage()
		m["orderId"] = orderID
		m["ok"] = okVal
		m[Body] = "payload"
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = flow.Request(ctx, m)
	}
	send("ORD-1", "yes")
	send("ORD-2", "yes")
	send("ORD-3", "no")

	ctx := context.Background()
	rep, err := rt.Analytics(ctx, AnalyticsFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Flows) != 1 || rep.Flows[0].Executions != 3 || rep.Flows[0].Completed != 2 || rep.Flows[0].Failed != 1 {
		t.Fatalf("live analytics flows = %+v, want 3 execs (2 completed, 1 failed)", rep.Flows)
	}
	foundCheck := false
	for _, s := range rep.Steps {
		if s.Flow == "orders" && s.Step == "check" {
			foundCheck = true
			if s.Count != 3 || s.Errors != 1 {
				t.Errorf("check step stats = %+v, want count=3 errors=1", s)
			}
		}
	}
	if !foundCheck {
		t.Fatalf("missing check step in %+v", rep.Steps)
	}

	// Filtered query via ComputeAnalytics path.
	filtered, err := rt.Analytics(ctx, AnalyticsFilter{Flow: "orders"})
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered.Flows) != 1 || filtered.Flows[0].Executions != 3 {
		t.Errorf("filtered analytics = %+v", filtered.Flows)
	}

	// Runtime without history returns ErrHistoryNotFound.
	rtNoHist, err := NewRuntime(ChannelConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer rtNoHist.Close()
	if _, err := rtNoHist.Analytics(ctx, AnalyticsFilter{}); !errors.Is(err, ErrHistoryNotFound) {
		t.Errorf("Analytics without history = %v, want ErrHistoryNotFound", err)
	}
}
