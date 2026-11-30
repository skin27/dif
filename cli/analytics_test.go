package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dif/api"
)

func difAnalytics(args ...string) (int, string, string) {
	var out, diagnostic bytes.Buffer
	code := Run(append([]string{"analytics"}, args...), nil, &out, &diagnostic)
	return code, out.String(), diagnostic.String()
}

func TestAnalyticsOfflineAndFilters(t *testing.T) {
	dir, _, _ := recordHistory(t)

	// 1. Default text output includes all four sections and never leaks payload values.
	code, out, diag := difAnalytics("--dir", dir)
	if code != 0 {
		t.Fatalf("dif analytics --dir failed (%d): %s", code, diag)
	}
	for _, want := range []string{"ANALYTICS", "FLOWS", "STEPS", "HOURLY VOLUME", "FIELD MUTATIONS", "orders", "validate", "charge", "status"} {
		if !strings.Contains(out, want) {
			t.Errorf("analytics text output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "secret-token") || strings.Contains(out, "order o-1") {
		t.Errorf("analytics text output leaked message/header values:\n%s", out)
	}

	// 2. JSON output.
	code, out, diag = difAnalytics("--dir", dir, "--output", "json")
	if code != 0 {
		t.Fatalf("dif analytics --output json failed (%d): %s", code, diag)
	}
	var rep api.AnalyticsReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("unmarshal json: %v\n%s", err, out)
	}
	if len(rep.Flows) != 1 || rep.Flows[0].Executions != 2 || rep.Flows[0].Completed != 1 || rep.Flows[0].Failed != 1 {
		t.Errorf("flows = %+v, want 2 execs (1 completed, 1 failed)", rep.Flows)
	}
	if strings.Contains(out, "secret-token") || strings.Contains(out, "order o-1") {
		t.Errorf("analytics json output leaked values:\n%s", out)
	}

	// 3. --by filters to a single breakdown section.
	code, out, diag = difAnalytics("--dir", dir, "--by", "step", "--output", "json")
	if code != 0 {
		t.Fatalf("--by step failed (%d): %s", code, diag)
	}
	var stepRep api.AnalyticsReport
	if err := json.Unmarshal([]byte(out), &stepRep); err != nil {
		t.Fatal(err)
	}
	if len(stepRep.Steps) == 0 || len(stepRep.Flows) != 0 || len(stepRep.Hours) != 0 || len(stepRep.Fields) != 0 {
		t.Errorf("--by step returned %+v", stepRep)
	}

	// 4. --flow filter matching nothing.
	code, out, diag = difAnalytics("--dir", dir, "--flow", "does-not-exist")
	if code != 0 || !strings.Contains(out, "No analytics data found.") {
		t.Errorf("--flow none: code=%d out=%q diag=%q", code, out, diag)
	}

	// 5. --config resolves channels.directory.
	config := filepath.Join(t.TempDir(), "service.json")
	data, _ := json.Marshal(map[string]any{"files": []string{"x.dil"}, "channels": map[string]any{"directory": dir, "history": map[string]any{}}})
	must(t, os.WriteFile(config, data, 0600))
	code, out, diag = difAnalytics("--config", config, "--by", "flow")
	if code != 0 || !strings.Contains(out, "FLOWS") || strings.Contains(out, "STEPS\n") {
		t.Errorf("--config --by flow: code=%d out=%s diag=%s", code, out, diag)
	}
}

func TestAnalyticsRemoteAddress(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/analytics" {
			http.NotFound(w, r)
			return
		}
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.AnalyticsReport{
			GeneratedAt: time.Now().UTC(),
			Transitions: 12,
			Flows: []api.AnalyticsFlowStats{
				{Flow: "orders", Executions: 3, Completed: 2, Failed: 1, ErrorRate: 1.0 / 3.0},
			},
		})
	}))
	defer srv.Close()

	code, out, diag := difAnalytics("--address", srv.URL, "--flow", "orders", "--by", "flow", "--since", "1h")
	if code != 0 {
		t.Fatalf("remote analytics failed (%d): %s", code, diag)
	}
	if !strings.Contains(gotQuery, "flow=orders") || !strings.Contains(gotQuery, "by=flow") || !strings.Contains(gotQuery, "since=") {
		t.Errorf("unexpected query sent to service: %q", gotQuery)
	}
	if !strings.Contains(out, "orders") || !strings.Contains(out, "12 transitions") {
		t.Errorf("unexpected remote output:\n%s", out)
	}
}

func TestAnalyticsErrorsShellAndCompletion(t *testing.T) {
	dir, _, _ := recordHistory(t)
	t.Setenv("DIF_CONFIG", "")
	t.Setenv(replayAddressEnv, "")

	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{nil, 2, "which history?"},
		{[]string{"extra", "--dir", dir}, 2, "unexpected argument"},
		{[]string{"--dir", dir, "--by", "bogus"}, 2, "--by must be flow, step, hour, or field"},
		{[]string{"--dir", dir, "--output", "xml"}, 2, "--output must be text or json"},
		{[]string{"--dir", dir, "--address", "127.0.0.1:9090"}, 2, "--address cannot be combined"},
		{[]string{"--dir", dir, "--since", "yesterday"}, 2, "--since must be"},
		{[]string{"--dir", dir, "--until", "yesterday"}, 2, "--until must be"},
		{[]string{"--dir", t.TempDir()}, 1, "no message history"},
	} {
		code, _, diag := difAnalytics(tc.args...)
		if code != tc.code || !strings.Contains(diag, tc.want) {
			t.Errorf("%v: code=%d diag=%q, want code %d with %q", tc.args, code, diag, tc.code, tc.want)
		}
	}

	useLogDir(t)
	input := strings.Join([]string{
		"help analytics",
		`analytics --dir "` + dir + `" --by flow`,
		"completion analytics --by f",
		"completion analytics --",
		"exit",
		"",
	}, "\n")
	var out, diag bytes.Buffer
	if code := Run(nil, strings.NewReader(input), &out, &diag); code != 0 {
		t.Fatalf("shell code %d: %s", code, diag.String())
	}
	text := out.String()
	for _, want := range []string{
		"Usage:\n  analytics",
		"FLOWS",
		"orders",
		"> completion analytics --by f\n\nfield\nflow",
		"--address",
		"--by",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("shell output missing %q:\n%s", want, text)
		}
	}
}
