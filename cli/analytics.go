package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"dif/api"
	"dif/internal/history"
)

// runAnalyticsUtility executes `dif analytics`: it computes operational
// analytics offline from a channels directory (--dir or --config) or fetches
// them live from a running service's monitoring listener (--address).
func runAnalyticsUtility(args []string, stdout, stderr io.Writer) int {
	doc, _ := findCommand("analytics")
	fs := flag.NewFlagSet("analytics", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, commandHelp(doc)) }

	var (
		dir, config, address string
		flow, since, until   string
		by                   string
		output               = "text"
	)
	fs.StringVar(&dir, "dir", "", "The directory of the service's channels (channels.directory)")
	fs.StringVar(&config, "config", "", "The service configuration, for its channels.directory")
	fs.StringVar(&address, "address", "", "Monitoring listener of a running service (host:port)")
	fs.StringVar(&flow, "flow", "", "Filter analytics to this flow")
	fs.StringVar(&since, "since", "", "Include transitions since: 15m, 24h or an RFC 3339 time")
	fs.StringVar(&until, "until", "", "Include transitions until: 15m, 24h or an RFC 3339 time")
	fs.StringVar(&by, "by", "", "Show only one breakdown section: flow, step, hour, or field")
	fs.StringVar(&output, "output", "text", "Output format: text or json")

	options, positionals, helpShown, code := splitUtilityArgs(args, fs, doc, stdout, stderr)
	if helpShown {
		return 0
	}
	if code != 0 {
		return code
	}
	if err := fs.Parse(options); err != nil {
		return 2
	}
	bad := func(text string) int {
		fmt.Fprintf(stderr, "Error: %s\n\n%s\n", text, commandHelp(doc))
		return 2
	}
	fail := func(err error) int { fmt.Fprintln(stderr, "Error:", err); return 1 }

	switch {
	case len(positionals) > 0:
		return bad(fmt.Sprintf("unexpected argument %q", positionals[0]))
	case output != "text" && output != "json":
		return bad("--output must be text or json")
	case by != "" && by != "flow" && by != "step" && by != "hour" && by != "field":
		return bad("--by must be flow, step, hour, or field")
	case address != "" && (dir != "" || config != ""):
		return bad("--address cannot be combined with --dir or --config")
	}

	now := time.Now()
	f := api.AnalyticsFilter{Flow: flow}
	if since != "" {
		t, err := history.ParseSince(since, now)
		if err != nil {
			return bad("--since must be a duration such as 15m or an RFC 3339 time")
		}
		f.Since = t
	}
	if until != "" {
		t, err := history.ParseSince(until, now)
		if err != nil {
			return bad("--until must be a duration such as 15m or an RFC 3339 time")
		}
		f.Until = t
	}

	if address == "" && dir == "" && config == "" && os.Getenv("DIF_CONFIG") == "" {
		if envAddr := strings.TrimSpace(os.Getenv(replayAddressEnv)); envAddr != "" {
			address = envAddr
		}
	}

	var (
		rep api.AnalyticsReport
		err error
	)
	if address != "" {
		rep, err = fetchRemoteAnalytics(address, f, by)
		if err != nil {
			return fail(err)
		}
	} else {
		directory, derr := historyDirectory(dir, config)
		if derr != nil {
			return bad(derr.Error())
		}
		reader, rerr := api.OpenHistory(directory)
		if rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) {
				return fail(fmt.Errorf("no message history in %s: the service records one when its configuration has channels.history", directory))
			}
			return fail(rerr)
		}
		rep, err = api.ComputeAnalytics(context.Background(), reader, f)
		if err != nil {
			return fail(historyError(err, "analytics"))
		}
		if by != "" {
			rep = rep.FilterBy(by)
		}
	}

	if output == "json" {
		return writeJSON(stdout, stderr, rep)
	}
	fmt.Fprintln(stdout, analyticsText(rep))
	return 0
}

func analyticsURL(address string, f api.AnalyticsFilter, by string) string {
	base := strings.TrimRight(address, "/")
	switch {
	case strings.HasPrefix(base, "http://"), strings.HasPrefix(base, "https://"):
	case strings.HasPrefix(base, ":"):
		base = "http://localhost" + base
	default:
		base = "http://" + base
	}
	q := url.Values{}
	if f.Flow != "" {
		q.Set("flow", f.Flow)
	}
	if !f.Since.IsZero() {
		q.Set("since", f.Since.UTC().Format(time.RFC3339Nano))
	}
	if !f.Until.IsZero() {
		q.Set("until", f.Until.UTC().Format(time.RFC3339Nano))
	}
	if by != "" {
		q.Set("by", by)
	}
	if encoded := q.Encode(); encoded != "" {
		return base + "/analytics?" + encoded
	}
	return base + "/analytics"
}

func fetchRemoteAnalytics(address string, f api.AnalyticsFilter, by string) (api.AnalyticsReport, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, analyticsURL(address, f, by), nil)
	if err != nil {
		return api.AnalyticsReport{}, fmt.Errorf("the address %s: %w", address, err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return api.AnalyticsReport{}, fmt.Errorf("the service at %s cannot be reached: %w", address, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return api.AnalyticsReport{}, fmt.Errorf("the answer of the service at %s: %w", address, err)
	}
	said := firstLine(strings.TrimSpace(string(data)))
	switch res.StatusCode {
	case http.StatusOK:
		var rep api.AnalyticsReport
		if err := json.Unmarshal(data, &rep); err != nil {
			return api.AnalyticsReport{}, fmt.Errorf("the answer of the service at %s is not an analytics report: %w", address, err)
		}
		return rep, nil
	case http.StatusNotFound:
		return api.AnalyticsReport{}, fmt.Errorf("the service at %s keeps no message history (channels.history)", address)
	case http.StatusBadRequest:
		return api.AnalyticsReport{}, errors.New(said)
	}
	return api.AnalyticsReport{}, fmt.Errorf("the service at %s answered %s: %s", address, res.Status, said)
}

func analyticsText(rep api.AnalyticsReport) string {
	if rep.Transitions == 0 && len(rep.Flows) == 0 && len(rep.Steps) == 0 && len(rep.Hours) == 0 && len(rep.Fields) == 0 {
		return "No analytics data found."
	}
	var sections []string
	sections = append(sections, fmt.Sprintf("ANALYTICS (%s)", plural(int(rep.Transitions), "transition")))

	if len(rep.Flows) > 0 {
		rows := make([][]string, len(rep.Flows))
		for i, f := range rep.Flows {
			rows[i] = []string{
				f.Flow,
				count(f.Executions),
				count(f.Completed),
				count(f.Handled),
				count(f.Failed),
				count(f.RolledBack + f.RollbackFailed),
				fmtPercent(f.ErrorRate),
				fmtLatency(f.Latency.AvgNanos),
				fmtLatency(f.Latency.P50Nanos),
				fmtLatency(f.Latency.P95Nanos),
				fmtLatency(f.Latency.P99Nanos),
				fmtLatency(f.Latency.MaxNanos),
				fmtTopErrors(f.TopErrors),
			}
		}
		sections = append(sections, "FLOWS\n"+renderTable(
			[]string{"FLOW", "EXECS", "OK", "HANDLED", "FAILED", "ROLLED BACK", "ERR RATE", "AVG", "P50", "P95", "P99", "MAX", "TOP ERRORS"},
			rows,
			[]bool{false, true, true, true, true, true, true, true, true, true, true, true, false},
			nil,
		))
	}

	if len(rep.Steps) > 0 {
		rows := make([][]string, len(rep.Steps))
		for i, s := range rep.Steps {
			rows[i] = []string{
				s.Flow,
				s.Step,
				s.Kind,
				count(s.Count),
				count(s.Errors),
				fmtPercent(s.ErrorRate),
				fmtLatency(s.Latency.AvgNanos),
				fmtLatency(s.Latency.P50Nanos),
				fmtLatency(s.Latency.P95Nanos),
				fmtLatency(s.Latency.P99Nanos),
				fmtLatency(s.Latency.MaxNanos),
				fmtTopErrors(s.TopErrors),
			}
		}
		sections = append(sections, "STEPS\n"+renderTable(
			[]string{"FLOW", "STEP", "KIND", "COUNT", "ERRORS", "ERR RATE", "AVG", "P50", "P95", "P99", "MAX", "TOP ERRORS"},
			rows,
			[]bool{false, false, false, true, true, true, true, true, true, true, true, false},
			nil,
		))
	}

	if len(rep.Hours) > 0 {
		rows := make([][]string, len(rep.Hours))
		for i, h := range rep.Hours {
			rows[i] = []string{
				h.Hour.UTC().Format("2006-01-02 15:00"),
				count(h.Messages),
				count(h.Errors),
				count(h.Rollbacks),
			}
		}
		sections = append(sections, "HOURLY VOLUME\n"+renderTable(
			[]string{"HOUR (UTC)", "MESSAGES", "ERRORS", "ROLLBACKS"},
			rows,
			[]bool{false, true, true, true},
			nil,
		))
	}

	if len(rep.Fields) > 0 {
		rows := make([][]string, len(rep.Fields))
		for i, fm := range rep.Fields {
			rows[i] = []string{
				fm.Field,
				count(fm.Mutations),
				strings.Join(fm.Steps, ", "),
			}
		}
		sections = append(sections, "FIELD MUTATIONS\n"+renderTable(
			[]string{"FIELD", "MUTATIONS", "STEPS"},
			rows,
			[]bool{false, true, false},
			nil,
		))
	}

	return strings.Join(sections, "\n\n")
}

func fmtPercent(rate float64) string {
	return fmt.Sprintf("%.1f%%", rate*100)
}

func fmtLatency(nanos int64) string {
	if nanos <= 0 {
		return "0"
	}
	d := time.Duration(nanos)
	switch {
	case d < time.Microsecond:
		return fmt.Sprintf("%dns", nanos)
	case d < time.Millisecond:
		return fmt.Sprintf("%dµs", d/time.Microsecond)
	case d < time.Second:
		return d.Round(time.Microsecond).String()
	default:
		return d.Round(time.Millisecond).String()
	}
}

func fmtTopErrors(errs []api.AnalyticsErrorCount) string {
	if len(errs) == 0 {
		return "-"
	}
	parts := make([]string, len(errs))
	for i, e := range errs {
		parts[i] = fmt.Sprintf("%s (%d)", e.Class, e.Count)
	}
	return strings.Join(parts, ", ")
}
