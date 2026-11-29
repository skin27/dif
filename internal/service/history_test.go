package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"dif/api"
)

// TestHistoryExampleRecordsEveryStep runs testdata/reliable/history-service.json:
// four orders, of which the third fails at "charge". The history holds every
// step of each, the monitor shows the transitions without what they changed,
// and the history is there after the service stopped.
func TestHistoryExampleRecordsEveryStep(t *testing.T) {
	root := filepath.Join("..", "..")
	o, err := ParseOptions([]string{"--config", filepath.Join(root, "testdata", "reliable", "history-service.json")}, func(string) string { return "" }, false)
	if err != nil {
		t.Fatal(err)
	}
	for i, path := range o.Files {
		o.Files[i] = filepath.Join(root, path)
	}
	dir := t.TempDir()
	o.Channels.Directory = dir
	var logs bytes.Buffer
	s := New(o, &logs)
	cancel, done := startService(t, s)
	await(t, func() bool {
		_, _, _, flows := s.snapshot()
		return len(flows) == 1 && flows[0].Completed == 3 && flows[0].Failed == 1
	})

	get := func(path string) (int, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code, rec.Body.String()
	}
	// /history: the transitions, never what they changed.
	code, body := get("/history?flow=history-orders&status=failed")
	var failed []api.HistoryTransition
	if err := json.Unmarshal([]byte(body), &failed); code != http.StatusOK || err != nil || len(failed) != 1 {
		t.Fatalf("/history?status=failed = %d %s (%v)", code, body, err)
	}
	if f := failed[0]; f.Step != "charge" || f.Scheme != "simplevalidator" || f.Error == "" || f.MessageID == "" || f.Changes != nil {
		t.Errorf("failed transition = %+v", f)
	}
	code, body = get("/history?message=" + failed[0].MessageID + "&last=1000")
	var steps []api.HistoryTransition
	if err := json.Unmarshal([]byte(body), &steps); code != http.StatusOK || err != nil {
		t.Fatalf("/history?message = %d %s (%v)", code, body, err)
	}
	var got []string
	for _, tr := range steps {
		got = append(got, strings.TrimSpace(tr.Status+" "+tr.Step))
	}
	if want := "received in, completed key, completed validate, completed enrich, failed charge, exchange.failed charge"; strings.Join(got, ", ") != want {
		t.Errorf("transitions of the failed order = %s; want %s", strings.Join(got, ", "), want)
	}
	if strings.Contains(body, "order 3 for customer") || strings.Contains(body, "validated") || strings.Contains(body, "changes") {
		t.Errorf("/history shows what a message held: %s", body)
	}
	if code, body = get("/history?status=exchange.completed,exchange.failed&since=1h&last=2"); code != http.StatusOK || strings.Count(body, `"status"`) != 2 {
		t.Errorf("/history of the last two exchanges = %d %s", code, body)
	}
	if code, body = get("/history?flow=none"); code != http.StatusOK || strings.TrimSpace(body) != "[]" {
		t.Errorf("/history without matches = %d %q, want an empty list", code, body)
	}
	for _, bad := range []string{"/history?last=0", "/history?last=1001", "/history?last=x", "/history?since=yesterday"} {
		if code, _ := get(bad); code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", bad, code)
		}
	}

	// /analytics: operational summary without message values.
	code, body = get("/analytics")
	var rep api.AnalyticsReport
	if err := json.Unmarshal([]byte(body), &rep); code != http.StatusOK || err != nil {
		t.Fatalf("/analytics = %d %s (%v)", code, body, err)
	}
	if len(rep.Flows) != 1 || rep.Flows[0].Flow != "history-orders" || rep.Flows[0].Executions != 4 || rep.Flows[0].Completed != 3 || rep.Flows[0].Failed != 1 {
		t.Errorf("/analytics flows = %+v", rep.Flows)
	}
	if len(rep.Steps) == 0 || len(rep.Hours) == 0 || len(rep.Fields) == 0 {
		t.Errorf("/analytics missing sections: steps=%d hours=%d fields=%d", len(rep.Steps), len(rep.Hours), len(rep.Fields))
	}
	if strings.Contains(body, "order 3 for customer") || strings.Contains(body, "validated") || strings.Contains(body, "order-3") {
		t.Errorf("/analytics leaked message/header values: %s", body)
	}
	code, body = get("/analytics?flow=history-orders&by=step&since=1h")
	var stepRep api.AnalyticsReport
	if err := json.Unmarshal([]byte(body), &stepRep); code != http.StatusOK || err != nil {
		t.Fatalf("/analytics?by=step = %d %s (%v)", code, body, err)
	}
	if len(stepRep.Steps) == 0 || len(stepRep.Flows) != 0 || len(stepRep.Hours) != 0 || len(stepRep.Fields) != 0 {
		t.Errorf("/analytics?by=step = %+v, want steps only", stepRep)
	}
	for _, bad := range []string{"/analytics?by=invalid", "/analytics?since=yesterday", "/analytics?until=yesterday"} {
		if code, _ := get(bad); code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", bad, code)
		}
	}

	// /status and /metrics.
	_, body = get("/status")
	var status struct {
		History *api.HistoryStatus `json:"history"`
	}
	if err := json.Unmarshal([]byte(body), &status); err != nil || status.History == nil || status.History.Records != 27 || status.History.Segments != 1 || status.History.Failed {
		t.Errorf("/status history = %+v (%v): want the 27 transitions of four orders", status.History, err)
	}
	_, body = get("/metrics")
	for _, want := range []string{"dif_history_bytes ", "dif_history_segments 1\n", "dif_history_records_total 27\n", "dif_history_dropped_total 0\n"} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics lacks %q", want)
		}
	}

	cancel()
	if err := finish(t, done); err != nil {
		t.Fatal(err)
	}

	// After the service stopped: the message as it left a step, from the directory.
	h, err := api.OpenHistory(dir)
	if err != nil {
		t.Fatal(err)
	}
	timeline, err := h.Timeline(context.Background(), api.HistoryFilter{MessageID: failed[0].MessageID, Changes: true})
	if err != nil || len(timeline) != 6 {
		t.Fatalf("timeline = %d transitions, %v", len(timeline), err)
	}
	for _, tr := range timeline {
		if tr.Step != "enrich" || tr.Status != "completed" {
			continue
		}
		st, err := h.Message(tr.ID)
		if err != nil {
			t.Fatal(err)
		}
		if st.Message["body"] != "order 3 for customer order-3" || st.Message["status"] != "validated" || st.Message["orderId"] != "order-3" {
			t.Errorf("the order as it left enrich = %v", st.Message)
		}
	}
}

func TestMonitorWithoutHistory(t *testing.T) {
	s := New(Options{}, &bytes.Buffer{})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/history", nil))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "channels.history") {
		t.Errorf("/history without a history = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/analytics", nil))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "channels.history") {
		t.Errorf("/analytics without a history = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if strings.Contains(rec.Body.String(), "dif_history") {
		t.Error("/metrics has history metrics without a history")
	}
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if strings.Contains(rec.Body.String(), `"history"`) {
		t.Error("/status has a history block without a history")
	}
}
