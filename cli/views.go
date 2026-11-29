package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"dif/api"
	"dif/internal/secret"
)

type viewOptions struct {
	name    string
	key     string
	hasKey  bool
	where   string
	sort    string
	limit   int
	dir     string
	config  string
	address string
	file    string
	output  string
}

func runViewUtility(args []string, stdout, stderr io.Writer) int {
	return runView(args, false, os.Getenv, func() (string, error) {
		token, _, err := secret.Env(replayTokenEnv)
		return strings.TrimSpace(token), err
	}, stdout, stderr)
}

func handleShellView(rest string, con *console) {
	parsed, err := utilityArguments(rest)
	if err != nil {
		con.fail("%v", err)
		return
	}
	var out, errOut strings.Builder
	code := runView(append([]string{"view"}, parsed...), true, os.Getenv, func() (string, error) {
		token, _, err := secret.Env(replayTokenEnv)
		return strings.TrimSpace(token), err
	}, &out, &errOut)
	if s := strings.TrimRight(out.String(), "\n"); s != "" {
		con.say("%s", s)
	}
	if s := strings.TrimRight(errOut.String(), "\n"); s != "" {
		if code != 0 {
			con.fail("%s", strings.TrimPrefix(s, "Error: "))
		} else {
			con.say("%s", s)
		}
	}
}

func runView(args []string, inShell bool, getenv func(string) string, readToken func() (string, error), stdout, stderr io.Writer) int {
	doc, _ := findCommand("view")
	fs := flag.NewFlagSet("view", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, commandHelp(doc)) }

	var opt viewOptions
	opt.output = "text"
	fs.StringVar(&opt.key, "key", "", "Look up a single row by key")
	fs.StringVar(&opt.where, "where", "", "Filter rows (e.g. \"total >= 100 && orders > 1\")")
	fs.StringVar(&opt.sort, "sort", "", "Sort rows by field (prefix - for descending)")
	fs.IntVar(&opt.limit, "limit", 0, "Maximum number of rows to return")
	fs.StringVar(&opt.dir, "dir", "", "Channels directory (channels.directory)")
	fs.StringVar(&opt.config, "config", "", "Service configuration file (for channels.directory)")
	fs.StringVar(&opt.address, "address", "", "Monitoring listener of a running service (host:port)")
	fs.StringVar(&opt.file, "file", "", "DIL file with view declaration(s) to materialize offline from history")
	fs.StringVar(&opt.output, "output", "text", "Output format: text or json")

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
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "key" {
			opt.hasKey = true
		}
	})

	bad := func(text string) int {
		fmt.Fprintf(stderr, "Error: %s\n\n%s\n", text, commandHelp(doc))
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintln(stderr, "Error:", err)
		return 1
	}

	if opt.output != "text" && opt.output != "json" {
		return bad("--output must be text or json")
	}
	if len(positionals) > 1 {
		return bad("expected at most one view name")
	}
	if len(positionals) == 1 {
		opt.name = positionals[0]
	}
	if opt.limit < 0 {
		return bad("--limit must be a non-negative integer")
	}
	if opt.hasKey && opt.name == "" {
		return bad("--key requires a view name: view <name> --key <k>")
	}
	if opt.hasKey && (opt.where != "" || opt.sort != "" || opt.limit > 0) {
		return bad("--key cannot be combined with --where, --sort or --limit")
	}
	if opt.address != "" && (opt.dir != "" || opt.config != "" || opt.file != "") {
		return bad("--address cannot be combined with --dir, --config or --file")
	}

	// Shell in-memory mode when no external target flags are specified.
	if inShell && opt.address == "" && opt.dir == "" && opt.config == "" && opt.file == "" {
		return runShellInMemoryView(opt, stdout, stderr)
	}

	// Default to DIF_MONITOR_ADDRESS if no offline source flags were given.
	if opt.address == "" && opt.dir == "" && opt.config == "" && opt.file == "" {
		if envAddr := strings.TrimSpace(getenv(replayAddressEnv)); envAddr != "" {
			opt.address = envAddr
		}
	}

	if opt.address != "" {
		token, err := readToken()
		if err != nil {
			fmt.Fprintln(stderr, "Error:", err)
			return 2
		}
		if token == "" {
			fmt.Fprintf(stderr, "Error: querying a live service requires %s (or %s_FILE)\n", replayTokenEnv, replayTokenEnv)
			return 2
		}
		return runRemoteView(opt, token, stdout, stderr)
	}

	// Offline mode: resolve directory from --dir / --config / DIF_CONFIG.
	directory, err := historyDirectory(opt.dir, opt.config)
	if err != nil {
		return bad(err.Error())
	}
	if opt.file != "" {
		return runOfflineMaterializeView(opt, directory, stdout, stderr)
	}
	return runOfflineJournalView(opt, directory, stdout, stderr, fail)
}

func runShellInMemoryView(opt viewOptions, stdout, stderr io.Writer) int {
	fail := func(err error) int { fmt.Fprintln(stderr, "Error:", err); return 1 }
	if opt.name == "" {
		statuses := api.DefaultViews()
		return writeViewStatuses(statuses, opt.output, stdout, stderr)
	}
	if opt.hasKey {
		row, found, err := api.GetDefaultView(opt.name, opt.key)
		if err != nil {
			return fail(err)
		}
		return writeViewRow(opt.name, opt.key, row, found, opt.output, stdout, stderr)
	}
	rows, err := api.QueryDefaultView(opt.name, api.ViewQuery{Where: opt.where, Sort: opt.sort, Limit: opt.limit})
	if err != nil {
		return fail(err)
	}
	return writeViewRows(opt.name, rows, opt.output, stdout, stderr)
}

func runRemoteView(opt viewOptions, token string, stdout, stderr io.Writer) int {
	fail := func(err error) int { fmt.Fprintln(stderr, "Error:", err); return 1 }
	base := monitorBaseURL(opt.address)
	var endpoint string
	if opt.name == "" {
		endpoint = base + "/views"
	} else {
		u := base + "/views/" + url.PathEscape(opt.name)
		params := url.Values{}
		if opt.hasKey {
			params.Set("key", opt.key)
		} else {
			if opt.where != "" {
				params.Set("where", opt.where)
			}
			if opt.sort != "" {
				params.Set("sort", opt.sort)
			}
			if opt.limit > 0 {
				params.Set("limit", strconv.Itoa(opt.limit))
			}
		}
		if encoded := params.Encode(); encoded != "" {
			u += "?" + encoded
		}
		endpoint = u
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fail(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return fail(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return fail(err)
	}
	if res.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = res.Status
		}
		return fail(fmt.Errorf("service returned %d: %s", res.StatusCode, msg))
	}

	if opt.name == "" {
		var statuses []api.ViewStatus
		if err := json.Unmarshal(body, &statuses); err != nil {
			return fail(err)
		}
		return writeViewStatuses(statuses, opt.output, stdout, stderr)
	}
	if opt.hasKey {
		var resp struct {
			View  string         `json:"view"`
			Key   string         `json:"key"`
			Found bool           `json:"found"`
			Row   map[string]any `json:"row"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return fail(err)
		}
		return writeViewRow(opt.name, opt.key, resp.Row, resp.Found, opt.output, stdout, stderr)
	}
	var resp struct {
		View string           `json:"view"`
		Rows []map[string]any `json:"rows"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return fail(err)
	}
	return writeViewRows(opt.name, resp.Rows, opt.output, stdout, stderr)
}

func monitorBaseURL(address string) string {
	a := strings.TrimRight(strings.TrimSpace(address), "/")
	if !strings.Contains(a, "://") {
		a = "http://" + a
	}
	return a
}

func runOfflineMaterializeView(opt viewOptions, directory string, stdout, stderr io.Writer) int {
	fail := func(err error) int { fmt.Fprintln(stderr, "Error:", err); return 1 }
	path := flowFilePath(opt.file)
	prepared, err := api.PrepareProgram(context.Background(), []api.ProgramSource{{Name: path, Path: path}}, api.ProgramLimits{})
	if err != nil {
		return fail(err)
	}
	specs := prepared.Views()
	if len(specs) == 0 {
		return fail(fmt.Errorf("%s declares no views", path))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if opt.name == "" {
		statuses := make([]api.ViewStatus, 0, len(specs))
		for _, sp := range specs {
			if err := sp.Validate(); err != nil {
				return fail(err)
			}
			_, st, err := api.MaterializeViewFromDir(ctx, directory, sp)
			if err != nil {
				return fail(err)
			}
			statuses = append(statuses, st)
		}
		return writeViewStatuses(statuses, opt.output, stdout, stderr)
	}

	var spec *api.ViewSpec
	for i := range specs {
		if specs[i].Name == opt.name {
			spec = &specs[i]
			break
		}
	}
	if spec == nil {
		return fail(fmt.Errorf("view %q not found in %s", opt.name, path))
	}
	if err := spec.Validate(); err != nil {
		return fail(err)
	}
	rows, _, err := api.MaterializeViewFromDir(ctx, directory, *spec)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fail(fmt.Errorf("no message history in %s: the service records one when its configuration has channels.history", directory))
		}
		return fail(err)
	}
	return renderOfflineRows(opt, rows, stdout, stderr)
}

func runOfflineJournalView(opt viewOptions, directory string, stdout, stderr io.Writer, fail func(error) int) int {
	rowsByView, statuses, err := api.LoadViewsFromDir(directory)
	if err != nil {
		return fail(err)
	}
	if opt.name == "" {
		return writeViewStatuses(statuses, opt.output, stdout, stderr)
	}
	rows, ok := rowsByView[opt.name]
	if !ok {
		return fail(fmt.Errorf("view %q not found in %s (pass --file <flow.dil> to materialize a view from history)", opt.name, directory))
	}
	return renderOfflineRows(opt, rows, stdout, stderr)
}

func renderOfflineRows(opt viewOptions, rows []map[string]any, stdout, stderr io.Writer) int {
	fail := func(err error) int { fmt.Fprintln(stderr, "Error:", err); return 1 }
	if opt.hasKey {
		for _, r := range rows {
			if fmt.Sprint(r["key"]) == opt.key {
				return writeViewRow(opt.name, opt.key, r, true, opt.output, stdout, stderr)
			}
		}
		return writeViewRow(opt.name, opt.key, nil, false, opt.output, stdout, stderr)
	}
	filtered, err := api.QueryViewRows(rows, api.ViewQuery{Where: opt.where, Sort: opt.sort, Limit: opt.limit})
	if err != nil {
		return fail(err)
	}
	return writeViewRows(opt.name, filtered, opt.output, stdout, stderr)
}

func writeViewStatuses(statuses []api.ViewStatus, output string, stdout, stderr io.Writer) int {
	if statuses == nil {
		statuses = []api.ViewStatus{}
	}
	if output == "json" {
		return writeJSON(stdout, stderr, statuses)
	}
	if len(statuses) == 0 {
		fmt.Fprintln(stdout, "No views found.")
		return 0
	}
	rows := make([][]string, len(statuses))
	for i, s := range statuses {
		durable := "no"
		if s.Durable {
			durable = "yes"
		}
		caughtUp := "no"
		if s.CaughtUp {
			caughtUp = "yes"
		}
		rows[i] = []string{s.Name, s.Node, s.Mode, durable, count(int64(s.Keys)), count(s.Events), caughtUp}
	}
	fmt.Fprintln(stdout, renderTable(
		[]string{"NAME", "SOURCE", "MODE", "DURABLE", "KEYS", "EVENTS", "CAUGHT-UP"},
		rows,
		[]bool{false, false, false, false, true, true, false},
		nil,
	))
	return 0
}

func writeViewRow(viewName, key string, row map[string]any, found bool, output string, stdout, stderr io.Writer) int {
	if output == "json" {
		return writeJSON(stdout, stderr, struct {
			View  string         `json:"view"`
			Key   string         `json:"key"`
			Found bool           `json:"found"`
			Row   map[string]any `json:"row,omitempty"`
		}{View: viewName, Key: key, Found: found, Row: row})
	}
	if !found {
		fmt.Fprintf(stdout, "Key %q not found in view %s.\n", key, viewName)
		return 0
	}
	cols := viewColumns([]map[string]any{row})
	rows := make([][]string, 0, len(cols))
	for _, col := range cols {
		rows = append(rows, []string{col, formatViewCell(row[col])})
	}
	fmt.Fprintln(stdout, renderTable([]string{"FIELD", "VALUE"}, rows, nil, nil))
	return 0
}

func writeViewRows(viewName string, rows []map[string]any, output string, stdout, stderr io.Writer) int {
	if rows == nil {
		rows = []map[string]any{}
	}
	if output == "json" {
		return writeJSON(stdout, stderr, rows)
	}
	if len(rows) == 0 {
		fmt.Fprintf(stdout, "No rows in view %s.\n", viewName)
		return 0
	}
	cols := viewColumns(rows)
	headers := make([]string, len(cols))
	right := make([]bool, len(cols))
	for i, c := range cols {
		headers[i] = strings.ToUpper(c)
		if i > 0 {
			right[i] = columnIsNumeric(rows, c)
		}
	}
	tableRows := make([][]string, len(rows))
	for i, r := range rows {
		line := make([]string, len(cols))
		for j, c := range cols {
			line[j] = formatViewCell(r[c])
		}
		tableRows[i] = line
	}
	fmt.Fprintln(stdout, renderTable(headers, tableRows, right, nil))
	return 0
}

func viewColumns(rows []map[string]any) []string {
	seen := map[string]bool{}
	for _, r := range rows {
		for k := range r {
			if k != "key" {
				seen[k] = true
			}
		}
	}
	cols := []string{"key"}
	cols = append(cols, slices.Sorted(maps.Keys(seen))...)
	return cols
}

func columnIsNumeric(rows []map[string]any, col string) bool {
	anyVal := false
	for _, r := range rows {
		v := r[col]
		if v == nil {
			continue
		}
		anyVal = true
		switch v.(type) {
		case int, int64, float64, float32, json.Number:
		default:
			return false
		}
	}
	return anyVal
}

func formatViewCell(v any) string {
	switch x := v.(type) {
	case nil:
		return "-"
	case string:
		return x
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		if math.Trunc(x) == x && math.Abs(x) < 1e15 {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', 2, 64)
	case []any, map[string]any:
		if b, err := json.Marshal(x); err == nil {
			return string(b)
		}
		return fmt.Sprint(x)
	default:
		return fmt.Sprint(x)
	}
}
