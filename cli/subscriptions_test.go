package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// subscriptionFiles copies the flows of testdata/reliable/subscriptions to a
// temporary directory, with the subscription of audit.dil changed by edit,
// and returns the paths of orders.dil and audit.dil.
func subscriptionFiles(t *testing.T, edit func(string) string) (orders, audit string) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"orders.dil", "audit.dil"} {
		data, err := os.ReadFile(filepath.Join("..", "testdata", "reliable", "subscriptions", name))
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		if name == "audit.dil" {
			if text = edit(text); text == string(data) {
				t.Fatal("the edit changed nothing")
			}
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "orders.dil"), filepath.Join(dir, "audit.dil")
}

func TestValidateChecksSubscriptions(t *testing.T) {
	misspelt := func(s string) string {
		return strings.Replace(s, "subscribe:orders/enrich", "subscribe:orders/enrihc", 1)
	}
	orders, audit := subscriptionFiles(t, misspelt)
	var out, diagnostic bytes.Buffer

	// A step the flow does not have: an error, at the source, with the step that was meant.
	if code := Run([]string{"validate", orders, audit}, nil, &out, &diagnostic); code != 1 {
		t.Fatalf("code %d: %s%s", code, out.String(), diagnostic.String())
	}
	for _, want := range []string{
		audit + ":16:3: error subscribe-unknown-step: flow audit, step in: subscribe: flow orders has no step enrihc",
		"   hint: did you mean enrich?",
		"subscribe:orders/enrihc(name: \"…\", from: \"…\") as in",
		audit + ": invalid: the static checks found 1 error",
		orders + ": valid",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("validate lacks %q:\n%s", want, out.String())
		}
	}

	// Without the flow it subscribes to: a warning, which only --strict refuses.
	out.Reset()
	if code := Run([]string{"validate", audit}, nil, &out, &diagnostic); code != 0 || !strings.Contains(out.String(), "warning subscribe-unknown-flow: flow audit, step in: subscribe: flow orders is not in this program") {
		t.Errorf("validate of the subscriber alone: code %d\n%s", code, out.String())
	}
	if code := Run([]string{"validate", "--strict", audit}, nil, &out, &diagnostic); code != 1 {
		t.Errorf("validate --strict of the subscriber alone: code %d", code)
	}

	// A flow that subscribes to itself, as JSON.
	orders, audit = subscriptionFiles(t, func(s string) string { return strings.Replace(s, "subscribe:orders/enrich", "subscribe:audit/line", 1) })
	out.Reset()
	if code := Run([]string{"validate", orders, audit, "--output", "json"}, nil, &out, &diagnostic); code != 1 {
		t.Fatalf("code %d: %s", code, out.String())
	}
	var results []struct {
		Path        string
		Valid       bool
		Diagnostics []struct{ Code, Severity, Flow, Step, Message string }
	}
	if err := json.Unmarshal(out.Bytes(), &results); err != nil || len(results) != 2 || results[1].Valid || len(results[1].Diagnostics) != 1 {
		t.Fatalf("json: %v\n%s", err, out.String())
	}
	if d := results[1].Diagnostics[0]; d.Code != "subscribe-invalid" || d.Severity != "error" || d.Flow != "audit" || d.Step != "in" || !strings.Contains(d.Message, "a step of its own") {
		t.Errorf("diagnostic = %+v", d)
	}

	// The codes are explained.
	for _, code := range []string{"subscribe-invalid", "subscribe-unknown-step", "subscribe-unknown-flow", "subscribe-no-history"} {
		out.Reset()
		if c := Run([]string{"explain", code}, nil, &out, &diagnostic); c != 0 || !strings.HasPrefix(out.String(), code+": ") {
			t.Errorf("explain %s: code %d: %s", code, c, out.String())
		}
	}
}

// TestValidateWithAConfigurationChecksTheHistory: only a service
// configuration says whether there is a message history to read.
func TestValidateWithAConfigurationChecksTheHistory(t *testing.T) {
	example := filepath.Join("..", "testdata", "reliable", "subscriptions")
	files := `"files": ["` + filepath.ToSlash(filepath.Join(example, "orders.dil")) + `", "` + filepath.ToSlash(filepath.Join(example, "audit.dil")) + `"]`
	write := func(channels string) string {
		path := filepath.Join(t.TempDir(), "service.json")
		if err := os.WriteFile(path, []byte(`{`+files+`, "channels": `+channels+`}`), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	directory := `"directory": "` + filepath.ToSlash(t.TempDir()) + `"`
	audit := filepath.Join(example, "audit.dil")
	for name, tc := range map[string]struct {
		args []string
		code int
		want string
	}{
		"with a history":    {[]string{"validate", "--config", write(`{` + directory + `, "idempotency": {"audit": {"durable": true}}, "history": {}}`)}, 0, "audit.dil: valid"},
		"without a history": {[]string{"validate", "--config", write(`{` + directory + `, "idempotency": {"audit": {"durable": true}}}`)}, 1, "error subscribe-no-history: flow audit, step in: subscribe: a subscription with a name reads the message history, but the service configuration has no channels.history"},
		"marked":            {[]string{"validate", "--config", write(`{` + directory + `, "history": {"record": "marked"}}`)}, 1, `the history records only marked flows (record: "marked"), and flow orders does not say history: true`},
		// Without a configuration nothing is known of the history: no finding.
		"no configuration": {[]string{"validate", "--file", filepath.Join(example, "orders.dil"), "--file", audit}, 0, "audit.dil: valid"},
	} {
		t.Run(name, func(t *testing.T) {
			var out, diagnostic bytes.Buffer
			if code := Run(tc.args, nil, &out, &diagnostic); code != tc.code || !strings.Contains(out.String(), tc.want) {
				t.Errorf("code %d, want %d and %q:\n%s%s", code, tc.code, tc.want, out.String(), diagnostic.String())
			}
		})
	}
}

func TestDiagramDrawsSubscriptions(t *testing.T) {
	example := filepath.Join("..", "testdata", "reliable", "subscriptions")
	flows := []string{filepath.Join(example, "orders.dil"), filepath.Join(example, "audit.dil"), filepath.Join(example, "charge-alerts.dil"), filepath.Join(example, "customer-totals.dil")}
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{append([]string{"diagram", "--level", "flow"}, flows...), []string{
			`f_orders -.->|"subscribe enrich"| f_audit`, `f_orders -.->|"subscribe charge (failed)"| f_charge_alerts`, `f_orders -.->|"subscribe charge"| f_customer_totals`}},
		{append([]string{"diagram"}, flows...), []string{
			`f1_s_enrich -.->|"subscribe"| f2_s_in`, `f1_s_charge -.->|"subscribe (failed)"| f3_s_in`, `f1_s_charge -.->|"subscribe"| f4_s_in`}},
	} {
		var out, diagnostic bytes.Buffer
		if code := Run(tc.args, nil, &out, &diagnostic); code != 0 {
			t.Fatalf("code %d: %s", code, diagnostic.String())
		}
		for _, want := range tc.want {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%v lacks %q:\n%s", tc.args[:3], want, out.String())
			}
		}
	}
	// One flow alone has nobody to link to.
	var out, diagnostic bytes.Buffer
	if code := Run(append([]string{"diagram", "--flow", "audit"}, flows...), nil, &out, &diagnostic); code != 0 || strings.Contains(out.String(), "-.->|") {
		t.Errorf("one flow: code %d\n%s", code, out.String())
	}
}
