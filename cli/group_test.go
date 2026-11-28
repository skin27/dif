package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"dif/api"
)

func TestParseListAndStats(t *testing.T) {
	state, group, err := parseList([]string{"--group", "orders", "started"})
	if err != nil || state != api.Started || group != "orders" {
		t.Fatalf("parseList = %q %q %v", state, group, err)
	}
	if _, _, err := parseList([]string{"--group"}); err == nil {
		t.Fatal("expected error for missing --group value")
	}
	flow, group, err := parseStats([]string{"--group", "orders"})
	if err != nil || flow != "" || group != "orders" {
		t.Fatalf("parseStats = %q %q %v", flow, group, err)
	}
	if _, _, err := parseStats([]string{"intake", "--group", "orders"}); err == nil {
		t.Fatal("expected error combining flow and --group")
	}
}

func TestGroupCompletion(t *testing.T) {
	got, err := completionSuggestions("group ")
	if err != nil || !reflect.DeepEqual(got, []string{"list", "pause", "resume", "start", "stats", "stop"}) {
		t.Fatalf("group completion = %q, %v", got, err)
	}
	got, err = completionSuggestions("list --")
	if err != nil || !reflect.DeepEqual(got, []string{"--group", "--help"}) {
		t.Fatalf("list -- completion = %q, %v", got, err)
	}
	got, err = completionSuggestions("stats --")
	if err != nil || !reflect.DeepEqual(got, []string{"--group", "--help"}) {
		t.Fatalf("stats -- completion = %q, %v", got, err)
	}
}

func TestGroupShellCommands(t *testing.T) {
	useLogDir(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "orders.dil")
	must(t, os.WriteFile(path, []byte(`integration orders {
  on error(redeliveryDelay: 0) as orders-dlq {
    setbody(expression: "handled-by-group")
  }

  flow intake {
    message as in
      -> simplevalidator(expression: "${body} != 'bad'") as check
      -> flowlink(targetFlowId: "fulfill") as handoff
      -> passthrough as out
  }

  flow fulfill {
    flowlink as in
      -> setbody(language: "simple", expression: "ok:${body}") as done
      -> passthrough as out
  }
}

flow solo {
  message as in -> passthrough as out
}
`), 0o600))

	stdin, w := io.Pipe()
	var stdout, stderr bytes.Buffer
	done := make(chan int)
	go func() { done <- Run(nil, stdin, &stdout, &stderr) }()

	beforeErrs := len(api.ErrorsByGroup("orders", 0))
	fmt.Fprintf(w, "load %s\n", path)
	fmt.Fprint(w, "group list\n")
	fmt.Fprint(w, "group start orders\n")
	fmt.Fprint(w, "list --group orders\n")
	fmt.Fprint(w, "request intake good\n")
	fmt.Fprint(w, "request intake bad\n")

	for deadline := time.Now().Add(10 * time.Second); len(api.ErrorsByGroup("orders", 0)) < beforeErrs+1 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
	}

	fmt.Fprint(w, "group stats\n")
	fmt.Fprint(w, "group stats orders\n")
	fmt.Fprint(w, "stats --group orders\n")
	fmt.Fprint(w, "errors --group orders --last 1 --output json\n")
	fmt.Fprint(w, "group pause orders\n")
	fmt.Fprint(w, "list --group orders paused\n")
	fmt.Fprint(w, "group resume orders\n")
	fmt.Fprint(w, "group stop orders\n")
	fmt.Fprint(w, "group start orders\n")
	fmt.Fprint(w, "group stop orders --force\n")
	fmt.Fprint(w, "group pause ordrs\n")
	fmt.Fprint(w, "help group\n")
	fmt.Fprint(w, "exit\n")
	w.Close()
	if code := <-done; code != 0 {
		t.Fatalf("exit code = %d, stderr = %s\nstdout:\n%s", code, stderr.String(), stdout.String())
	}
	out := stdout.String()

	for _, want := range []string{
		"GROUPS\n\nGROUP",
		"orders",
		"integration orders started (2 flows: fulfill, intake)",
		"ok:good",
		"handled-by-group",
		"DIF GROUP STATISTICS",
		"GROUP: orders",
		"integration orders paused (2 flows: fulfill, intake)",
		"integration orders resumed (2 flows: fulfill, intake)",
		"integration orders stopped (2 flows: fulfill, intake)",
		"integration orders stopped (2 flows: fulfill, intake) (forced)",
		"Error: integration group 'ordrs' not found",
		"Did you mean: orders?",
		"Manages flows grouped by an integration declaration.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout missing %q\nstdout:\n%s", want, out)
		}
	}

	// Verify filtered list only shows group flows (not solo).
	listBlock := block(t, out, "list --group orders")
	if !strings.Contains(listBlock, "intake") || !strings.Contains(listBlock, "fulfill") || strings.Contains(listBlock, "solo") {
		t.Errorf("list --group orders = %q", listBlock)
	}

	// Verify errors --group JSON output carries group="orders".
	var recs []api.ErrorRecord
	if err := json.Unmarshal([]byte(block(t, out, "errors --group orders --last 1 --output json")), &recs); err != nil {
		t.Fatalf("unmarshal errors json: %v", err)
	}
	if len(recs) != 1 || recs[0].Group != "orders" || recs[0].Flow != "intake" || recs[0].Handler != "orders-dlq" {
		t.Errorf("errors json = %+v", recs)
	}
}
