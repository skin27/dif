package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"dif/api"
	"dif/internal/history"
	"dif/internal/secret"
)

// replayTokenEnv holds the replay token of the service; with _FILE, the file
// that has it. It is the variable the service itself reads.
const replayTokenEnv = "DIF_REPLAY_TOKEN"

// replayAddressEnv holds the monitor address of the service, as dif run reads it.
const replayAddressEnv = "DIF_MONITOR_ADDRESS"

// replayHint is what the shell says to replay: a replay is asked of a service.
const replayHint = "replay continues messages of a foreground service (dif run) from its message history; this shell keeps none.\n" +
	"Run it from the command line, against the monitoring listener of the service:\n" +
	"  dif replay --address host:port --flow <flow> --status failed --dry-run\n" +
	"The service takes replays when it was started with " + replayTokenEnv + " (or " + replayTokenEnv + "_FILE) set; set the same variable here."

// replayCommand is a parsed dif replay.
type replayCommand struct {
	request api.ReplayRequest
	address string // the monitor of the service: host:port, or a URL
	output  string
}

// usageError is an error of how a command was called: its help follows it.
type usageError struct{ text string }

func (e usageError) Error() string { return e.text }

// parseReplay reads the arguments of dif replay (args[0] is the command).
// help reports that the help was asked for and printed.
func parseReplay(args []string, getenv func(string) string, now time.Time, stdout io.Writer) (cmd replayCommand, help bool, err error) {
	doc, _ := findCommand("replay")
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	req := &cmd.request
	var since, until, body, timeout string
	fs.StringVar(&cmd.address, "address", getenv(replayAddressEnv), "The monitoring listener of the service: host:port")
	fs.StringVar(&req.Flow, "flow", "", "The flow whose messages are replayed, or the flow of the message")
	fs.StringVar(&req.Status, "status", "", "Replay the messages that failed, or those an error route handled: failed or handled")
	fs.BoolVar(&req.Incomplete, "incomplete", false, "Replay the messages whose execution was interrupted")
	fs.StringVar(&req.Step, "step", "", "Only the messages that failed at this step")
	fs.StringVar(&since, "since", "", "Only the messages that failed since: 15m, 24h or an RFC 3339 time")
	fs.StringVar(&until, "until", "", "Only the messages that failed until: 15m, 24h or an RFC 3339 time")
	fs.IntVar(&req.Limit, "limit", 0, "How many messages are replayed at most (default 100)")
	fs.StringVar(&req.From, "from", "", "Enter the flow at this step")
	fs.StringVar(&req.State, "state", "", "Continue from this state of the history")
	fs.BoolVar(&req.After, "after", false, "Continue after the step of --from or --state, not at it")
	fs.Func("set", "Set a header before the message continues, as key=value (repeatable)", func(v string) error {
		key, value, ok := strings.Cut(v, "=")
		if !ok || key == "" {
			return fmt.Errorf("%q must be key=value", v)
		}
		if req.Set == nil {
			req.Set = map[string]string{}
		}
		req.Set[key] = value
		return nil
	})
	fs.Func("unset", "Remove a header before the message continues (repeatable)", func(v string) error {
		if v == "" {
			return errors.New("it needs the name of a header")
		}
		req.Unset = append(req.Unset, v)
		return nil
	})
	fs.StringVar(&body, "body", "", "Replace the body with this text")
	fs.BoolVar(&req.DryRun, "dry-run", false, "Say what would be replayed, and replay nothing")
	fs.BoolVar(&req.Force, "force", false, "Replay a message although its last execution completed")
	fs.StringVar(&cmd.output, "output", "text", "Output format: text or json")
	fs.StringVar(&timeout, "timeout", "", "How long the outcome of one message is waited for (default 30s)")

	var errs bytes.Buffer
	options, positionals, helpShown, code := splitUtilityArgs(args, fs, doc, stdout, &errs)
	if helpShown {
		return cmd, true, nil
	}
	if code != 0 {
		return cmd, false, usageError{strings.TrimPrefix(strings.TrimSpace(errs.String()), "Error: ")}
	}
	if err := fs.Parse(options); err != nil {
		return cmd, false, usageError{err.Error()}
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "body" {
			req.Body = &body // also an empty one
		}
	})
	switch {
	case len(positionals) > 1:
		return cmd, false, usageError{"expected at most one message id"}
	case len(positionals) == 1:
		req.MessageID = positionals[0]
	}
	if cmd.output != "text" && cmd.output != "json" {
		return cmd, false, usageError{"--output must be text or json"}
	}
	for _, at := range []struct {
		flag, text string
		into       *time.Time
	}{{"--since", since, &req.Since}, {"--until", until, &req.Until}} {
		if at.text == "" {
			continue
		}
		t, err := history.ParseSince(at.text, now)
		if err != nil {
			return cmd, false, usageError{at.flag + " must be a duration such as 15m or an RFC 3339 time"}
		}
		*at.into = t
	}
	if timeout != "" {
		d, err := time.ParseDuration(timeout)
		if err != nil || d < time.Millisecond || d > api.ReplayMaxTimeout {
			return cmd, false, usageError{fmt.Sprintf("--timeout must be a duration between 1ms and %s, such as 30s", api.ReplayMaxTimeout)}
		}
		req.TimeoutMS = int(d.Milliseconds())
	}
	if req.MessageID == "" && req.State == "" && req.Flow == "" {
		return cmd, false, usageError{"what is to be replayed? give a message id, or --flow with --status failed"}
	}
	if cmd.address == "" {
		return cmd, false, usageError{"which service? give --address host:port, the monitoring listener of the service (or set " + replayAddressEnv + ")"}
	}
	return cmd, false, nil
}

// replayURL returns the URL of the replay route of the service at address: a
// host and port (plain HTTP, as the monitoring listener serves), or the URL
// of something in front of it.
func replayURL(address string) string {
	base := strings.TrimRight(address, "/")
	switch {
	case strings.HasPrefix(base, "http://"), strings.HasPrefix(base, "https://"):
	case strings.HasPrefix(base, ":"):
		base = "http://localhost" + base
	default:
		base = "http://" + base
	}
	return base + "/replay"
}

// runReplayUtility executes `dif replay`: it asks a running service to
// replay messages from its message history, and shows what came of it.
func runReplayUtility(args []string, stdout, stderr io.Writer) int {
	return runReplay(args, os.Getenv, func() (string, error) {
		token, _, err := secret.Env(replayTokenEnv)
		return strings.TrimSpace(token), err
	}, stdout, stderr)
}

func runReplay(args []string, getenv func(string) string, readToken func() (string, error), stdout, stderr io.Writer) int {
	doc, _ := findCommand("replay")
	cmd, help, err := parseReplay(args, getenv, time.Now(), stdout)
	if help {
		return 0
	}
	bad := func(text string) int {
		fmt.Fprintf(stderr, "Error: %s\n\n%s\n", text, commandHelp(doc))
		return 2
	}
	if err != nil {
		return bad(err.Error())
	}
	token, err := readToken()
	if err != nil {
		fmt.Fprintln(stderr, "Error:", err)
		return 2
	}
	if token == "" {
		fmt.Fprintf(stderr, "Error: no replay token: set %s (or %s_FILE) to the token the service was started with\n", replayTokenEnv, replayTokenEnv)
		return 2
	}
	report, err := postReplay(cmd, token)
	if err != nil {
		fmt.Fprintln(stderr, "Error:", err)
		return 1
	}
	code := 0
	for _, it := range report.Items {
		if it.Outcome == api.ReplayFailed || it.Error != "" {
			code = 1
		}
	}
	if cmd.output == "json" {
		if report.Items == nil {
			report.Items = []api.ReplayItem{}
		}
		if c := writeJSON(stdout, stderr, report); c != 0 {
			return c
		}
		return code
	}
	fmt.Fprintln(stdout, replayText(report))
	return code
}

// postReplay sends the request to the service and returns its report.
func postReplay(cmd replayCommand, token string) (*api.ReplayReport, error) {
	body, err := json.Marshal(cmd.request)
	if err != nil {
		return nil, err
	}
	url := replayURL(cmd.address)
	// The service bounds a replay itself; a little longer here, so that its
	// answer is not cut off.
	ctx, cancel := context.WithTimeout(context.Background(), 11*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("the address %s: %w", cmd.address, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("the service at %s cannot be reached: %w", cmd.address, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("the answer of the service at %s: %w", cmd.address, err)
	}
	said := firstLine(strings.TrimSpace(string(data)))
	switch res.StatusCode {
	case http.StatusOK:
		var report api.ReplayReport
		if err := json.Unmarshal(data, &report); err != nil {
			return nil, fmt.Errorf("the answer of the service at %s is not a replay report: %w", cmd.address, err)
		}
		return &report, nil
	case http.StatusUnauthorized:
		return nil, fmt.Errorf("the service at %s refused the replay token: %s must be the token the service was started with", cmd.address, replayTokenEnv)
	case http.StatusNotFound:
		return nil, fmt.Errorf("the service at %s takes no replays: its monitoring listener is read-only unless the service is started with %s (or %s_FILE) set", cmd.address, replayTokenEnv, replayTokenEnv)
	case http.StatusBadRequest:
		return nil, errors.New(said)
	}
	return nil, fmt.Errorf("the service at %s answered %s: %s", cmd.address, res.Status, said)
}

// replayText renders a report: of a dry run every message with where it
// would enter its flow, of a replay the messages that did not complete, and
// a line that counts them.
func replayText(report *api.ReplayReport) string {
	if len(report.Items) == 0 {
		return "No messages to replay."
	}
	counts := map[string]int{}
	var rows [][]string
	// The flow of a message is shown when the report is about more than one.
	flows := false
	for _, it := range report.Items {
		flows = flows || it.Flow != report.Items[0].Flow
	}
	for _, it := range report.Items {
		enters, outcome, note := "", it.Outcome, strings.Join(it.Warnings, "; ")
		if it.Step != "" {
			enters = "at " + it.Step
			if it.After {
				enters = "after " + it.Step
			}
		}
		switch {
		case it.Skipped != "":
			outcome, note = "skipped", it.Skipped
		case it.Outcome == "" && it.Error != "":
			outcome, note = "refused", shorten(firstLine(it.Error), 100)
		case it.Error != "":
			text := shorten(firstLine(it.Error), 100)
			if note != "" {
				text += "; " + note
			}
			note = text
		case it.Outcome == "":
			outcome = "planned"
		}
		counts[outcome]++
		when := ""
		if !it.Time.IsZero() {
			when = it.Time.Local().Format("2006-01-02 15:04:05")
		}
		var row []string
		switch {
		case report.DryRun:
			if outcome != "planned" {
				note = outcome + ": " + note
			}
			row = []string{it.MessageID, it.FailedAt, when, enters, note}
		case outcome != api.ReplayCompleted:
			row = []string{it.MessageID, it.FailedAt, enters, outcome, note}
		default:
			continue
		}
		if flows {
			row = append([]string{row[0], it.Flow}, row[1:]...)
		}
		rows = append(rows, row)
	}
	var b strings.Builder
	if len(rows) > 0 {
		header := []string{"MESSAGE-ID", "FAILED-AT", "ENTERS", "OUTCOME", "NOTE"}
		if report.DryRun {
			header = []string{"MESSAGE-ID", "FAILED-AT", "TIME", "ENTERS", "NOTE"}
		}
		if flows {
			header = append([]string{header[0], "FLOW"}, header[1:]...)
		}
		b.WriteString(renderTable(header, rows, nil, nil) + "\n")
	}
	var rest []string
	if n := counts["skipped"]; n > 0 {
		rest = append(rest, fmt.Sprintf("%d skipped", n))
	}
	if n := counts["refused"]; n > 0 {
		rest = append(rest, fmt.Sprintf("%d cannot be replayed", n))
	}
	if report.DryRun {
		b.WriteString(plural(counts["planned"], "message") + " would be replayed (dry run)")
		if len(rest) > 0 {
			b.WriteString("; " + strings.Join(rest, ", "))
		}
	} else {
		replayed := 0
		var parts []string
		for _, outcome := range []string{api.ReplayCompleted, api.ReplayHandled, api.ReplayFailed, api.ReplayPending} {
			if n := counts[outcome]; n > 0 {
				replayed += n
				parts = append(parts, fmt.Sprintf("%d %s", n, outcome))
			}
		}
		fmt.Fprintf(&b, "%d replayed", replayed)
		if len(parts) > 0 {
			b.WriteString(": " + strings.Join(parts, ", "))
		}
		if len(rest) > 0 {
			b.WriteString("; " + strings.Join(rest, ", "))
		}
		if counts[api.ReplayPending] > 0 {
			b.WriteString("\nA pending replay goes on in the service: dif history <message-id> shows how it ends.")
		}
	}
	switch {
	case report.More && report.DryRun:
		b.WriteString("\nMore messages match than the limit (--limit): these are the first.")
	case report.More:
		b.WriteString("\nMore messages match than the limit (--limit): run the command again for the next ones.")
	}
	return b.String()
}
