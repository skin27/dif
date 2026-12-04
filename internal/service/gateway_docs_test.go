package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The description of the API and its page need no token, every call the
// description has is a route, and the install it gives as its example
// installs.
func TestGatewayOpenAPI(t *testing.T) {
	a := startFlowAPI(t, nil)
	for path, contentType := range map[string]string{"/openapi.json": "application/json", "/docs": "text/html; charset=utf-8"} {
		rec := call(a.h, "GET", path, "")
		if rec.Code != 200 || rec.Header().Get("Content-Type") != contentType {
			t.Fatalf("GET %s without a token: %d as %q", path, rec.Code, rec.Header().Get("Content-Type"))
		}
		if rec := call(a.h, "POST", path, ""); rec.Code != 405 {
			t.Errorf("POST %s: %d", path, rec.Code)
		}
	}
	var doc struct {
		Paths map[string]map[string]json.RawMessage
	}
	if err := json.Unmarshal(call(a.h, "GET", "/openapi.json", "").Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	var mux *http.ServeMux
	a.s.gatewayHandler(func(m *http.ServeMux) { mux = m })
	calls := 0
	for path, operations := range doc.Paths {
		for method := range operations {
			if method == "parameters" {
				continue
			}
			calls++
			pattern := strings.ToUpper(method) + " " + path
			req := httptest.NewRequest(strings.ToUpper(method), strings.ReplaceAll(path, "{flowId}", "x"), nil)
			if _, routed := mux.Handler(req); routed != pattern {
				t.Errorf("%s is described but routed as %q", pattern, routed)
			}
		}
	}
	if calls == 0 {
		t.Error("no calls described")
	}

	var install struct {
		RequestBody struct {
			Content map[string]struct{ Example json.RawMessage }
		}
	}
	if err := json.Unmarshal(doc.Paths["/api/integration/flow/{flowId}/install"]["post"], &install); err != nil {
		t.Fatal(err)
	}
	rec := a.do("POST", flowPath("timer", "install"), string(install.RequestBody.Content["application/json"].Example))
	if r := readReport(t, rec); rec.Code != 200 || r.Flow.Status != "success" || r.Flow.Installed.Success != 4 {
		t.Errorf("install of the example: %d %s", rec.Code, rec.Body.String())
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}
