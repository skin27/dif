package cli

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"
	"time"

	"dif/api"
)

// Version is the version of dif.
const Version = "0.1.0"

// cmdDoc documents a command for help and for usage errors.
type cmdDoc struct {
	group, name, args, desc string
	detail                  string // shown by "help <command>"
}

var commands = []cmdDoc{
	{"FLOW MANAGEMENT", "load", "<flow.json>...", "Load flows without starting them", "Loads all integrations/flows and local imports in each file as a group. The flows stay stopped until started. Each flow logs to its own file in `logs`."},
	{"FLOW MANAGEMENT", "run", "<flow.json>...", "Load and start flows", "Loads each file and its local imports, then starts that group after all sources are ready."},
	{"FLOW MANAGEMENT", "start", "<flow>", "Start a stopped flow", "Starting a paused flow resumes it."},
	{"FLOW MANAGEMENT", "pause", "<flow>", "Pause a flow", "A paused flow takes no new messages until it is started or resumed."},
	{"FLOW MANAGEMENT", "resume", "<flow>", "Resume a paused flow", ""},
	{"FLOW MANAGEMENT", "stop", "<flow> [--force]", "Stop a flow", "The flow stops once its current message is done.\n--force stops it at once; that message may be lost."},
	{"MESSAGING", "send", "<flow> [body]", "Send a message to a flow", "Sends the flow's configured message; with [body], that is its body.\nThe result is in the flow's log; use request to wait for the reply."},
	{"MESSAGING", "request", "<flow> [body]", "Send a message and show the reply", "Sends the flow's configured message, as send does, and shows the reply:\nthe message the flow ends with, the message at a setoneway step, or the reply a return step chose.\nWaits at most 30 seconds."},
	{"MONITORING", "list", "[state]", "List flows and their state", "state is started, paused or stopped."},
	{"MONITORING", "ps", "[state]", "Alias for list", "state is started, paused or stopped."},
	{"MONITORING", "stats", "[flow]", "Show message statistics", "With [flow], show the details of one flow."},
	{"MONITORING", "status", "", "Show the message counts on one line", ""},
	{"MONITORING", "log", "<flow> [--lines n]", "Follow or display a flow's log", "Follows the log live; press Enter to stop.\nWith --lines, shows its last n lines."},
	{"MONITORING", "errors", "[flow] [--last n] [--output text|json]", "List recent failures", "Lists the last failures (at most 1,000 are kept), oldest first: messages that failed and those an error handler handled, with the step, the error class, the handler that took it, how often the step was tried and the message id.\nWith [flow], only that flow's; with --last, the last n. --output json adds the error text and the full message and correlation ids. No message bodies or headers are kept."},
	{"DEVELOPMENT", "catalog", "[step]", "List available steps", "With [step], show its description and options."},
	{"DEVELOPMENT", "init", "<flow.json> [--template hello|timer|file|http] [--id name]", "Create a starter flow", "Refuses to overwrite an existing file. Default template: hello. File input moves to inbox/.done. The http template serves HTTPS on 127.0.0.1:9002 and needs security/server-identity.p12 and DIF_SERVER_IDENTITY_PASSWORD."},
	{"DEVELOPMENT", "validate", "<flow.json>... [--output text|json] [--strict]", "Validate flow structure, references and option schemas, and check the flow statically", "Offline validation does not construct processors. The static checks follow what is known about the message from step to step and report errors (every message fails at a step) and warnings; errors fail validation, warnings only with --strict. Expressions, processor-specific semantics and external resources are checked when loading a flow."},
	{"DEVELOPMENT", "explain", "[code]", "Explain a diagnostic code of validate", "Says what a code such as unknown-option or body-mismatch means and what to do about it. Without a code, lists the codes."},
	{"DEVELOPMENT", "describe", "<flow.json> [--output text|json]", "Describe steps, links, error handling, configuration and capabilities", "Groups include documents, imports, integrations and core references. Option values, URI paths and expression text are omitted to avoid exposing credentials. The capabilities list, per step, the addresses it can connect to or listen on, the files it can read or write and the environment variables it can read."},
	{"DEVELOPMENT", "convert", "<file> [--to dil|json] [--output path]", "Convert a flow between DIL JSON and DIL text", "A .json file becomes DIL text, a .dil file DIL JSON; --to chooses the format. Writes to the screen, or to a new file with --output: convert never overwrites a file. DIL text is described in docs/dil-language.md; its comments are not kept in JSON."},
	{"DEVELOPMENT", "test", "<file|dir>... [--output text|json]", "Run declarative flow tests hermetically", "Runs all test declarations in the specified files or directories under an empty capability sandbox. Live sources are bypassed, mocked steps are substituted without constructing real processors, and unmocked external steps are rejected."},
	{"DEVELOPMENT", "trace", "<flow|file> [body]", "Run a flow and show step-by-step message diffs", "In the shell: trace <flow> [body] traces a loaded flow.\nFrom the command line: dif trace <file> [--flow id] [--body text] [--header k=v]... [--output text|json] runs a flow file once (bypassing its live source) and prints per-step body and header diffs."},
	{"DEVELOPMENT", "msg", "[body] [--header k=v]... [--clear]", "Inspect or edit the REPL scratch message", "Without arguments, displays the current scratch message used by eval and exec. Pass a body, --header k=v (repeatable), or --clear to reset it."},
	{"DEVELOPMENT", "eval", "<simple|map|xpath|jsonpath> <expression>", "Evaluate an expression against the scratch message", "Evaluates an expression in simple, map (difmap/1), xpath, or jsonpath against the scratch message without mutating it, and prints the value and its type."},
	{"DEVELOPMENT", "exec", "<dil-chain>", "Run an inline DIL step chain against the scratch message", "Compiles a .dil step chain (for example: setbody(language: \"simple\", expression: \"${uppercase(${body})}\") -> passthrough), runs it against the scratch message, and shows the resulting message and step-by-step trace."},
	{"SYSTEM", "version", "[--output text|json]", "Show version and build information", "Includes revision, Go version and platform."},
	{"SYSTEM", "completion", "[command line]", "Suggest commands and arguments", "Examples: completion, completion val, completion init --template t, completion catalog pass. Lists suggestions without running a command."},
	{"SYSTEM", "help", "[command]", "Show this help", ""},
	{"SYSTEM", "exit", "", "Stop all flows and exit", "Ctrl+C does the same."},
}

func findCommand(name string) (cmdDoc, bool) {
	for _, c := range commands {
		if c.name == name {
			return c, true
		}
	}
	return cmdDoc{}, false
}

// usageLine returns the command with its arguments, such as "stop <flow> [--force]".
func (c cmdDoc) usageLine() string {
	return strings.TrimSpace(c.name + " " + c.args)
}

// helpText returns the overview of all commands.
func helpText() string {
	w := 0 // one column width for all groups
	for _, c := range commands {
		w = max(w, len(c.usageLine()))
	}
	var b strings.Builder
	b.WriteString("DIF COMMANDS\n")
	group := ""
	for _, c := range commands {
		if c.group != group {
			group = c.group
			b.WriteString("\n" + group + "\n")
		}
		fmt.Fprintf(&b, "  %-*s   %s\n", w, c.usageLine(), c.desc)
	}
	b.WriteString("\nFLOW STATE\n")
	b.WriteString(indent(renderTable(nil, [][]string{
		{"started", "Flow is processing messages"},
		{"paused", "Flow is loaded but takes no new messages"},
		{"stopped", "Flow is loaded but not running"},
	}, nil, nil), "  "))
	b.WriteString("\n\n<flow> is the flow id from the DIL file. Use 'help <command>' for details.")
	b.WriteString("\nFlow filenames default to .json; the extension can be omitted. A .dil file is DIL text.")
	b.WriteString("\nStart this shell by running dif.exe without arguments (PowerShell: .\\dif.exe).\nTry: init hello.json, validate hello.json, describe hello.json, run hello.json, request hello.")
	return b.String()
}

// commandHelp returns the help of one command.
func commandHelp(c cmdDoc) string {
	s := "Usage:\n  " + c.usageLine() + "\n\n" + c.desc + "."
	if c.detail != "" {
		s += "\n\n" + c.detail
	}
	switch c.name {
	case "load", "run", "init", "validate", "describe", "convert", "test", "trace":
		s += "\n\nFlow filenames default to .json: '" + c.name + " hello' uses hello.json. Explicit extensions are preserved; a .dil file is DIL text."
	}
	return s
}

// flowsText returns the flows as a table, for list and ps.
func flowsText(flows []api.FlowStatus, now time.Time, color bool) string {
	rows := make([][]string, len(flows))
	for i, f := range flows {
		up := "-"
		if !f.Since.IsZero() {
			up = uptime(now.Sub(f.Since))
		}
		rows[i] = []string{f.ID, status(f.State, color), count(f.Completed), count(f.Failed), up}
	}
	return "FLOWS\n\n" +
		renderTable([]string{"ID", "STATUS", "COMPLETED", "FAILED", "UPTIME"}, rows, []bool{false, false, true, true}, nil) +
		"\n\n" + plural(len(flows), "flow")
}

// statsText returns the message statistics of the flows, with a total.
func statsText(flows []api.FlowStatus) string {
	rows := make([][]string, len(flows))
	var completed, failed int64
	for i, f := range flows {
		rows[i] = []string{f.ID, count(f.Completed), count(f.Failed), count(f.Completed + f.Failed)}
		completed += f.Completed
		failed += f.Failed
	}
	return "DIF MESSAGE STATISTICS\n\n" + renderTable(
		[]string{"FLOW", "COMPLETED", "FAILED", "TOTAL"}, rows, []bool{false, true, true, true},
		[]string{"TOTAL", count(completed), count(failed), count(completed + failed)})
}

// flowStatsText returns the statistics of one flow.
func flowStatsText(f api.FlowStatus, now time.Time, color bool) string {
	started, up := "-", "-"
	if !f.Since.IsZero() {
		started, up = f.Since.Format(time.DateTime), uptime(now.Sub(f.Since))
	}
	return "FLOW: " + f.ID + "\n\n" + renderTable(nil, [][]string{
		{"Status", status(f.State, color)},
		{"Completed", count(f.Completed)},
		{"Failed", count(f.Failed)},
		{"Total", count(f.Completed + f.Failed)},
		{"Started", started},
		{"Uptime", up},
	}, nil, nil)
}

// catalogText returns the steps as a table.
func catalogText(steps []api.StepInfo) string {
	rows := make([][]string, len(steps))
	for i, s := range steps {
		rows[i] = []string{s.Name, strings.ToUpper(s.Kind), cmp.Or(s.Pattern, "-"), shorten(firstSentence(s.Description), 60)}
	}
	return "DIF STEP CATALOG\n\n" + renderTable([]string{"NAME", "TYPE", "PATTERN", "DESCRIPTION"}, rows, nil, nil) +
		"\n\n" + plural(len(steps), "step")
}

// stepText returns the description and options of a step.
func stepText(s api.StepInfo) string {
	text := "STEP: " + s.Name + "\nTYPE: " + strings.ToUpper(s.Kind) + "\n"
	if s.Pattern != "" {
		text += "PATTERN: " + s.Pattern + "\n"
	}
	if x := exchangeText(s); x != "" {
		text += "EXCHANGE: " + x + "\n"
	}
	text += "\n" + s.Description + "\n\nOptions:"
	if len(s.Options) == 0 {
		return text + " none"
	}
	rows := make([][]string, len(s.Options))
	for i, o := range s.Options {
		def, req := "-", "no"
		switch {
		case o.Default == "":
			def = `""`
		case o.Default != nil:
			def = fmt.Sprint(o.Default)
		}
		if o.Required {
			req = "yes"
		}
		rows[i] = []string{o.Name, o.Type, def, req, o.Description}
	}
	return text + "\n" + indent(renderTable([]string{"NAME", "TYPE", "DEFAULT", "REQUIRED", "DESCRIPTION"}, rows, nil, nil), "  ")
}

// exchangeText says which exchanges a step supports as an endpoint: the
// default first, marked so when the flow chooses one with the option exchange,
// or the sender's choice when it supports both without it. "" when the step
// declares none.
func exchangeText(s api.StepInfo) string {
	if len(s.Exchanges) == 0 {
		return ""
	}
	if len(s.Exchanges) == 1 {
		return s.Exchanges[0]
	}
	for _, o := range s.Options {
		if o.Name == "exchange" {
			return s.Exchanges[0] + " (default), " + strings.Join(s.Exchanges[1:], ", ") + "; option exchange"
		}
	}
	return strings.Join(s.Exchanges, ", ") + " (the sender's choice)"
}

// codesText returns the diagnostic codes as a table, with the first line of
// their explanation.
func codesText() string {
	codes := api.DiagnosticCodes()
	rows := make([][]string, len(codes))
	for i, c := range codes {
		text, _ := api.ExplainDiagnostic(c)
		first, _, _ := strings.Cut(text, "\n")
		rows[i] = []string{c, first}
	}
	return "DIAGNOSTIC CODES\n\n" + renderTable([]string{"CODE", "MEANING"}, rows, nil, nil) +
		"\n\nUse 'explain <code>' for what to do about one."
}

func count(n int64) string { return strconv.FormatInt(n, 10) }
