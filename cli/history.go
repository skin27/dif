package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"dif/api"
	"dif/internal/history"
	"dif/internal/redact"
	"dif/message"
)

// historyDefaultLast is how many transitions a search of the history lists.
const historyDefaultLast = 20

// historyValueWidth is how much of a value a timeline shows.
const historyValueWidth = 48

// runHistoryUtility executes `dif history`: it reads the message history in
// the directory of a service's channels, beside the service or after it, and
// shows what happened to a message (a timeline), a message as it was in a
// state or as it left a step, or the transitions that match a search.
func runHistoryUtility(args []string, stdout, stderr io.Writer) int {
	doc, _ := findCommand("history")
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, commandHelp(doc)) }
	var (
		dir, config, state, at, since string
		blame, lineage, format        string
		output                        = "text"
		last                          = 0
		all                           bool
		statuses                      []string
		f                             api.HistoryFilter
	)
	fs.StringVar(&dir, "dir", "", "The directory of the service's channels (channels.directory)")
	fs.StringVar(&config, "config", "", "The service configuration, for its channels.directory")
	fs.StringVar(&f.CorrelationID, "correlation", "", "Transitions of the messages with this correlation id")
	fs.StringVar(&f.Flow, "flow", "", "Transitions in this flow")
	fs.StringVar(&f.Step, "step", "", "Transitions at this step")
	fs.Func("status", "Transitions with this status, such as failed (repeatable)", func(v string) error {
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				statuses = append(statuses, s)
			}
		}
		return nil
	})
	fs.StringVar(&since, "since", "", "Transitions since: 15m, 24h or an RFC 3339 time")
	fs.Func("where", "Transitions that set a header to a value, as key=value (repeatable)", func(v string) error {
		key, value, ok := strings.Cut(v, "=")
		if key = strings.TrimSpace(key); !ok || key == "" {
			return fmt.Errorf("where %q must be key=value", v)
		}
		if f.Where == nil {
			f.Where = map[string]string{}
		}
		f.Where[key] = value
		return nil
	})
	fs.StringVar(&state, "state", "", "Show the message as it was in this state")
	fs.StringVar(&at, "at", "", "Show the message as it last left this step")
	fs.StringVar(&blame, "blame", "", "Trace which steps created, changed, or deleted a field path (e.g. body.customer.segment)")
	fs.StringVar(&lineage, "lineage", "", "Show the cross-flow execution lineage graph for a message or correlation id")
	fs.StringVar(&format, "format", "", "Output format for --lineage: tree, mermaid, or json")
	fs.IntVar(&last, "last", 0, "How many transitions a search lists (default 20)")
	fs.BoolVar(&all, "all", false, "Show metadata too")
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
	case output != "text" && output != "json":
		return bad("--output must be text or json")
	case len(positionals) > 1:
		return bad("expected at most one message id")
	case last < 0:
		return bad("--last must be a positive number")
	case state != "" && (at != "" || blame != "" || lineage != "" || len(positionals) > 0):
		return bad("--state names a state by itself; leave out the message id and --at")
	case at != "" && (len(positionals) == 0 || blame != "" || lineage != ""):
		return bad("--at needs a message id: history <message-id> --at <step>")
	case blame != "" && lineage != "":
		return bad("use either --blame or --lineage, not both")
	case blame != "" && len(positionals) == 0 && f.CorrelationID == "":
		return bad("--blame needs a message id or --correlation: history <id> --blame <field-path>")
	case lineage != "" && len(positionals) > 0:
		return bad("--lineage takes the message or correlation id as its value")
	case format != "" && lineage == "":
		return bad("--format is only used with --lineage")
	case format != "" && format != "tree" && format != "mermaid" && format != "json":
		return bad("--format must be tree, mermaid, or json")
	}
	f.Status = statuses
	if since != "" {
		t, err := history.ParseSince(since, time.Now())
		if err != nil {
			return bad("--since must be a duration such as 15m or an RFC 3339 time")
		}
		f.Since = t
	}
	directory, err := historyDirectory(dir, config)
	if err != nil {
		return bad(err.Error())
	}
	reader, err := api.OpenHistory(directory)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fail(fmt.Errorf("no message history in %s: the service records one when its configuration has channels.history", directory))
		}
		return fail(err)
	}
	ctx := context.Background()
	view := historyView{out: stdout, all: all, json: output == "json"}

	switch {
	case state != "":
		st, err := reader.Message(state)
		if err != nil {
			return fail(historyError(err, "state "+state))
		}
		return view.state(st, stderr)
	case lineage != "":
		lf := f
		lf.MessageID = lineage
		graph, err := reader.Lineage(ctx, lf)
		if err != nil {
			return fail(historyError(err, "lineage "+lineage))
		}
		if len(graph.Nodes) == 0 {
			lf = f
			lf.CorrelationID = lineage
			graph, err = reader.Lineage(ctx, lf)
			if err != nil {
				return fail(historyError(err, "lineage "+lineage))
			}
		}
		if len(graph.Nodes) == 0 {
			return fail(fmt.Errorf("no history of %s in %s", lineage, directory))
		}
		lineageFmt := format
		if lineageFmt == "" {
			if output == "json" {
				lineageFmt = "json"
			} else {
				lineageFmt = "tree"
			}
		}
		return view.lineage(graph, lineageFmt, stderr)
	case blame != "":
		targetID := f.CorrelationID
		if len(positionals) == 1 {
			targetID = positionals[0]
		}
		entries, err := reader.Blame(ctx, targetID, blame)
		if err != nil {
			return fail(historyError(err, "blame "+targetID))
		}
		if len(entries) == 0 {
			return fail(fmt.Errorf("no changes to %q found for %s in %s", blame, targetID, directory))
		}
		return view.blame(blame, entries, stderr)
	case len(positionals) == 1:
		f.MessageID = positionals[0]
		f.Changes = true
		list, err := reader.Timeline(ctx, f)
		if err != nil {
			return fail(historyError(err, "message "+f.MessageID))
		}
		if len(list) == 0 {
			return fail(fmt.Errorf("no history of message %s in %s", f.MessageID, directory))
		}
		if at == "" {
			return view.timeline(f.MessageID, list, stderr)
		}
		var left *api.HistoryTransition
		var other string
		for i, tr := range list {
			if tr.Step != at || tr.MessageID != f.MessageID {
				continue
			}
			if tr.Output() {
				left = &list[i]
			} else if !tr.End() {
				other = fmt.Sprintf(" (it %s there: --state %s shows it as it was then)", tr.Status, tr.ID)
			}
		}
		if left == nil {
			return fail(fmt.Errorf("message %s did not leave step %q%s", f.MessageID, at, other))
		}
		st, err := reader.Message(left.ID)
		if err != nil {
			return fail(historyError(err, "state "+left.ID))
		}
		return view.state(st, stderr)
	}
	if last == 0 {
		last = historyDefaultLast
	}
	if f.CorrelationID == "" && f.Flow == "" && f.Step == "" && len(f.Status) == 0 && len(f.Where) == 0 {
		// Nothing asked for: the exchanges, one line per message.
		f.Status = []string{
			history.StatusExchangeCompleted, history.StatusExchangeHandled, history.StatusExchangeFailed,
			history.StatusExchangeRolledBack, history.StatusExchangeRollbackFailed,
		}
	}
	list, err := reader.Last(ctx, f, last)
	if err != nil {
		return fail(historyError(err, "the history"))
	}
	return view.search(list, stderr)
}

// historyDirectory returns the channels directory to read: dir, or that of
// the service configuration config, by default the one DIF_CONFIG names.
func historyDirectory(dir, config string) (string, error) {
	if dir != "" {
		if config != "" {
			return "", errors.New("give --dir or --config, not both")
		}
		return dir, nil
	}
	if config == "" {
		config = os.Getenv("DIF_CONFIG")
	}
	if config == "" {
		return "", errors.New("which history? give --dir, the channels.directory of the service, or --config, its configuration")
	}
	data, err := os.ReadFile(config)
	if err != nil {
		return "", fmt.Errorf("read service configuration: %w", err)
	}
	// Only the directory is read: the rest of the configuration is the service's.
	var c struct {
		Channels struct {
			Directory string `json:"directory"`
		} `json:"channels"`
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return "", fmt.Errorf("service configuration %s: %w", config, err)
	}
	if c.Channels.Directory == "" {
		return "", fmt.Errorf("service configuration %s has no channels.directory", config)
	}
	return c.Channels.Directory, nil
}

func historyError(err error, what string) error {
	switch {
	case errors.Is(err, api.ErrHistoryExpired):
		return fmt.Errorf("%s is older than the history that is kept", what)
	case errors.Is(err, api.ErrHistoryNotFound):
		return fmt.Errorf("%s is not in the history", what)
	}
	return err
}

// historyView prints what dif history found.
type historyView struct {
	out  io.Writer
	all  bool // metadata too
	json bool
}

// timeline prints the executions of a message: per execution a line with its
// outcome, then a line per transition with what it changed.
func (v historyView) timeline(messageID string, list []api.HistoryTransition, stderr io.Writer) int {
	if v.json {
		return writeJSON(v.out, stderr, list)
	}
	var execs []string
	byExec := map[string][]api.HistoryTransition{}
	for _, tr := range list {
		if _, ok := byExec[tr.Exec]; !ok {
			execs = append(execs, tr.Exec)
		}
		byExec[tr.Exec] = append(byExec[tr.Exec], tr)
	}
	bodies := map[string]int64{} // the size of the body in every state, -1 when unknown
	for i, exec := range execs {
		steps := byExec[exec]
		if i > 0 {
			fmt.Fprintln(v.out)
		}
		first, end := steps[0], steps[len(steps)-1]
		outcome := "IN FLIGHT (or interrupted)"
		switch end.Status {
		case history.StatusExchangeCompleted:
			outcome = "COMPLETED"
		case history.StatusExchangeHandled:
			outcome = "HANDLED at " + end.Step
		case history.StatusExchangeFailed:
			outcome = "FAILED"
			if end.Step != "" {
				outcome += " at " + end.Step
			}
		case history.StatusExchangeRolledBack:
			outcome = "ROLLED BACK"
			if end.Step != "" {
				outcome += " (failed at " + end.Step + ")"
			}
		case history.StatusExchangeRollbackFailed:
			outcome = "ROLLBACK FAILED"
			if end.Step != "" {
				outcome += " (failed at " + end.Step + ")"
			}
		}
		flow := "flow " + first.Flow
		if first.Version != "" {
			flow += " v" + first.Version
		}
		fmt.Fprintf(v.out, "message %s   %s   %s   %s\n", messageID, flow, outcome, first.Time.Format("2006-01-02"))
		rows := make([][]string, len(steps))
		for j, tr := range steps {
			rows[j] = []string{tr.Time.Format("15:04:05.000"), tr.Status, tr.Step, v.detail(tr, bodies)}
		}
		fmt.Fprintln(v.out, renderTable(nil, rows, nil, nil))
	}
	return 0
}

// detail says what a transition did, on one line.
func (v historyView) detail(tr api.HistoryTransition, bodies map[string]int64) string {
	var parts []string
	switch {
	case tr.Status == history.StatusReplayed || tr.Status == history.StatusResumed:
		// The first transition of an execution that continues another one:
		// at the step, or (link 0) after it, from the state that is its parent.
		from := "from state " + tr.Parent
		if tr.Parent == "" {
			from = "from a message without a state"
		}
		if tr.Link >= 0 {
			from = "after the step, " + from
		}
		parts = append(parts, from)
		if tr.Note != "" {
			parts = append(parts, tr.Note)
		}
	case tr.Status == history.StatusCompensating:
		if len(tr.Joins) > 0 {
			parts = append(parts, "from state "+tr.Joins[0])
		}
		if tr.Note != "" {
			parts = append(parts, tr.Note)
		} else if tr.Handler != "" {
			parts = append(parts, tr.Handler)
		}
	case tr.Status == history.StatusCompensated:
		if tr.Note != "" {
			parts = append(parts, tr.Note)
		}
		parts = append(parts, "in "+durationText(tr.Duration))
	case tr.Link >= 0:
		parts = append(parts, fmt.Sprintf("link %d", tr.Link))
	}
	if tr.Status == history.StatusCaught && tr.Handler != "" {
		parts = append(parts, "by "+tr.Handler)
	}
	if len(tr.Joins) > 0 && tr.Status != history.StatusCompensating && tr.Status != history.StatusCompensated && tr.Status != history.StatusCompensationFailed {
		parts = append(parts, plural(len(tr.Joins), "joined state"))
	}
	if tr.Error != "" && !tr.End() {
		text := shorten(firstLine(tr.Error), 80)
		if tr.Attempts > 1 {
			text += fmt.Sprintf(" (%d attempts)", tr.Attempts)
		}
		parts = append(parts, text)
	}
	if tr.End() {
		if tr.Note != "" {
			parts = append(parts, tr.Note)
		}
		parts = append(parts, "in "+durationText(tr.Duration))
	}
	before, known := bodies[tr.Parent]
	if !known {
		before = -1
	}
	now := before
	var changes []string
	headers := 0
	for _, c := range tr.Changes {
		if c.Key == message.Body && c.Op == history.OpSet {
			now = valueSize(c)
		}
		if tr.Snapshot {
			if c.Key != message.Body && !message.IsMetadata(c.Key) {
				headers++
			}
			continue
		}
		if message.IsMetadata(c.Key) && !v.all {
			continue
		}
		changes = append(changes, changeText(c, before))
	}
	bodies[tr.ID] = now
	if tr.Snapshot {
		parts = append(parts, fmt.Sprintf("snapshot (body %s, %s)", sizeText(now), plural(headers, "header")))
	}
	if tr.Detached {
		parts = append(parts, "detached")
	}
	return strings.Join(append(parts, changes...), "; ")
}

// changeText is one change as text, such as: set status = "validated".
func changeText(c api.HistoryChange, bodyBefore int64) string {
	switch {
	case c.Op == history.OpDelete:
		return "delete " + c.Key
	case c.Omitted != "":
		return fmt.Sprintf("%s %s (not stored: %s, %s)", c.Op, c.Key, c.Omitted, sizeText(c.Size))
	case c.Op == history.OpPatch:
		parts := make([]string, 0, len(c.Patch))
		for _, op := range c.Patch {
			switch {
			case op.Op == history.OpDelete:
				parts = append(parts, "delete "+op.Path)
			case isSensitiveFieldPath(c.Key + "." + op.Path):
				parts = append(parts, op.Path+" = ***")
			default:
				parts = append(parts, fmt.Sprintf("%s = %s", op.Path, compactValue(op.Value)))
			}
		}
		return fmt.Sprintf("patch %s (%s)", c.Key, strings.Join(parts, ", "))
	case c.Key == message.Body:
		if bodyBefore >= 0 {
			return fmt.Sprintf("set body (%s -> %s)", sizeText(bodyBefore), sizeText(valueSize(c)))
		}
		return fmt.Sprintf("set body (%s)", sizeText(valueSize(c)))
	case redact.IsCredentialHeader(c.Key):
		return c.Op + " " + c.Key + " = ***"
	case c.Op == history.OpAppend:
		return fmt.Sprintf("append %s += %s", c.Key, compactValue(c.Value))
	}
	return fmt.Sprintf("set %s = %s", c.Key, compactValue(c.Value))
}

func isSensitiveFieldPath(path string) bool {
	if redact.IsCredentialHeader(path) {
		return true
	}
	for _, seg := range strings.Split(path, ".") {
		if redact.IsCredentialHeader(seg) {
			return true
		}
	}
	return false
}

// blame prints field-level provenance entries.
func (v historyView) blame(fieldPath string, entries []api.HistoryBlameEntry, stderr io.Writer) int {
	if v.json {
		return writeJSON(v.out, stderr, entries)
	}
	sensitive := isSensitiveFieldPath(fieldPath)
	fmtVal := func(val any) string {
		if sensitive {
			return "***"
		}
		return compactValue(val)
	}
	rows := make([][]string, len(entries))
	for i, e := range entries {
		var val string
		switch {
		case e.Op == history.OpDelete:
			val = fmt.Sprintf("(was %s)", fmtVal(e.Before))
		case e.Before != nil:
			val = fmt.Sprintf("%s -> %s", fmtVal(e.Before), fmtVal(e.After))
		default:
			val = fmtVal(e.After)
		}
		rows[i] = []string{e.Time.Format("15:04:05.000"), e.Flow, e.Step, e.Op, val}
	}
	fmt.Fprintln(v.out, renderTable([]string{"TIME", "FLOW", "STEP", "OP", "VALUE"}, rows, nil, nil))
	return 0
}

// lineage prints a cross-flow execution DAG as tree, mermaid, or json.
func (v historyView) lineage(graph api.HistoryLineageGraph, format string, stderr io.Writer) int {
	switch format {
	case "json":
		return writeJSON(v.out, stderr, graph)
	case "mermaid":
		fmt.Fprint(v.out, graph.FormatMermaid())
		return 0
	default:
		fmt.Fprintln(v.out, graph.FormatTree())
		return 0
	}
}

// compactValue is a value on one line, cut to what a timeline has room for.
func compactValue(v any) string {
	s := formatFullValue(v)
	if utf8.RuneCountInString(s) > historyValueWidth {
		s = string([]rune(s)[:historyValueWidth-1]) + "…"
	}
	return s
}

// valueSize is the size of the value of a change in bytes: of a text or
// bytes as they are, of anything else as JSON; -1 when it was not stored and
// its size is not known.
func valueSize(c api.HistoryChange) int64 {
	if c.Omitted != "" {
		if c.Size > 0 {
			return c.Size
		}
		return -1
	}
	switch x := c.Value.(type) {
	case nil:
		return 0
	case string:
		return int64(len(x))
	case []byte:
		return int64(len(x))
	}
	b, _ := json.Marshal(c.Value)
	return int64(len(b))
}

func sizeText(n int64) string {
	switch {
	case n < 0:
		return "size unknown"
	case n < 10000:
		return fmt.Sprintf("%d B", n)
	case n < 10000<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}

// durationText is how long an exchange took, to the millisecond.
func durationText(d time.Duration) string {
	if d < time.Millisecond {
		return "under 1ms"
	}
	return d.Round(time.Millisecond).String()
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// search prints transitions as a table, one line each.
func (v historyView) search(list []api.HistoryTransition, stderr io.Writer) int {
	if v.json {
		if list == nil {
			list = []api.HistoryTransition{}
		}
		return writeJSON(v.out, stderr, list)
	}
	if len(list) == 0 {
		fmt.Fprintln(v.out, "No transitions found.")
		return 0
	}
	rows := make([][]string, len(list))
	for i, tr := range list {
		detail := shorten(firstLine(tr.Error), 60)
		if tr.Error != "" && tr.Attempts > 1 {
			detail += fmt.Sprintf(" (%d attempts)", tr.Attempts)
		}
		if tr.Error == "" && tr.End() {
			detail = durationText(tr.Duration)
		}
		rows[i] = []string{tr.Time.Format("2006-01-02 15:04:05"), tr.MessageID, tr.Flow, tr.Step, tr.Status, detail}
	}
	fmt.Fprintln(v.out, renderTable([]string{"TIME", "MESSAGE-ID", "FLOW", "STEP", "STATUS", "DETAIL"}, rows, nil, nil))
	fmt.Fprintf(v.out, "\n%s. 'history <message-id>' shows what happened to a message.\n", plural(len(list), "transition"))
	return 0
}

// state prints a message as it was in a state.
func (v historyView) state(st api.HistoryState, stderr io.Writer) int {
	tr := st.Transition
	if v.json {
		tr.Changes = nil // the message says it all
		return writeJSON(v.out, stderr, struct {
			State      string                `json:"state"`
			Transition api.HistoryTransition `json:"transition"`
			Message    map[string]any        `json:"message"`
			Incomplete []string              `json:"incomplete,omitempty"`
		}{tr.ID, tr, readableMessage(st.Message, v.all), st.Incomplete})
	}
	flow := "flow " + tr.Flow
	if tr.Version != "" {
		flow += " v" + tr.Version
	}
	fmt.Fprintf(v.out, "state %s   %s   %s   %s\n", tr.ID, flow, strings.TrimSpace(tr.Status+" "+tr.Step), tr.Time.Format("2006-01-02 15:04:05.000"))
	fmt.Fprintf(v.out, "message %s\n", tr.MessageID)
	if len(st.Incomplete) > 0 {
		fmt.Fprintf(v.out, "not stored (too large, or of a type the history cannot store): %s\n", strings.Join(st.Incomplete, ", "))
	}
	section := func(title string, values map[string]any, show func(string, any) string) {
		if len(values) == 0 {
			return
		}
		fmt.Fprintf(v.out, "\n%s\n", title)
		var rows [][]string
		for _, k := range slices.Sorted(maps.Keys(values)) {
			rows = append(rows, []string{k, show(k, values[k])})
		}
		fmt.Fprintln(v.out, indent(renderTable(nil, rows, nil, nil), "  "))
	}
	section("HEADERS", userHeadersOf(st.Message), formatRedactedHeaderValue)
	if v.all {
		metadata := map[string]any{}
		for k, val := range st.Message {
			if message.IsMetadata(k) {
				metadata[k] = val
			}
		}
		section("METADATA", metadata, func(k string, val any) string {
			if k == message.Inbound {
				return "(the headers as they came in; --output json shows them)"
			}
			return formatFullValue(val)
		})
	}
	if _, ok := st.Message[message.Body]; ok {
		fmt.Fprintf(v.out, "\nBODY\n%s\n", formatDebugBody(st.Message[message.Body]))
	}
	return 0
}

// readableMessage is m for JSON: bytes that are text as text, and without
// metadata unless all.
func readableMessage(m api.Message, all bool) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		if message.IsMetadata(k) && !all {
			continue
		}
		if b, ok := v.([]byte); ok && utf8.Valid(b) {
			v = string(b)
		}
		out[k] = v
	}
	return out
}

// historyStatuses are the statuses of a transition, for completion.
var historyStatuses = []string{
	history.StatusReceived, history.StatusReleased, history.StatusCompleted, history.StatusRouted, history.StatusGathered,
	history.StatusFailed, history.StatusCaught, history.StatusReplayed, history.StatusResumed,
	history.StatusCompensating, history.StatusCompensated, history.StatusCompensationFailed,
	history.StatusExchangeCompleted, history.StatusExchangeHandled, history.StatusExchangeFailed,
	history.StatusExchangeRolledBack, history.StatusExchangeRollbackFailed,
}
