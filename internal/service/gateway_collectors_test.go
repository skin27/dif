package service

import (
	"encoding/json"
	"strings"
	"testing"

	"dif/internal/gateway"
)

func TestGatewayCollectorsShim(t *testing.T) {
	logs := &lockedBuffer{}
	a := startFlowAPI(t, logs, "--max-bytes", "2048")
	body := `[{"id":"orders_log","flowId":"orders","type":"log","stores":[{"type":"elastic","uri":"https://es.example/logs/_doc"}]}]`
	for _, tc := range []struct{ method, path string }{
		{"POST", "/api/integration/collectors/add"},
		{"DELETE", "/api/integration/collectors/remove"},
	} {
		rec := a.do(tc.method, tc.path, body, "Content-Type", "application/json")
		if rec.Code != 200 || rec.Body.String() != collectorsIgnored {
			t.Errorf("%s %s: %d %q", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		rec = a.do(tc.method, tc.path, body, "Content-Type", "application/json", "Accept", "application/json")
		var env gateway.Envelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || rec.Code != 200 || env.Status != 200 ||
			env.Message != collectorsIgnored || env.Path != strings.TrimPrefix(tc.path, "/api") {
			t.Errorf("%s %s as JSON: %d %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		if rec := a.do(tc.method, tc.path, strings.Repeat("x", 4096)); rec.Code != 413 {
			t.Errorf("%s %s over the cap: %d", tc.method, tc.path, rec.Code)
		}
		// Like every route under /api/, a token unless --gateway-public.
		if rec := call(a.h, tc.method, tc.path, body); rec.Code != 401 {
			t.Errorf("%s %s without a token: %d", tc.method, tc.path, rec.Code)
		}
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
	text := logs.String()
	if strings.Count(text, "gateway collectors call ignored") != 4 || !strings.Contains(text, `"action":"remove","user":"admin"`) {
		t.Errorf("logs:\n%s", text)
	}
	if strings.Contains(text, "es.example") || strings.Contains(text, "orders_log") {
		t.Errorf("the body is logged:\n%s", text)
	}
}
