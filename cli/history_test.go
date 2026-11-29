package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"dif/api"
)

const historyFlows = `
flow orders(version: 7) {
  message as in
    -> setheader(name: "status", value: "validated") as validate
    -> setbody(language: "simple", expression: "order ${body}") as enrich
    -> simplevalidator(expression: "${header.customerId} != 'blocked'") as charge
    -> passthrough as archive
}
`

// recordHistory runs two orders through a runtime with a history, of which
// the second fails at "charge", and returns the channels directory and the
// ids of both messages.
func recordHistory(t *testing.T) (dir, ok, failed string) {
	t.Helper()
	dir = t.TempDir()
	r, err := api.NewRuntime(api.ChannelConfig{Directory: dir, History: &api.HistoryConfig{}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "orders.dil")
	must(t, os.WriteFile(path, []byte(historyFlows), 0600))
	p, err := r.LoadProgram(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	flow := p.Flows[0]
	must(t, flow.Start())
	send := func(customer string) string {
		m := flow.NewMessage()
		m["customerId"], m["Authorization"], m[api.Body] = customer, "Bearer secret-token", "o-1"
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		flow.Request(ctx, m) // the second one fails: that is its outcome
		return m["Message-Id"].(string)
	}
	ok, failed = send("c-123"), send("blocked")
	must(t, flow.Stop())
	must(t, r.Close())
	return dir, ok, failed
}

// difHistory runs dif history with args and returns its exit code and output.
func difHistory(args ...string) (int, string, string) {
	var out, diagnostic bytes.Buffer
	code := Run(append([]string{"history"}, args...), nil, &out, &diagnostic)
	return code, out.String(), diagnostic.String()
}

func TestHistoryTimeline(t *testing.T) {
	dir, ok, failed := recordHistory(t)

	code, out, diagnostic := difHistory(failed, "--dir", dir)
	if code != 0 {
		t.Fatalf("code %d: %s", code, diagnostic)
	}
	clock := regexp.MustCompile(`(?m)^\d\d:\d\d:\d\d\.\d{3}`)
	lines := strings.Split(strings.TrimSpace(clock.ReplaceAllString(out, "TIME")), "\n")
	want := []string{
		"message " + failed + "   flow orders v7   FAILED at charge   " + time.Now().Format("2006-01-02"),
		"TIME   received          in         snapshot (body 3 B, 4 headers)",
		`TIME   completed         validate   set status = "validated"`,
		"TIME   completed         enrich     set body (3 B -> 9 B)",
		"TIME   failed            charge     validation failed: ${header.customerId} != 'blocked'",
		"TIME   exchange.failed   charge     in ",
	}
	if len(lines) != len(want) {
		t.Fatalf("timeline:\n%s", out)
	}
	for i, w := range want {
		if !strings.HasPrefix(lines[i], w) {
			t.Errorf("line %d = %q, want it to start with %q", i+1, lines[i], w)
		}
	}
	if strings.Contains(out, "metadata.") || strings.Contains(out, "secret-token") {
		t.Errorf("the timeline shows metadata or a credential:\n%s", out)
	}

	// --all: what the steps did to the metadata too.
	_, out, _ = difHistory(ok, "--dir", dir, "--all")
	for _, want := range []string{`append metadata.trail += " action:validate"`, `set metadata.step = "enrich"`, "COMPLETED", "exchange.completed"} {
		if !strings.Contains(out, want) {
			t.Errorf("--all lacks %q:\n%s", want, out)
		}
	}

	// JSON: the transitions with their changes and the ids of their states.
	code, out, diagnostic = difHistory(failed, "--dir", dir, "--output", "json")
	var list []api.HistoryTransition
	if err := json.Unmarshal([]byte(out), &list); code != 0 || err != nil || len(list) != 5 {
		t.Fatalf("json timeline: code %d, %v, %s%s", code, err, out, diagnostic)
	}
	if list[1].Step != "validate" || list[1].Parent != list[0].ID || len(list[1].Changes) == 0 || list[4].Status != "exchange.failed" {
		t.Errorf("json timeline = %+v", list)
	}

	// The message as it was in a state, and as it left a step.
	code, out, _ = difHistory("--state", list[2].ID, "--dir", dir)
	for _, want := range []string{"state " + list[2].ID + "   flow orders v7   completed enrich", "message " + failed, "HEADERS", `  status           "validated"`, `  Authorization    ***`, "BODY\norder o-1\n"} {
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("--state lacks %q (code %d):\n%s", want, code, out)
		}
	}
	if strings.Contains(out, "METADATA") || strings.Contains(out, "secret-token") {
		t.Errorf("--state shows metadata or a credential without being asked:\n%s", out)
	}
	_, atOut, _ := difHistory(failed, "--at", "enrich", "--dir", dir)
	if atOut != out {
		t.Errorf("--at enrich differs from the state enrich made:\n%s\n%s", atOut, out)
	}
	code, out, _ = difHistory(failed, "--at", "validate", "--dir", dir, "--output", "json", "--all")
	var st struct {
		State   string         `json:"state"`
		Message map[string]any `json:"message"`
	}
	if err := json.Unmarshal([]byte(out), &st); code != 0 || err != nil || st.State != list[1].ID || st.Message["body"] != "o-1" || st.Message["status"] != "validated" || st.Message["metadata.state"] != list[1].ID {
		t.Errorf("--at validate as json: code %d, %v, %s", code, err, out)
	}
	if _, out, _ = difHistory("--state", list[1].ID, "--dir", dir, "--all"); !strings.Contains(out, "METADATA") || !strings.Contains(out, "metadata.trail") {
		t.Errorf("--state --all lacks the metadata:\n%s", out)
	}

	// A step the message did not leave.
	code, _, diagnostic = difHistory(failed, "--at", "charge", "--dir", dir)
	if code != 1 || !strings.Contains(diagnostic, `did not leave step "charge" (it failed there: --state `+list[3].ID) {
		t.Errorf("--at a failed step: code %d, %s", code, diagnostic)
	}
	code, _, diagnostic = difHistory(ok, "--at", "nowhere", "--dir", dir)
	if code != 1 || !strings.Contains(diagnostic, `did not leave step "nowhere"`) {
		t.Errorf("--at an unknown step: code %d, %s", code, diagnostic)
	}
}

func TestHistorySearch(t *testing.T) {
	dir, ok, failed := recordHistory(t)

	// Without filters: the exchanges.
	code, out, diagnostic := difHistory("--dir", dir)
	if code != 0 || !strings.Contains(out, "TIME") || !strings.Contains(out, ok+"   orders            exchange.completed") ||
		!strings.Contains(out, failed+"   orders   charge   exchange.failed      validation failed") || !strings.Contains(out, "2 transitions.") {
		t.Fatalf("code %d:\n%s%s", code, out, diagnostic)
	}
	tests := []struct {
		args  []string
		rows  int
		wants []string
	}{
		{[]string{"--status", "failed"}, 1, []string{failed + "   orders   charge   failed"}},
		{[]string{"--flow", "orders", "--status", "failed", "--since", "24h"}, 1, []string{failed}},
		{[]string{"--status", "failed,caught"}, 1, []string{failed}},
		{[]string{"--step", "enrich"}, 2, []string{ok, failed}},
		{[]string{"--step", "enrich", "--last", "1"}, 1, []string{failed}},
		{[]string{"--where", "customerId=c-123"}, 1, []string{ok, "received"}},
		{[]string{"--where", "status=validated", "--flow", "orders"}, 2, []string{"validate"}},
		{[]string{"--correlation", ok, "--step", "archive"}, 1, []string{ok + "   orders   archive   completed"}},
		{[]string{"--flow", "none"}, 0, []string{"No transitions found."}},
		{[]string{"--since", time.Now().Add(time.Hour).Format(time.RFC3339)}, 0, []string{"No transitions found."}},
	}
	for _, tt := range tests {
		code, out, diagnostic := difHistory(append([]string{"--dir", dir}, tt.args...)...)
		rows := strings.Count(out, "   orders   ")
		if code != 0 || rows != tt.rows {
			t.Errorf("%v: code %d, %d rows, want %d:\n%s%s", tt.args, code, rows, tt.rows, out, diagnostic)
		}
		for _, w := range tt.wants {
			if !strings.Contains(out, w) {
				t.Errorf("%v lacks %q:\n%s", tt.args, w, out)
			}
		}
	}
	code, out, _ = difHistory("--dir", dir, "--status", "failed", "--output", "json")
	var list []api.HistoryTransition
	if err := json.Unmarshal([]byte(out), &list); code != 0 || err != nil || len(list) != 1 || list[0].MessageID != failed || list[0].Changes != nil {
		t.Errorf("json search: code %d, %v, %s", code, err, out)
	}
	if _, out, _ = difHistory("--dir", dir, "--flow", "none", "--output", "json"); strings.TrimSpace(out) != "[]" {
		t.Errorf("json search without matches = %q, want an empty list", out)
	}
}

func TestHistoryDirectoryAndErrors(t *testing.T) {
	dir, ok, _ := recordHistory(t)
	t.Setenv("DIF_CONFIG", "")

	// The directory comes from --dir, --config or DIF_CONFIG.
	config := filepath.Join(t.TempDir(), "service.json")
	data, _ := json.Marshal(map[string]any{"files": []string{"x.dil"}, "unknown": true, "channels": map[string]any{"directory": dir, "history": map[string]any{}}})
	must(t, os.WriteFile(config, data, 0600))
	if code, out, diagnostic := difHistory(ok, "--config", config); code != 0 || !strings.Contains(out, "COMPLETED") {
		t.Errorf("--config: code %d, %s%s", code, out, diagnostic)
	}
	t.Setenv("DIF_CONFIG", config)
	if code, out, diagnostic := difHistory(ok); code != 0 || !strings.Contains(out, "COMPLETED") {
		t.Errorf("DIF_CONFIG: code %d, %s%s", code, out, diagnostic)
	}
	t.Setenv("DIF_CONFIG", "")

	empty := t.TempDir()
	noDirectory := filepath.Join(t.TempDir(), "service.json")
	must(t, os.WriteFile(noDirectory, []byte(`{"files": ["x.dil"]}`), 0600))
	for _, tt := range []struct {
		args []string
		code int
		want string
	}{
		{nil, 2, "which history?"},
		{[]string{"--dir", dir, "--config", config}, 2, "not both"},
		{[]string{"--config", noDirectory}, 2, "no channels.directory"},
		{[]string{"--config", filepath.Join(empty, "missing.json")}, 2, "read service configuration"},
		{[]string{"--dir", empty}, 1, "no message history in " + empty},
		{[]string{"nobody", "--dir", dir}, 1, "no history of message nobody"},
		{[]string{"--state", "1.999999.0", "--dir", dir}, 1, "state 1.999999.0 is not in the history"},
		{[]string{"--state", "x", "--dir", dir}, 1, "is not in the history"},
		{[]string{"--state", "1.14.0", "--at", "enrich", "--dir", dir}, 2, "--state names a state by itself"},
		{[]string{"--at", "enrich", "--dir", dir}, 2, "--at needs a message id"},
		{[]string{"a", "b", "--dir", dir}, 2, "at most one message id"},
		{[]string{"--since", "yesterday", "--dir", dir}, 2, "--since must be"},
		{[]string{"--where", "novalue", "--dir", dir}, 2, "must be key=value"},
		{[]string{"--output", "xml", "--dir", dir}, 2, "--output must be text or json"},
		{[]string{"--last", "-1", "--dir", dir}, 2, "--last must be"},
		{[]string{"--dir"}, 2, "--dir needs a value"},
	} {
		code, out, diagnostic := difHistory(tt.args...)
		if code != tt.code || !strings.Contains(diagnostic, tt.want) || out != "" {
			t.Errorf("%v: code %d, want %d with %q:\n%s%s", tt.args, code, tt.code, tt.want, out, diagnostic)
		}
	}
	if code, out, _ := difHistory("--help"); code != 0 || !strings.Contains(out, "Usage:\n  history [message-id]") || !strings.Contains(out, "--where key=value") {
		t.Errorf("--help: code %d, %s", code, out)
	}
}

func TestHistoryInTheShell(t *testing.T) {
	useLogDir(t)
	dir, ok, _ := recordHistory(t)
	input := strings.Join([]string{"help", "help history", `history --dir "` + dir + `" --status failed`, "history " + ok + ` --dir "` + dir + `"`, "history", "completion history --st", "completion history --status exchange.f", "exit", ""}, "\n")
	var out, diagnostic bytes.Buffer
	if code := Run(nil, strings.NewReader(input), &out, &diagnostic); code != 0 {
		t.Fatalf("code %d: %s", code, diagnostic.String())
	}
	text := out.String()
	for _, want := range []string{
		"history [message-id]", "Show the recorded history of messages", // the overview
		"> help history\n\nUsage:\n  history [message-id]", "in-memory channels and are not recorded",
		"   orders   charge   failed", "1 transition.",
		"message " + ok + "   flow orders v7   COMPLETED",
		"which history? give --dir",
		"> completion history --st\n\n--state\n--status\n--step",
		"> completion history --status exchange.f\n\nexchange.failed",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the shell transcript lacks %q:\n%s", want, text)
		}
	}
	var help, startup bytes.Buffer
	if code := Run([]string{"help"}, nil, &startup, &help); code != 0 || !strings.Contains(startup.String(), "dif history [MESSAGE-ID]") {
		t.Errorf("startup help lacks history: %s", startup.String())
	}
}

func TestHistorySizes(t *testing.T) {
	for n, want := range map[int64]string{-1: "size unknown", 0: "0 B", 9999: "9999 B", 10000: "9.8 KiB", 10 << 20: "10.0 MiB"} {
		if got := sizeText(n); got != want {
			t.Errorf("sizeText(%d) = %q, want %q", n, got, want)
		}
	}
	for d, want := range map[time.Duration]string{0: "under 1ms", 400 * time.Microsecond: "under 1ms", 1500 * time.Microsecond: "2ms", 1234 * time.Millisecond: "1.234s"} {
		if got := durationText(d); got != want {
			t.Errorf("durationText(%v) = %q, want %q", d, got, want)
		}
	}
}
