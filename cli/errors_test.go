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

func TestParseErrors(t *testing.T) {
	for _, tc := range []struct {
		args         string
		flow, group  string
		last         int
		output, fail string
	}{
		{"", "", "", 0, "text", ""},
		{"orders", "orders", "", 0, "text", ""},
		{"orders --last 2", "orders", "", 2, "text", ""},
		{"--group shop --last 2 --output json orders", "orders", "shop", 2, "json", ""},
		{"--group shop", "", "shop", 0, "text", ""},
		{"--group", "", "", 0, "", "--group needs a value"},
		{"--last", "", "", 0, "", "--last needs a value"},
		{"--last 0", "", "", 0, "", "--last needs a positive number, not '0'"},
		{"--output xml", "", "", 0, "", "--output must be text or json"},
		{"--lines 2", "", "", 0, "", "unknown option '--lines'"},
		{"a b", "", "", 0, "", "unexpected argument 'b'"},
	} {
		flow, group, last, output, err := parseErrors(strings.Fields(tc.args))
		if tc.fail != "" {
			if err == nil || err.Error() != tc.fail {
				t.Errorf("%q: err = %v, want %s", tc.args, err, tc.fail)
			}
			continue
		}
		if err != nil || flow != tc.flow || group != tc.group || last != tc.last || output != tc.output {
			t.Errorf("%q: %q %q %d %q %v", tc.args, flow, group, last, output, err)
		}
	}
}

func TestErrorsText(t *testing.T) {
	at := time.Date(2026, 11, 28, 9, 14, 2, 0, time.Local)
	text := errorsText([]api.ErrorRecord{
		{Time: at, Flow: "orders", Step: "charge", Class: "*net.OpError", Error: "dial tcp: secret.example", Handler: "catch-1", Attempts: 4, Outcome: api.OutcomeHandled, MessageID: "0f3a9c51e2"},
		{Time: at.Add(98 * time.Second), Flow: "orders", Class: "*errors.errorString", Outcome: api.OutcomeFailed},
	}, "")
	want := "TIME       FLOW     STEP     CLASS                 HANDLER   TRIES   OUTCOME   MESSAGE-ID\n" +
		strings.Repeat("─", 89) + "\n" +
		"09:14:02   orders   charge   *net.OpError          catch-1       4   handled   0f3a9c…\n" +
		"09:15:40   orders   -        *errors.errorString   -             -   failed    -\n\n" +
		"2 errors; use --output json for the error text and the full ids"
	if text != want {
		t.Fatalf("text:\n%s\nwant:\n%s", text, want)
	}
	if strings.Contains(text, "secret") {
		t.Fatal("the table shows the error text")
	}
	if errorsText(nil, "orders") != "No errors recorded for flow orders." || errorsText(nil, "") != "No errors recorded." {
		t.Fatal("empty")
	}
}

// TestErrorsCommand runs a flow with a catch in the shell and lists its failures.
func TestErrorsCommand(t *testing.T) {
	useLogDir(t)
	path := filepath.Join(t.TempDir(), "errshell.dil")
	must(t, os.WriteFile(path, []byte(`flow errshell {
  message as in
    -> simplevalidator(expression: "${body} !contains 'decline'") as charge
         catch(maximumRedeliveries: 2, redeliveryDelay: 0) { setbody(expression: "charge failed") }
    -> simplevalidator(expression: "${body} !contains 'poison'") as check
}
`), 0o644))
	// The registry of the default runtime lives as long as the process: a
	// repeated run (-count) finds the records of the runs before it.
	before := len(api.Errors("errshell", 0))
	stdin, w := io.Pipe()
	var stdout, stderr bytes.Buffer
	done := make(chan int)
	go func() { done <- Run(nil, stdin, &stdout, &stderr) }()
	fmt.Fprintf(w, "run %s\nrequest errshell decline\nrequest errshell poison\n", path)
	// The reply comes before the exchange ends; wait until both are recorded.
	for deadline := time.Now().Add(10 * time.Second); len(api.Errors("errshell", 0)) < before+2 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
	}
	fmt.Fprint(w, "errors errshell\nerrors errshell --last 1 --output json\nerrors nope\nerrors --last x\nhelp errors\nexit\n")
	w.Close()
	<-done
	out := stdout.String()

	table := block(t, out, "errors errshell")
	for _, want := range []string{
		"\nTIME       FLOW       STEP     CLASS                 HANDLER   TRIES   OUTCOME   MESSAGE-ID\n",
		"   errshell   charge   *errors.errorString   catch-1       3   handled   ",
		"   errshell   check    *errors.errorString   -             1   failed    ",
		fmt.Sprintf("\n%d errors; use --output json", before+2),
	} {
		if !strings.Contains(table, want) {
			t.Errorf("errors = %q\nwant containing %q", table, want)
		}
	}
	var records []api.ErrorRecord
	if err := json.Unmarshal([]byte(block(t, out, "errors errshell --last 1 --output json")), &records); err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Step != "check" || records[0].Outcome != api.OutcomeFailed || records[0].MessageID == "" || !strings.Contains(records[0].Error, "validation failed") {
		t.Errorf("json: %+v", records)
	}
	if got := block(t, out, "errors nope"); !strings.Contains(got, "Error: flow 'nope' not found") {
		t.Errorf("errors nope = %q", got)
	}
	if got := block(t, out, "errors --last x"); !strings.Contains(got, "Error: --last needs a positive number, not 'x'\n\nUsage:\n  errors [flow] [--group name] [--last n] [--output text|json]") {
		t.Errorf("errors --last x = %q", got)
	}
	if got := block(t, out, "help errors"); !strings.Contains(got, "Lists the last failures") {
		t.Errorf("help errors = %q", got)
	}
}

func TestErrorsCompletion(t *testing.T) {
	got, err := completionSuggestions("errors --")
	if err != nil || !reflect.DeepEqual(got, []string{"--group", "--help", "--last", "--output"}) {
		t.Fatalf("completion = %q, %v", got, err)
	}
	if got, _ := completionSuggestions("err"); !reflect.DeepEqual(got, []string{"errors"}) {
		t.Fatalf("completion = %q", got)
	}
}
