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
	"dif/internal/secret"
)

const rollbackHint = "rollback unwinds completed compensable steps of a foreground service (dif run) using its message history; this shell keeps none.\n" +
	"Run it from the command line, against the monitoring listener of the service:\n" +
	"  dif rollback <message-id> [--to <step>] [--dry-run] --address host:port\n" +
	"The service accepts rollbacks when started with " + replayTokenEnv + " (or " + replayTokenEnv + "_FILE) set; set the same variable here."

type rollbackCommand struct {
	request api.RollbackRequest
	address string
	output  string
}

func parseRollback(args []string, getenv func(string) string, stdout io.Writer) (cmd rollbackCommand, help bool, err error) {
	doc, _ := findCommand("rollback")
	fs := flag.NewFlagSet("rollback", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	req := &cmd.request
	var timeout string
	fs.StringVar(&cmd.address, "address", getenv(replayAddressEnv), "The monitoring listener of the service: host:port")
	fs.StringVar(&req.Flow, "flow", "", "The flow of the message (or the flow for --incomplete)")
	fs.StringVar(&req.To, "to", "", "Stop unwinding before this step (this step stays intact; steps after it are compensated)")
	fs.BoolVar(&req.Incomplete, "incomplete", false, "Roll back interrupted executions (no end transition)")
	fs.BoolVar(&req.Force, "force", false, "Roll back a message even if its last execution completed")
	fs.BoolVar(&req.DryRun, "dry-run", false, "Show which steps would be compensated without executing them")
	fs.StringVar(&timeout, "timeout", "", "How long to wait for rollback completion (default 30s)")
	fs.StringVar(&cmd.output, "output", "text", "Output format: text or json")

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
	switch {
	case len(positionals) > 1:
		return cmd, false, usageError{"expected at most one message id"}
	case len(positionals) == 1:
		req.MessageID = positionals[0]
	}
	if cmd.output != "text" && cmd.output != "json" {
		return cmd, false, usageError{"--output must be text or json"}
	}
	if timeout != "" {
		d, err := time.ParseDuration(timeout)
		if err != nil || d < time.Millisecond || d > api.ReplayMaxTimeout {
			return cmd, false, usageError{fmt.Sprintf("--timeout must be a duration between 1ms and %s, such as 30s", api.ReplayMaxTimeout)}
		}
		req.TimeoutMS = int(d.Milliseconds())
	}
	if req.MessageID == "" && (req.Flow == "" || !req.Incomplete) {
		return cmd, false, usageError{"what should be rolled back? give a message id, or --flow with --incomplete"}
	}
	if cmd.address == "" {
		return cmd, false, usageError{"which service? give --address host:port, the monitoring listener of the service (or set " + replayAddressEnv + ")"}
	}
	return cmd, false, nil
}

func rollbackURL(address string) string {
	base := strings.TrimRight(address, "/")
	switch {
	case strings.HasPrefix(base, "http://"), strings.HasPrefix(base, "https://"):
	case strings.HasPrefix(base, ":"):
		base = "http://localhost" + base
	default:
		base = "http://" + base
	}
	return base + "/rollback"
}

func runRollbackUtility(args []string, stdout, stderr io.Writer) int {
	return runRollback(args, os.Getenv, func() (string, error) {
		token, _, err := secret.Env(replayTokenEnv)
		return strings.TrimSpace(token), err
	}, stdout, stderr)
}

func runRollback(args []string, getenv func(string) string, readToken func() (string, error), stdout, stderr io.Writer) int {
	doc, _ := findCommand("rollback")
	cmd, help, err := parseRollback(args, getenv, stdout)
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
	report, err := postRollback(cmd, token)
	if err != nil {
		fmt.Fprintln(stderr, "Error:", err)
		return 1
	}
	code := 0
	for _, it := range report.Items {
		if it.Outcome == api.RollbackFailed || it.Error != "" {
			code = 1
		}
	}
	if cmd.output == "json" {
		if report.Items == nil {
			report.Items = []api.RollbackItem{}
		}
		if c := writeJSON(stdout, stderr, report); c != 0 {
			return c
		}
		return code
	}
	fmt.Fprintln(stdout, rollbackText(report))
	return code
}

func postRollback(cmd rollbackCommand, token string) (*api.RollbackReport, error) {
	body, err := json.Marshal(cmd.request)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 11*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rollbackURL(cmd.address), bytes.NewReader(body))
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
		var report api.RollbackReport
		if err := json.Unmarshal(data, &report); err != nil {
			return nil, fmt.Errorf("the answer of the service at %s is not a rollback report: %w", cmd.address, err)
		}
		return &report, nil
	case http.StatusUnauthorized:
		return nil, fmt.Errorf("the service at %s refused the replay token: %s must be the token the service was started with", cmd.address, replayTokenEnv)
	case http.StatusNotFound:
		return nil, fmt.Errorf("the service at %s takes no rollbacks: its monitoring listener is read-only unless the service is started with %s (or %s_FILE) set", cmd.address, replayTokenEnv, replayTokenEnv)
	case http.StatusBadRequest:
		return nil, errors.New(said)
	}
	return nil, fmt.Errorf("the service at %s answered %s: %s", cmd.address, res.Status, said)
}

func rollbackText(report *api.RollbackReport) string {
	if len(report.Items) == 0 {
		return "No messages to roll back."
	}
	counts := map[string]int{}
	var rows [][]string
	for _, it := range report.Items {
		steps := strings.Join(it.Steps, " -> ")
		outcome := it.Outcome
		note := strings.Join(it.Warnings, "; ")
		if len(it.SkippedSteps) > 0 {
			already := "already compensated: " + strings.Join(it.SkippedSteps, ", ")
			if note != "" {
				note += "; " + already
			} else {
				note = already
			}
		}
		switch {
		case it.Skipped != "":
			outcome = "skipped"
			if note != "" {
				note = it.Skipped + "; " + note
			} else {
				note = it.Skipped
			}
		case it.Outcome == "" && it.Error != "":
			outcome = "refused"
			note = shorten(firstLine(it.Error), 100)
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
		rows = append(rows, []string{it.MessageID, it.Flow, steps, outcome, note})
	}
	var b strings.Builder
	b.WriteString(renderTable([]string{"MESSAGE-ID", "FLOW", "STEPS (REVERSE)", "OUTCOME", "NOTE"}, rows, nil, nil))
	b.WriteByte('\n')
	var rest []string
	if n := counts["skipped"]; n > 0 {
		rest = append(rest, fmt.Sprintf("%d skipped", n))
	}
	if n := counts["refused"]; n > 0 {
		rest = append(rest, fmt.Sprintf("%d refused", n))
	}
	if report.DryRun {
		b.WriteString(plural(counts["planned"], "message") + " would be rolled back (dry run)")
		if len(rest) > 0 {
			b.WriteString("; " + strings.Join(rest, ", "))
		}
		return b.String()
	}
	var parts []string
	total := 0
	for _, o := range []string{api.RollbackCompleted, api.RollbackFailed, api.RollbackPending} {
		if n := counts[o]; n > 0 {
			total += n
			parts = append(parts, fmt.Sprintf("%d %s", n, o))
		}
	}
	fmt.Fprintf(&b, "%d processed", total)
	if len(parts) > 0 {
		b.WriteString(": " + strings.Join(parts, ", "))
	}
	if len(rest) > 0 {
		b.WriteString("; " + strings.Join(rest, ", "))
	}
	return b.String()
}
