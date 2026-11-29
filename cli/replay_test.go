package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"dif/api"
	"dif/engine"
)

func TestParseReplay(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	body, empty := "new body", ""
	env := map[string]string{replayAddressEnv: "monitor:8080"}
	tests := []struct {
		name    string
		args    string
		noEnv   bool
		want    api.ReplayRequest
		address string
		output  string
		err     string
	}{
		{name: "one message", args: "3f9a1c",
			want: api.ReplayRequest{MessageID: "3f9a1c"}},
		{name: "one message, from a step, changed", args: "3f9a1c --flow orders --from enrich --after --set region=EU --set note=a=b --unset draft --unset old --body 'new body' --force --timeout 2m --address localhost:9",
			want:    api.ReplayRequest{MessageID: "3f9a1c", Flow: "orders", From: "enrich", After: true, Set: map[string]string{"region": "EU", "note": "a=b"}, Unset: []string{"draft", "old"}, Body: &body, Force: true, TimeoutMS: 120000},
			address: "localhost:9"},
		{name: "an empty body is a body", args: "3f9a1c --body=",
			want: api.ReplayRequest{MessageID: "3f9a1c", Body: &empty}},
		{name: "a header set to nothing", args: "3f9a1c --set region=",
			want: api.ReplayRequest{MessageID: "3f9a1c", Set: map[string]string{"region": ""}}},
		{name: "a state", args: "--state 1.24f9.4 --dry-run --output json",
			want: api.ReplayRequest{State: "1.24f9.4", DryRun: true}, output: "json"},
		{name: "a set", args: "--flow orders --status failed --step charge --since 15m --until 2026-11-29T11:59:00Z --limit 40 --dry-run",
			want: api.ReplayRequest{Flow: "orders", Status: "failed", Step: "charge", Limit: 40, DryRun: true,
				Since: now.Add(-15 * time.Minute), Until: time.Date(2026, 11, 29, 11, 59, 0, 0, time.UTC)}},
		{name: "the interrupted ones", args: "--incomplete --flow=orders",
			want: api.ReplayRequest{Flow: "orders", Incomplete: true}},
		{name: "options before the message id", args: "--flow orders 77be02",
			want: api.ReplayRequest{MessageID: "77be02", Flow: "orders"}},

		{name: "nothing to replay", args: "--dry-run", err: "what is to be replayed?"},
		{name: "two message ids", args: "a b", err: "at most one message id"},
		{name: "no address", args: "3f9a1c", noEnv: true, err: "which service? give --address"},
		{name: "a set without =", args: "3f9a1c --set region", err: `"region" must be key=value`},
		{name: "a set without a key", args: "3f9a1c --set =EU", err: `"=EU" must be key=value`},
		{name: "a wrong output", args: "3f9a1c --output yaml", err: "--output must be text or json"},
		{name: "a wrong since", args: "--flow orders --status failed --since yesterday", err: "--since must be a duration"},
		{name: "a wrong until", args: "--flow orders --status failed --until soon", err: "--until must be a duration"},
		{name: "a wrong timeout", args: "3f9a1c --timeout forever", err: "--timeout must be a duration"},
		{name: "a timeout that is too long", args: "3f9a1c --timeout 11m", err: "--timeout must be a duration"},
		{name: "a wrong limit", args: "--flow orders --status failed --limit many", err: "invalid value"},
		{name: "an unknown option", args: "3f9a1c --token s3cret", err: "flag provided but not defined: -token"},
		{name: "an option without its value", args: "3f9a1c --flow", err: "--flow needs a value"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args, err := utilityArguments(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			getenv := func(k string) string { return env[k] }
			if tc.noEnv {
				getenv = func(string) string { return "" }
			}
			cmd, help, err := parseReplay(append([]string{"replay"}, args...), getenv, now, io.Discard)
			if tc.err != "" {
				var ue usageError
				if err == nil || !strings.Contains(err.Error(), tc.err) || !asUsage(err, &ue) {
					t.Fatalf("err = %v, want a usage error with %q", err, tc.err)
				}
				return
			}
			if err != nil || help {
				t.Fatalf("err %v, help %t", err, help)
			}
			if !reflect.DeepEqual(cmd.request, tc.want) {
				t.Errorf("request = %+v\nwant      %+v", cmd.request, tc.want)
			}
			if want := firstOf(tc.address, "monitor:8080"); cmd.address != want {
				t.Errorf("address = %q, want %q", cmd.address, want)
			}
			if want := firstOf(tc.output, "text"); cmd.output != want {
				t.Errorf("output = %q, want %q", cmd.output, want)
			}
		})
	}
	for address, want := range map[string]string{
		"localhost:8080":          "http://localhost:8080/replay",
		":8080":                   "http://localhost:8080/replay",
		"http://10.0.0.5:8080/":   "http://10.0.0.5:8080/replay",
		"https://dif.example/mon": "https://dif.example/mon/replay",
	} {
		if got := replayURL(address); got != want {
			t.Errorf("replayURL(%q) = %q, want %q", address, got, want)
		}
	}
}

func asUsage(err error, target *usageError) bool {
	ue, ok := err.(usageError)
	if ok {
		*target = ue
	}
	return ok
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// replayServer is a service that takes replays with the token "s3cret" and
// answers every request with report; it keeps the requests it got.
type replayServer struct {
	*httptest.Server
	report   api.ReplayReport
	requests []api.ReplayRequest
	status   int    // answer with this status instead, and text
	text     string // the body of that answer
}

func newReplayServer(t *testing.T) *replayServer {
	s := &replayServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path != "/replay":
			http.NotFound(w, r)
		case r.Method != http.MethodPost:
			http.Error(w, "replay takes a POST", http.StatusMethodNotAllowed)
		case r.Header.Get("Authorization") != "Bearer s3cret":
			http.Error(w, "a replay needs the replay token", http.StatusUnauthorized)
		case s.status != 0:
			http.Error(w, s.text, s.status)
		default:
			var req api.ReplayRequest
			dec := json.NewDecoder(r.Body)
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			s.requests = append(s.requests, req)
			report := s.report
			report.DryRun = req.DryRun
			json.NewEncoder(w).Encode(report)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// difReplay runs dif replay against s with the token "s3cret" in the
// environment (or the one given), and returns its exit code and output.
func difReplay(s *replayServer, token string, args ...string) (int, string, string) {
	var out, diagnostic bytes.Buffer
	getenv := func(k string) string {
		if k == replayAddressEnv && s != nil {
			return strings.TrimPrefix(s.URL, "http://")
		}
		return ""
	}
	code := runReplay(append([]string{"replay"}, args...), getenv, func() (string, error) { return token, nil }, &out, &diagnostic)
	return code, out.String(), diagnostic.String()
}

func TestReplayCommand(t *testing.T) {
	s := newReplayServer(t)
	at := time.Date(2026, 11, 29, 10, 41, 7, 0, time.Local)
	s.report = api.ReplayReport{Items: []api.ReplayItem{
		{MessageID: "3f9a1c", Flow: "orders", FailedAt: "charge", Step: "charge", State: "1.24f9.4", Time: at, Warnings: []string{"flow version 6 -> 7"}},
		{MessageID: "77be02", Flow: "orders", FailedAt: "charge", Step: "enrich", After: true, State: "1.2a10.2", Time: at.Add(2 * time.Second)},
		{MessageID: "90c1d4", Flow: "orders", FailedAt: "charge", Time: at.Add(3 * time.Second), Skipped: "queue orders still holds it and delivers it again"},
		{MessageID: "a41b77", Flow: "orders", FailedAt: "charge", Step: "charge", State: "1.3000.1", Time: at.Add(4 * time.Second), Error: "state 1.3000.1 lacks values the history did not store (body): the message cannot be put together"},
	}, More: true}

	// A dry run: every message, and where it would enter.
	code, out, diagnostic := difReplay(s, "s3cret", "--flow", "orders", "--status", "failed", "--step", "charge", "--dry-run")
	want := strings.Join([]string{
		"MESSAGE-ID   FAILED-AT   TIME                  ENTERS         NOTE",
		"──────────",
		"3f9a1c       charge      2026-11-29 10:41:07   at charge      flow version 6 -> 7",
		"77be02       charge      2026-11-29 10:41:09   after enrich",
		"90c1d4       charge      2026-11-29 10:41:10                  skipped: queue orders still holds it and delivers it again",
		"a41b77       charge      2026-11-29 10:41:11   at charge      refused: state 1.3000.1 lacks values the history did not store (body): the message cannot be put together",
		"2 messages would be replayed (dry run); 1 skipped, 1 cannot be replayed",
		"More messages match than the limit (--limit): these are the first.",
	}, "\n")
	if code != 1 || diagnostic != "" || !sameLines(out, want) {
		t.Errorf("dry run: code %d, stderr %q\n%s\nwant\n%s", code, diagnostic, out, want)
	}
	if len(s.requests) != 1 || !reflect.DeepEqual(s.requests[0], api.ReplayRequest{Flow: "orders", Status: "failed", Step: "charge", DryRun: true}) {
		t.Errorf("the service got %+v", s.requests)
	}

	// For real: the messages that did not complete, and the count.
	s.report = api.ReplayReport{Items: []api.ReplayItem{
		{MessageID: "3f9a1c", Flow: "orders", FailedAt: "charge", Step: "charge", Outcome: api.ReplayCompleted, Steps: 2},
		{MessageID: "77be02", Flow: "orders", FailedAt: "charge", Step: "charge", Outcome: api.ReplayFailed, Error: "step charge: card declined\nmore", Warnings: []string{"flow version 6 -> 7"}},
		{MessageID: "5d0e11", Flow: "orders", FailedAt: "charge", Step: "charge", Outcome: api.ReplayCompleted},
		{MessageID: "c2aa90", Flow: "orders", FailedAt: "charge", Step: "charge", Outcome: api.ReplayHandled, Error: "step charge: card expired"},
		{MessageID: "e81f03", Flow: "orders", FailedAt: "charge", Step: "charge", Outcome: api.ReplayPending},
	}}
	code, out, _ = difReplay(s, "s3cret", "--flow", "orders", "--status", "failed", "--set", "approved=yes")
	want = strings.Join([]string{
		"MESSAGE-ID   FAILED-AT   ENTERS      OUTCOME   NOTE",
		"──────────",
		"77be02       charge      at charge   failed    step charge: card declined; flow version 6 -> 7",
		"c2aa90       charge      at charge   handled   step charge: card expired",
		"e81f03       charge      at charge   pending",
		"5 replayed: 2 completed, 1 handled, 1 failed, 1 pending",
		"A pending replay goes on in the service: dif history <message-id> shows how it ends.",
	}, "\n")
	if code != 1 || !sameLines(out, want) {
		t.Errorf("replay: code %d\n%s\nwant\n%s", code, out, want)
	}
	if got := s.requests[len(s.requests)-1]; got.DryRun || got.Set["approved"] != "yes" {
		t.Errorf("the service got %+v", got)
	}

	// All completed: one line, and exit code 0.
	s.report = api.ReplayReport{Items: []api.ReplayItem{{MessageID: "3f9a1c", Flow: "orders", Step: "charge", Outcome: api.ReplayCompleted}}}
	if code, out, _ = difReplay(s, "s3cret", "3f9a1c"); code != 0 || out != "1 replayed: 1 completed\n" {
		t.Errorf("one message: code %d, %q", code, out)
	}
	s.report = api.ReplayReport{}
	if code, out, _ = difReplay(s, "s3cret", "--flow", "orders", "--status", "failed"); code != 0 || out != "No messages to replay.\n" {
		t.Errorf("nothing to replay: code %d, %q", code, out)
	}

	// A message that was in two flows: the table says which row is which.
	s.report = api.ReplayReport{Items: []api.ReplayItem{
		{MessageID: "3f9a1c", Flow: "intake", Skipped: "its last execution completed"},
		{MessageID: "3f9a1c", Flow: "orders", Skipped: "it was replayed already, and that completed"},
	}}
	code, out, _ = difReplay(s, "s3cret", "3f9a1c")
	want = strings.Join([]string{
		"MESSAGE-ID   FLOW     FAILED-AT   ENTERS   OUTCOME   NOTE",
		"──────────",
		"3f9a1c       intake                        skipped   its last execution completed",
		"3f9a1c       orders                        skipped   it was replayed already, and that completed",
		"0 replayed; 2 skipped",
	}, "\n")
	if code != 0 || !sameLines(out, want) {
		t.Errorf("a message in two flows: code %d\n%s\nwant\n%s", code, out, want)
	}

	// JSON: the report as the service gave it.
	s.report = api.ReplayReport{Items: []api.ReplayItem{{MessageID: "3f9a1c", Flow: "orders", Step: "charge", Outcome: api.ReplayFailed, Error: "boom"}}}
	code, out, _ = difReplay(s, "s3cret", "3f9a1c", "--output", "json")
	var report api.ReplayReport
	if err := json.Unmarshal([]byte(out), &report); code != 1 || err != nil || len(report.Items) != 1 || report.Items[0].Error != "boom" {
		t.Errorf("json: code %d, %v, %s", code, err, out)
	}
	s.report = api.ReplayReport{}
	if code, out, _ = difReplay(s, "s3cret", "3f9a1c", "--output", "json"); code != 0 || !strings.Contains(out, `"items": []`) {
		t.Errorf("json without messages: code %d, %s", code, out)
	}
}

// sameLines compares output with what is wanted, line by line; a wanted line
// of rules stands for any rule.
func sameLines(got, want string) bool {
	g, w := strings.Split(strings.TrimRight(got, "\n"), "\n"), strings.Split(want, "\n")
	if len(g) != len(w) {
		return false
	}
	for i := range w {
		if strings.HasPrefix(w[i], "──") && strings.Trim(g[i], "─") == "" {
			continue
		}
		if strings.TrimRight(g[i], " ") != w[i] {
			return false
		}
	}
	return true
}

func TestReplayCommandRefusals(t *testing.T) {
	s := newReplayServer(t)
	fails := func(name string, code int, stderr, want string, wantCode int) {
		t.Helper()
		if code != wantCode || !strings.Contains(stderr, want) {
			t.Errorf("%s: code %d, stderr %q; want code %d and %q", name, code, stderr, wantCode, want)
		}
	}
	code, out, diagnostic := difReplay(s, "wrong", "3f9a1c")
	fails("a wrong token", code, diagnostic, "refused the replay token: DIF_REPLAY_TOKEN must be the token the service was started with", 1)
	if out != "" || strings.Contains(diagnostic, "wrong") {
		t.Errorf("a wrong token: stdout %q, stderr %q", out, diagnostic)
	}
	code, _, diagnostic = difReplay(s, "", "3f9a1c")
	fails("no token", code, diagnostic, "no replay token: set DIF_REPLAY_TOKEN (or DIF_REPLAY_TOKEN_FILE)", 2)
	if len(s.requests) != 0 {
		t.Errorf("a request was sent without a token: %+v", s.requests)
	}

	s.status, s.text = http.StatusBadRequest, `status must be "failed" or "handled"`
	code, _, diagnostic = difReplay(s, "s3cret", "--flow", "orders", "--status", "completed")
	fails("a request the service refuses", code, diagnostic, `Error: status must be "failed" or "handled"`, 1)
	s.status, s.text = http.StatusServiceUnavailable, "the service is reloading its flows; try again"
	code, _, diagnostic = difReplay(s, "s3cret", "3f9a1c")
	fails("a service that is reloading", code, diagnostic, "answered 503 Service Unavailable: the service is reloading its flows; try again", 1)
	s.status, s.text = http.StatusNotFound, "404 page not found"
	code, _, diagnostic = difReplay(s, "s3cret", "3f9a1c")
	fails("a service without replay", code, diagnostic, "takes no replays: its monitoring listener is read-only unless the service is started with DIF_REPLAY_TOKEN", 1)

	s.Close()
	code, _, diagnostic = difReplay(s, "s3cret", "3f9a1c")
	fails("a service that is not there", code, diagnostic, "cannot be reached", 1)

	// How it is called.
	code, _, diagnostic = difReplay(s, "s3cret")
	fails("nothing to replay", code, diagnostic, "what is to be replayed?", 2)
	if !strings.Contains(diagnostic, "Usage:\n  replay ") {
		t.Errorf("a usage error without the usage: %s", diagnostic)
	}
	code, _, diagnostic = difReplay(nil, "s3cret", "3f9a1c")
	fails("no address", code, diagnostic, "which service?", 2)
	code, out, _ = difReplay(nil, "", "--help")
	if code != 0 || !strings.Contains(out, "DIF_REPLAY_TOKEN") || !strings.Contains(out, "--dry-run") {
		t.Errorf("help: code %d, %s", code, out)
	}
}

// TestReplayIsATopLevelCommand: dif replay is the client; in the shell it
// only says how to run it.
func TestReplayIsATopLevelCommand(t *testing.T) {
	var out, diagnostic bytes.Buffer
	if code := Run([]string{"replay", "--help"}, nil, &out, &diagnostic); code != 0 || !strings.Contains(out.String(), "Usage:\n  replay ") {
		t.Errorf("dif replay --help: code %d, %s%s", code, out.String(), diagnostic.String())
	}
	if !strings.Contains(startupHelp(), "dif replay [MESSAGE-ID]") {
		t.Error("dif help does not list replay")
	}
	useLogDir(t)
	out.Reset()
	if code := Run(nil, strings.NewReader("replay 3f9a1c\nhelp replay\nexit\n"), &out, &diagnostic); code != 0 {
		t.Fatalf("shell: code %d", code)
	}
	for _, want := range []string{"> replay 3f9a1c\nreplay continues messages of a foreground service (dif run)", "dif replay --address host:port", "DIF_REPLAY_TOKEN", "Usage:\n  replay "} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the shell lacks %q:\n%s", want, out.String())
		}
	}
	for line, want := range map[string]string{"replay --st": "--state --status --step", "replay --status ": "failed handled", "rep": "replay"} {
		got, err := completionSuggestions(line)
		if err != nil || strings.Join(got, " ") != want {
			t.Errorf("completion of %q = %v, %v; want %s", line, got, err, want)
		}
	}
}

// TestHistoryShowsAReplay: dif history shows the execution that failed and
// its replay under the one message id, and from which state the replay
// continued.
func TestHistoryShowsAReplay(t *testing.T) {
	dir := t.TempDir()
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
	m := flow.NewMessage()
	m["customerId"], m[api.Body] = "blocked", "o-1"
	id := m["Message-Id"].(string)
	flow.Request(context.Background(), m) // fails at charge
	report, err := r.Replay(context.Background(), func(string) (*engine.Runner, error) { return flow.Runner, nil },
		api.ReplayRequest{MessageID: id, Set: map[string]string{"customerId": "c-9"}})
	if err != nil || len(report.Items) != 1 || report.Items[0].Outcome != api.ReplayCompleted {
		t.Fatalf("replay = %+v, %v", report, err)
	}
	must(t, flow.Stop())
	must(t, r.Close())

	code, out, diagnostic := difHistory(id, "--dir", dir)
	if code != 0 {
		t.Fatalf("code %d: %s", code, diagnostic)
	}
	state := regexp.QuoteMeta(report.Items[0].State)
	for _, want := range []string{
		`(?m)^message ` + id + `   flow orders v7   FAILED at charge   `,
		`(?m)^message ` + id + `   flow orders v7   COMPLETED   `,
		`(?m)^\S+   replayed +charge +from state ` + state + `; replay of execution \S+ \(exchange\.failed at charge\); set customerId; snapshot \(body 9 B, 4 headers\)$`,
		`(?m)^\S+   completed +charge *$`,
		`(?m)^\S+   completed +archive *$`,
	} {
		if !regexp.MustCompile(want).MatchString(out) {
			t.Errorf("the timeline lacks %s:\n%s", want, out)
		}
	}
	if strings.Contains(out, "c-9") {
		t.Errorf("the timeline shows the value a replay set outside its changes:\n%s", out)
	}
	code, out, _ = difHistory("--dir", dir, "--status", "replayed")
	if code != 0 || !strings.Contains(out, "replayed") || !strings.Contains(out, "1 transition.") {
		t.Errorf("history --status replayed: code %d\n%s", code, out)
	}
}
