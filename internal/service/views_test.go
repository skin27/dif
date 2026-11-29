package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dif/api"
	"dif/internal/channels"
)

func TestServiceViewsMonitorStatusMetricsAndTokenAuth(t *testing.T) {
	dir := t.TempDir()
	dataDir := t.TempDir()
	src := `flow orders(history: true) {
  timer(repeatCount: 2, period: 10) as in
    -> setheader(name: "customerId", language: "constant", value: "alice") as c
    -> setheader(name: "amount", language: "constant", value: "25") as a
    -> passthrough as charge
}

view customer-totals {
  from: "orders/charge"
  durable: true
  key: "${header.customerId}"
  fields: {
    orders: { op: "count" }
    total:  { op: "sum", value: "${header.amount}" }
  }
}
`
	flowPath := filepath.Join(dir, "orders.dil")
	if err := os.WriteFile(flowPath, []byte(src), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(ReplayTokenEnv, "secret-view-token")

	var logs bytes.Buffer
	opts := options(t, "--file", flowPath)
	opts.Channels = &api.ChannelConfig{
		Directory: dataDir,
		History:   &api.HistoryConfig{Record: channels.HistoryRecordAll},
	}
	svc := New(opts, &logs)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- svc.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	// Wait until service is ready and view has projected both timer messages.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("service exited early: %v\nlogs:\n%s", err, logs.String())
		default:
		}
		vs := svc.viewsStatus()
		if len(vs) == 1 && vs[0].Events >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	h := svc.Handler()

	// 1. /status exposes metadata only, never row data.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/status code = %d", rec.Code)
	}
	var st struct {
		Views []api.ViewStatus `json:"views"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode /status: %v", err)
	}
	if len(st.Views) != 1 || st.Views[0].Name != "customer-totals" || st.Views[0].Keys != 1 || st.Views[0].Events != 2 {
		t.Fatalf("/status views = %+v", st.Views)
	}
	if strings.Contains(rec.Body.String(), "alice") {
		t.Errorf("/status leaked row key 'alice': %s", rec.Body.String())
	}

	// 2. /metrics exposes dif_view_keys and dif_view_events_total.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	metrics := rec.Body.String()
	if !strings.Contains(metrics, `dif_view_keys{view="customer-totals"} 1`) || !strings.Contains(metrics, `dif_view_events_total{view="customer-totals"} 2`) {
		t.Errorf("/metrics missing view metrics:\n%s", metrics)
	}

	// 3. /views rejects missing/wrong bearer token.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/views/customer-totals", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /views/customer-totals = %d, want 401", rec.Code)
	}

	// 4. /views with bearer token returns list & queried rows.
	req := httptest.NewRequest(http.MethodGet, "/views/customer-totals?where=total>=50&sort=-total&limit=5", nil)
	req.Header.Set("Authorization", "Bearer secret-view-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/views/customer-totals code = %d: %s", rec.Code, rec.Body.String())
	}
	var qResp struct {
		View string           `json:"view"`
		Rows []map[string]any `json:"rows"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &qResp); err != nil {
		t.Fatalf("decode /views query: %v", err)
	}
	if qResp.View != "customer-totals" || len(qResp.Rows) != 1 || qResp.Rows[0]["key"] != "alice" || qResp.Rows[0]["total"] != float64(50) {
		t.Fatalf("unexpected query response: %+v", qResp)
	}

	// 5. /views/<name>?key=alice single-key lookup.
	req = httptest.NewRequest(http.MethodGet, "/views/customer-totals?key=alice", nil)
	req.Header.Set("Authorization", "Bearer secret-view-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"found":true`) {
		t.Fatalf("/views key lookup = %d: %s", rec.Code, rec.Body.String())
	}
}
