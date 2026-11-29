package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dif/api"
	"dif/internal/history"
)

func TestParseRollbackAndCompletion(t *testing.T) {
	getenv := func(k string) string {
		if k == replayAddressEnv {
			return "127.0.0.1:9090"
		}
		return ""
	}
	cmd, help, err := parseRollback([]string{"rollback", "msg-123", "--to", "reserve", "--dry-run", "--force", "--timeout", "15s", "--output", "json"}, getenv, io.Discard)
	if err != nil || help {
		t.Fatalf("parseRollback: help=%v err=%v", help, err)
	}
	if cmd.address != "127.0.0.1:9090" || cmd.output != "json" {
		t.Fatalf("cmd=%+v", cmd)
	}
	if cmd.request.MessageID != "msg-123" || cmd.request.To != "reserve" || !cmd.request.DryRun || !cmd.request.Force || cmd.request.TimeoutMS != 15000 {
		t.Fatalf("request=%+v", cmd.request)
	}

	// Missing message id without --flow + --incomplete fails.
	if _, _, err := parseRollback([]string{"rollback", "--address", "127.0.0.1:9090"}, func(string) string { return "" }, io.Discard); err == nil {
		t.Fatalf("expected error without message id")
	}

	// Help flag.
	var out, diag bytes.Buffer
	if code := Run([]string{"rollback", "--help"}, nil, &out, &diag); code != 0 || !strings.Contains(out.String(), "Usage:\n  rollback ") {
		t.Fatalf("rollback --help failed: code=%d out=%s err=%s", code, out.String(), diag.String())
	}

	// Completion suggestions.
	sug, err := completionSuggestions("rollback --")
	if err != nil {
		t.Fatalf("completionSuggestions: %v", err)
	}
	joined := strings.Join(sug, " ")
	for _, flag := range []string{"--to", "--dry-run", "--force", "--incomplete", "--address"} {
		if !strings.Contains(joined, flag) {
			t.Errorf("completion missing %s: %v", flag, sug)
		}
	}
}

func TestRunRollbackAgainstHTTPServer(t *testing.T) {
	const wantToken = "rb-secret"
	var gotReq api.RollbackRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rollback" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+wantToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		gotReq = api.RollbackRequest{}
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rep := api.RollbackReport{
			DryRun: gotReq.DryRun,
			Items: []api.RollbackItem{{
				MessageID: gotReq.MessageID,
				Flow:      "checkout",
				Steps:     []string{"charge", "reserve"},
				Outcome:   api.RollbackCompleted,
				NewState:  "1.9a.0",
			}},
		}
		if gotReq.DryRun {
			rep.Items[0].Outcome = ""
		}
		json.NewEncoder(w).Encode(rep)
	}))
	defer srv.Close()

	// Dry run text output.
	var out, stderr bytes.Buffer
	code := runRollback(
		[]string{"rollback", "m-42", "--dry-run", "--address", srv.URL},
		func(string) string { return "" },
		func() (string, error) { return wantToken, nil },
		&out, &stderr,
	)
	if code != 0 {
		t.Fatalf("dry run code=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(out.String(), "charge -> reserve") || !strings.Contains(out.String(), "would be rolled back (dry run)") {
		t.Fatalf("unexpected dry run output:\n%s", out.String())
	}

	// Real run JSON output.
	out.Reset()
	stderr.Reset()
	code = runRollback(
		[]string{"rollback", "m-42", "--to", "reserve", "--output", "json", "--address", srv.URL},
		func(string) string { return "" },
		func() (string, error) { return wantToken, nil },
		&out, &stderr,
	)
	if code != 0 {
		t.Fatalf("json run code=%d stderr=%s", code, stderr.String())
	}
	var decoded api.RollbackReport
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal json output: %v\n%s", err, out.String())
	}
	if len(decoded.Items) != 1 || decoded.Items[0].Outcome != api.RollbackCompleted || gotReq.To != "reserve" {
		t.Fatalf("unexpected decoded report: %+v req=%+v", decoded, gotReq)
	}

	// Missing token -> exit 2.
	out.Reset()
	stderr.Reset()
	code = runRollback(
		[]string{"rollback", "m-42", "--address", srv.URL},
		func(string) string { return "" },
		func() (string, error) { return "", nil },
		&out, &stderr,
	)
	if code != 2 || !strings.Contains(stderr.String(), replayTokenEnv) {
		t.Fatalf("expected exit 2 mentioning %s, got code=%d stderr=%s", replayTokenEnv, code, stderr.String())
	}
}

func TestHistoryTimelineFormatsRollbackStatuses(t *testing.T) {
	now := time.Date(2026, 11, 29, 10, 4, 1, 0, time.UTC)
	list := []api.HistoryTransition{
		{ID: "1.1.0", Exec: "1.1.0", MessageID: "m-1", Flow: "checkout", Step: "in", Status: history.StatusReceived, Time: now, Snapshot: true},
		{ID: "1.2.1", Exec: "1.1.0", Parent: "1.1.0", MessageID: "m-1", Flow: "checkout", Step: "charge", Status: history.StatusCompleted, Time: now.Add(time.Millisecond)},
		{ID: "1.3.2", Exec: "1.1.0", Parent: "1.2.1", MessageID: "m-1", Flow: "checkout", Step: "ship", Status: history.StatusFailed, Error: "carrier down", Time: now.Add(2 * time.Millisecond)},
		{ID: "1.4.0", Exec: "1.1.0", Parent: "1.3.2", Joins: []string{"1.2.1"}, MessageID: "m-1", Flow: "checkout", Step: "charge", Handler: "undo-charge", Note: "undo-charge", Status: history.StatusCompensating, Time: now.Add(3 * time.Millisecond), Snapshot: true},
		{ID: "1.5.1", Exec: "1.1.0", Parent: "1.4.0", Joins: []string{"1.2.1"}, MessageID: "m-1", Flow: "checkout", Step: "charge", Handler: "undo-charge", Status: history.StatusCompensated, Duration: 25 * time.Millisecond, Time: now.Add(4 * time.Millisecond)},
		{ID: "1.6.2", Exec: "1.1.0", Parent: "1.5.1", MessageID: "m-1", Flow: "checkout", Step: "ship", Note: "1 step compensated", Status: history.StatusExchangeRolledBack, Duration: 30 * time.Millisecond, Time: now.Add(5 * time.Millisecond)},
	}
	var out, stderr bytes.Buffer
	v := historyView{out: &out}
	if code := v.timeline("m-1", list, &stderr); code != 0 {
		t.Fatalf("timeline exit=%d stderr=%s", code, stderr.String())
	}
	text := out.String()
	for _, want := range []string{"ROLLED BACK (failed at ship)", "compensating", "from state 1.2.1", "compensated", "exchange.rolled_back", "1 step compensated"} {
		if !strings.Contains(text, want) {
			t.Errorf("timeline missing %q:\n%s", want, text)
		}
	}
}
