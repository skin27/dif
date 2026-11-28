package service

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dif/api"
	"dif/engine"
	stepdef "dif/steps/definition"
)

func TestMonitorGroupsStatusMetricsAndErrors(t *testing.T) {
	dir := t.TempDir()
	srcOrders := register(t, stepdef.Source, burstSource(2))
	srcBilling := register(t, stepdef.Source, burstSource(1))
	srcSolo := register(t, stepdef.Source, burstSource(1))

	dil := `integration orders {
  flow intake {
    ` + srcOrders + ` as in
      -> simplevalidator(expression: "${body} == 'never'") as check
      -> passthrough as out
  }
}

integration billing {
  flow invoice {
    ` + srcBilling + ` as in
      -> simplevalidator(expression: "${body} == 'never'") as check
      -> passthrough as out
  }
}

flow solo {
  ` + srcSolo + ` as in
    -> passthrough as out
}
`
	path := filepath.Join(dir, "groups.dil")
	if err := os.WriteFile(path, []byte(dil), 0o600); err != nil {
		t.Fatal(err)
	}

	s := New(options(t, "--file", path, "--shutdown-timeout=1s"), io.Discard)
	cancel, done := startService(t, s)
	await(t, func() bool {
		return len(s.recordedErrors("", 0)) == 3
	})
	await(t, func() bool {
		_, _, _, flows := s.snapshot()
		var completed int64
		for _, f := range flows {
			completed += f.Completed
		}
		return completed >= 1
	})

	// 1. /status includes groups rollup sorted by group name (excluding ungrouped "solo").
	wStatus := httptest.NewRecorder()
	s.Handler().ServeHTTP(wStatus, httptest.NewRequest("GET", "/status", nil))
	if wStatus.Code != http.StatusOK {
		t.Fatalf("/status: %d %s", wStatus.Code, wStatus.Body.String())
	}
	var statusBody struct {
		Flows  []engine.FlowStatus  `json:"flows"`
		Groups []engine.GroupStatus `json:"groups"`
	}
	if err := json.Unmarshal(wStatus.Body.Bytes(), &statusBody); err != nil {
		t.Fatal(err)
	}
	if len(statusBody.Groups) != 2 {
		t.Fatalf("groups = %+v, want 2 groups", statusBody.Groups)
	}
	if statusBody.Groups[0].Group != "billing" || statusBody.Groups[0].Flows != 1 || statusBody.Groups[0].Failed != 1 {
		t.Errorf("billing group = %+v", statusBody.Groups[0])
	}
	if statusBody.Groups[1].Group != "orders" || statusBody.Groups[1].Flows != 1 || statusBody.Groups[1].Failed != 2 {
		t.Errorf("orders group = %+v", statusBody.Groups[1])
	}

	// 2. /metrics adds group="..." label only on grouped flows, keeping ungrouped unchanged.
	wMetrics := httptest.NewRecorder()
	s.Handler().ServeHTTP(wMetrics, httptest.NewRequest("GET", "/metrics", nil))
	metrics := wMetrics.Body.String()
	for _, want := range []string{
		`dif_messages_failed_total{flow="intake",group="orders"} 2`,
		`dif_messages_failed_total{flow="invoice",group="billing"} 1`,
		`dif_messages_completed_total{flow="solo"} 1`,
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("/metrics missing %q:\n%s", want, metrics)
		}
	}
	if strings.Contains(metrics, `flow="solo",group=`) {
		t.Errorf("ungrouped flow solo should not have group label:\n%s", metrics)
	}

	// 3. /errors?group= filters accurately.
	getErrors := func(url string) []api.ErrorRecord {
		t.Helper()
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest("GET", url, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", url, w.Code, w.Body.String())
		}
		var recs []api.ErrorRecord
		if err := json.Unmarshal(w.Body.Bytes(), &recs); err != nil {
			t.Fatal(err)
		}
		return recs
	}
	if recs := getErrors("/errors?group=orders"); len(recs) != 2 || recs[0].Group != "orders" {
		t.Errorf("/errors?group=orders = %+v", recs)
	}
	if recs := getErrors("/errors?group=orders&last=1"); len(recs) != 1 || recs[0].Group != "orders" {
		t.Errorf("/errors?group=orders&last=1 = %+v", recs)
	}
	if recs := getErrors("/errors?group=billing"); len(recs) != 1 || recs[0].Flow != "invoice" {
		t.Errorf("/errors?group=billing = %+v", recs)
	}
	if recs := getErrors("/errors?group=orders&flow=invoice"); len(recs) != 0 {
		t.Errorf("/errors?group=orders&flow=invoice = %+v, want empty", recs)
	}
	if recs := getErrors("/errors?group=unknown"); len(recs) != 0 {
		t.Errorf("/errors?group=unknown = %+v, want empty", recs)
	}

	cancel()
	if err := finish(t, done); err != nil {
		t.Fatal(err)
	}
}

func TestMonitorStatusOmitsGroupsWhenUngrouped(t *testing.T) {
	dir := t.TempDir()
	src := register(t, stepdef.Source, burstSource(0))
	path := writeFlow(t, dir, "plain.json", "plain", src, nil, nil)
	s := New(options(t, "--file", path, "--shutdown-timeout=1s"), io.Discard)
	cancel, done := startService(t, s)
	await(t, func() bool { ready, _, _, _ := s.snapshot(); return ready })

	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/status", nil))
	if strings.Contains(w.Body.String(), `"groups"`) {
		t.Errorf("ungrouped /status should omit groups key: %s", w.Body.String())
	}
	cancel()
	if err := finish(t, done); err != nil {
		t.Fatal(err)
	}
}
