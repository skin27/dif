package service

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"dif/api"
	stepdef "dif/steps/definition"
)

func TestErrorsEndpoint(t *testing.T) {
	dir := t.TempDir()
	source := register(t, stepdef.Source, burstSource(3))
	path := writeFlow(t, dir, "failing.json", "failing", source, nil, []map[string]any{action("simplevalidator", map[string]any{"expression": "${body} == 'never'"})})
	s := New(options(t, "--file", path, "--shutdown-timeout=1s"), io.Discard)
	cancel, done := startService(t, s)
	await(t, func() bool { _, _, _, flows := s.snapshot(); return len(flows) == 1 && flows[0].Failed == 3 })
	await(t, func() bool { return len(s.recordedErrors("", 0)) == 3 })

	get := func(url string) ([]api.ErrorRecord, *httptest.ResponseRecorder) {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest("GET", url, nil))
		var records []api.ErrorRecord
		if w.Code == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &records); err != nil {
				t.Fatalf("%s: %v: %s", url, err, w.Body.String())
			}
		}
		return records, w
	}
	all, w := get("/errors")
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" || len(all) != 3 {
		t.Fatalf("/errors: %d %s", w.Code, w.Body.String())
	}
	for _, r := range all {
		if r.Flow != "failing" || r.Step != "action" || r.Outcome != api.OutcomeFailed || r.Attempts != 1 || r.Handler != "" || r.Class == "" {
			t.Errorf("record %+v", r)
		}
	}
	if last, _ := get("/errors?last=2&flow=failing"); len(last) != 2 || last[1] != all[2] {
		t.Errorf("last 2: %+v", last)
	}
	if other, w := get("/errors?flow=other"); w.Code != http.StatusOK || other == nil || len(other) != 0 || w.Body.String() != "[]\n" {
		t.Errorf("other flow: %s", w.Body.String())
	}
	if _, w := get("/errors?last=0"); w.Code != http.StatusBadRequest {
		t.Errorf("last=0: %d", w.Code)
	}
	cancel()
	if err := finish(t, done); err != nil {
		t.Fatal(err)
	}
}
