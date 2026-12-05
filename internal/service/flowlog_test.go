package service

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// flowFailure fails its one message at step check, which an error handler
// redelivers once: the engine logs the redelivery to the flow's logger.
const flowFailure = `flow orders {
  timer:t(period: 10, repeatCount: "1") as tick
    -> setbody(expression: "BODY-MARKER-31c") as body
    -> simplevalidator(expression: "${body} == 'never'") as check
    -> passthrough as out

  on error(maximumRedeliveries: 1, redeliveryDelay: 0) as retry { setbody(expression: "handled") as dead }
}
`

// TestFlowLogIsStructured: a record of a flow is one JSON object of the
// service's log with the fields flow, step and level, not text inside msg,
// and holds no message body.
func TestFlowLogIsStructured(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "orders.dil")
	if err := os.WriteFile(path, []byte(flowFailure), 0600); err != nil {
		t.Fatal(err)
	}
	logs := &lockedBuffer{}
	cancel, done := startService(t, New(options(t, "--file", path), logs))
	await(t, func() bool { return strings.Contains(logs.String(), `"msg":"step failed, redelivering"`) })
	cancel()
	if err := finish(t, done); err != nil {
		t.Fatal(err)
	}

	var found bool
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("line %q is not one JSON object: %v", line, err)
		}
		if strings.Contains(line, "BODY-MARKER-31c") {
			t.Errorf("line %q holds the body", line)
		}
		if _, ok := rec["flow_id"]; ok {
			t.Errorf("line %q has flow_id; the field is flow", line)
		}
		if rec["msg"] != "step failed, redelivering" {
			continue
		}
		found = true
		if rec["level"] != "WARN" || rec["flow"] != "orders" || rec["step"] != "check" || rec["error"] == nil || rec["message_id"] == nil || rec["trace_id"] == nil {
			t.Errorf("redelivery record = %v, want WARN with flow orders, step check, error, message_id and trace_id", rec)
		}
	}
	if !found {
		t.Errorf("no redelivery record in:\n%s", logs.String())
	}
}
