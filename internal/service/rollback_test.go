package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"dif/api"
	"dif/message"
)

func TestServeRollbackAuthAndExecution(t *testing.T) {
	dir := t.TempDir()
	flowPath := filepath.Join(dir, "checkout.dil")
	flowSrc := `store audit { durable: true }

flow checkout(history: true, rollback: "manual") {
  message as in
    -> setheader(name: "resId", language: "simple", value: "RES-55") as reserve
         compensate as undo-reserve {
           store:audit(operation: "put", key: "released", value: "${header.resId}") as rec
             -> log as release-done
         }
    -> simplevalidator(expression: "false") as fail-step
    -> log as done
}
`
	if err := os.WriteFile(flowPath, []byte(flowSrc), 0600); err != nil {
		t.Fatalf("write flow: %v", err)
	}

	// 1. Without DIF_REPLAY_TOKEN, /rollback returns 404.
	svcNoToken := New(Options{}, &bytes.Buffer{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/rollback", bytes.NewBufferString(`{"messageId":"m1"}`))
	svcNoToken.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("without token: status = %d, want 404", rec.Code)
	}

	// 2. With DIF_REPLAY_TOKEN set, /rollback enforces bearer auth and rolls back.
	const token = "secret-rollback-token"
	t.Setenv(ReplayTokenEnv, token)
	o := options(t, "--file", flowPath)
	o.Channels = &api.ChannelConfig{Directory: filepath.Join(dir, "ch2"), History: &api.HistoryConfig{}}
	svc := New(o, &bytes.Buffer{})
	cancel2, done2 := startService(t, svc)
	defer func() {
		cancel2()
		if err := finish(t, done2); err != nil {
			t.Fatal(err)
		}
	}()
	await(t, func() bool {
		_, started, _, flows := svc.snapshot()
		return started && len(flows) == 1
	})

	// Send one failing message.
	runner, err := svc.replayRunner("checkout")
	if err != nil {
		t.Fatalf("replayRunner: %v", err)
	}
	m := message.New("order")
	if _, err := runner.Request(context.Background(), m); err == nil {
		t.Fatalf("expected failure")
	}
	mid := m[message.MessageID].(string)

	// Missing auth -> 401.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/rollback", bytes.NewBufferString(`{"messageId":"`+mid+`"}`))
	svc.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth: status = %d, want 401", rec.Code)
	}

	// Wrong method -> 405.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/rollback", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	svc.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: status = %d, want 405", rec.Code)
	}

	// Valid POST -> 200 with rolled_back outcome.
	body, _ := json.Marshal(api.RollbackRequest{MessageID: mid})
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/rollback", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	svc.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /rollback: status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var report api.RollbackReport
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if len(report.Items) != 1 || report.Items[0].Outcome != api.RollbackCompleted {
		t.Fatalf("unexpected rollback report: %+v", report)
	}
}
