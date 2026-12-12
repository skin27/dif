package cli

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"
	"time"

	"dif/api"
)

// Version is the version of dif: "dev" in a build from source, the release
// version in a release build, which sets it with
// -ldflags "-X dif/cli.Version=<version>".
var Version = "dev"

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
	{"FLOW MANAGEMENT", "group", "<list|stats|start|pause|resume|stop> [name] [--force]", "Manage and inspect integration groups", "Manages flows grouped by an integration declaration.\n  group list                   List integration groups and their flow counts\n  group stats [name]           Show message statistics per group or for one group\n  group start <name>           Start all flows in the group (consumers before producers)\n  group pause <name>           Pause all flows in the group\n  group resume <name>          Resume all paused flows in the group\n  group stop <name> [--force]  Stop external producers first, then internal consumers"},
	{"MESSAGING", "send", "<flow> [body]", "Send a message to a flow", "Sends the flow's configured message; with [body], that is its body.\nThe result is in the flow's log; use request to wait for the reply."},
	{"MESSAGING", "request", "<flow> [body]", "Send a message and show the reply", "Sends the flow's configured message, as send does, and shows the reply:\nthe message the flow ends with, the message at a setoneway step, or the reply a return step chose.\nWaits at most 30 seconds."},
	{"MONITORING", "list", "[state] [--group name]", "List flows and their state", "state is started, paused or stopped. With --group, list only flows in that integration group."},
	{"MONITORING", "ps", "[state] [--group name]", "Alias for list", "state is started, paused or stopped. With --group, list only flows in that integration group."},
	{"MONITORING", "stats", "[flow] [--group name]", "Show message statistics", "With [flow], show the details of one flow. With --group, show statistics for the flows in that integration group."},
	{"MONITORING", "status", "", "Show the message counts on one line", ""},
	{"MONITORING", "log", "<flow> [--lines n]", "Follow or display a flow's log", "Follows the log live; press Enter to stop.\nWith --lines, shows its last n lines."},
	{"MONITORING", "errors", "[flow] [--group name] [--last n] [--output text|json]", "List recent failures", "Lists the last failures (at most 1,000 are kept), oldest first: messages that failed and those an error handler handled, with the step, the error class, the handler that took it, how often the step was tried and the message id.\nWith [flow], only that flow's; with --group, only that integration group's; with --last, the last n. --output json adds the error text and the full message and correlation ids. No message bodies or headers are kept."},
	{"MONITORING", "history", "[message-id] [--dir path | --config file] [--at step | --state id | --blame path | --lineage id] [filters] [--output text|json]", "Show the recorded history of messages", "Reads the message history that a foreground service records when its configuration has channels.history, from the directory of its channels: --dir names that directory, --config (by default the file DIF_CONFIG names) the service configuration that has it. It reads beside the running service and after it has stopped.\n  history <message-id>                       What happened to a message: per execution its steps, and what each changed (--all: metadata too)\n  history <message-id> --at <step>           The message as it last left that step\n  history <message-id> --blame <field-path>  Trace which steps created, modified, or deleted a field (e.g. status or body.customer.segment)\n  history --lineage <id> [--format tree|mermaid|json]  Show the cross-flow execution DAG for a message or correlation id\n  history --state <id>                       The message as it was in a state; --output json shows the ids of the states\n  history [filters]                          The last transitions that match (--last n, default 20); without filters, the last exchanges\nFilters: --flow id, --step id, --status s (received, completed, routed, gathered, failed, caught, released, replayed, resumed, compensating, compensated, compensation.failed, exchange.completed, exchange.handled, exchange.failed, exchange.rolled_back or exchange.rollback_failed; repeatable), --correlation id, --since 15m|RFC 3339 time, --where key=value (the transitions that set a header or patched field to that value; a header a message came in with is on its first transition).\nThe history holds the headers and bodies of messages; credential headers are shown as ***. Flows loaded in this shell use in-memory channels and are not recorded."},
	{"MONITORING", "analytics", "[--dir path | --config file | --address host:port] [--flow id] [--since t] [--until t] [--by flow|step|hour|field] [--output text|json]", "Show operational analytics projected from message history", "Summarizes flow outcomes, step latency percentiles (avg/p50/p95/p99/max), error rates, hourly message volume, and field mutation counts from message history — never exposing message bodies or header values.\n  analytics --dir <path>                      Compute analytics offline from a channels directory\n  analytics --config <file>                   Read channels.directory from a service configuration (default DIF_CONFIG)\n  analytics --address host:port               Query GET /analytics on a running service's monitoring listener (default DIF_MONITOR_ADDRESS)\nFilters: --flow id, --since 15m|24h|RFC 3339, --until 15m|24h|RFC 3339, --by flow|step|hour|field, --output text|json."},
	{"MONITORING", "replay", "[message-id | --flow id (--status failed|handled | --incomplete)] [--from step | --state id] [--set k=v]... [--dry-run] --address host:port", "Replay messages of a running service from its message history", "Asks a foreground service (dif run) to continue messages from its message history (channels.history): a message is put together as it was in a state and enters its flow at a step, or after one. The steps before that point do not run again. The replay is a new execution of the same message, a branch of its history: dif history <message-id> shows the one that failed and the replay.\n  replay <message-id>                        One message, at the step that failed\n  replay <message-id> --from <step>          At that step, with the message as it was before it, the last time it went through it (--after: after it, as the step left it)\n  replay --state <id>                        From that state, after the step that made it; dif history --output json shows the ids\n  replay --flow <id> --status failed         Every message of the flow whose last execution failed (handled: those an error route handled)\n  replay --flow <id> --incomplete            Those whose execution was interrupted by a crash or a forced stop\nA set is narrowed with --step (the step that failed), --since and --until (15m, 24h or an RFC 3339 time) and --limit n (100; at most 1000). --flow says in which flow one message is replayed, when it failed in several.\n--set key=value and --unset key (both repeatable) change headers of the message before it continues, --body text replaces its body. --dry-run shows what would be replayed and from where, and replays nothing. --force replays one message although its last execution completed. --timeout 30s is how long the outcome of one message is waited for; a replay that takes longer goes on and is reported as pending.\nA message is skipped when its last execution completed or is still in progress, when a durable queue still holds it and delivers it again, and when its flow is not started. A step in a branch of a router continues to the end of that branch only.\n--address host:port is the monitoring listener of the service (--monitor-address; by default DIF_MONITOR_ADDRESS). The service takes replays only when it was started with DIF_REPLAY_TOKEN (or DIF_REPLAY_TOKEN_FILE) set, and this command sends the token it reads from that same variable; it is never an argument. The listener is plain HTTP: reach it over a private network, or give the URL of a TLS proxy in front of it as the address.\nExit code 1 when a message failed again or could not be replayed, or the service refused the request. In this shell, replay only says how to run it."},
	{"MONITORING", "rollback", "[message-id | --flow id --incomplete] [--to step] [--flow id] [--force] [--dry-run] --address host:port", "Roll back completed steps of a message using compensating routes", "Asks a foreground service (dif run) to walk a message's durable history backward and execute each completed step's compensate route using that step's exact historical output state. Steps already recorded as compensated are skipped automatically for crash-recovery idempotency.\n  rollback <message-id>                       Unwind all completed compensable steps in reverse order\n  rollback <message-id> --to <step>           Unwind steps after <step>, keeping <step> intact\n  rollback <message-id> --force               Roll back a message whose execution completed\n  rollback <message-id> --incomplete          Resume rollback for an interrupted execution\n  rollback --flow <id> --incomplete           Roll back all interrupted executions in a flow\n--dry-run shows which steps would be compensated without executing anything. --timeout 30s bounds waiting per message. --address host:port is the monitoring listener (default DIF_MONITOR_ADDRESS), authenticated with DIF_REPLAY_TOKEN (or DIF_REPLAY_TOKEN_FILE)."},
	{"MONITORING", "view", "[name] [--key k] [--where expr] [--sort field] [--limit n] [--dir path | --config file | --address host:port] [--file flow.dil] [--output text|json]", "Inspect and query materialized views", "Lists or queries declarative materialized views live against a running service (--address, authenticated with DIF_REPLAY_TOKEN), offline from a channels directory (--dir or --config), or by materializing a .dil view declaration on the fly from message history (--dir ... --file views.dil).\n  view                                        List views and their counts/status\n  view <name> --key <k>                       Look up a single row by key\n  view <name> --where \"total>=100\" --sort -total --limit 10   Filter, sort and limit rows\nIn the interactive shell, omitting --dir/--config/--address queries the live in-memory views of loaded flows."},
	{"DEVELOPMENT", "catalog", "[step] [--tier t] [--example [n]] [--docs dir]", "List available steps", "With [step], show its tier, description, capabilities, options and the titles of its examples.\n--tier core lists the steps to learn first; extended lists the others.\n--example [n] prints example n (default 1) of [step] as DIL text, nothing else, a flow with its own test: catalog content --example 1 > route.dil, then test route.dil.\n--docs dir writes one Markdown page per step and an index.md to dir (docs/steps in the repository); it overwrites only pages it generated.\n--output json carries everything, examples included."},
	{"DEVELOPMENT", "init", "<flow.json> [--template hello|timer|file|http] [--id name]", "Create a starter flow", "Refuses to overwrite an existing file. Default template: hello. File input moves to inbox/.done. The http template serves HTTPS on 127.0.0.1:9002 and needs security/server-identity.p12 and DIF_SERVER_IDENTITY_PASSWORD."},
	{"DEVELOPMENT", "validate", "<flow.json>... [--output text|json] [--strict]", "Validate flow structure, references and option schemas, and check the flow statically", "Offline validation does not construct processors. The static checks follow what is known about the message from step to step and report errors (every message fails at a step) and warnings; errors fail validation, warnings only with --strict. Expressions, processor-specific semantics and external resources are checked when loading a flow."},
	{"DEVELOPMENT", "explain", "[code]", "Explain a diagnostic code of validate", "Says what a code such as unknown-option or body-mismatch means and what to do about it. Without a code, lists the codes."},
	{"DEVELOPMENT", "describe", "<flow.json> [--output text|json]", "Describe steps, links, error handling, configuration and capabilities", "Groups include documents, imports, integrations and core references. Option values, URI paths and expression text are omitted to avoid exposing credentials. The capabilities list, per step, the addresses it can connect to or listen on, the files it can read or write and the environment variables it can read."},
	{"DEVELOPMENT", "diagram", "<file|dir>... [--level step|flow] [--flow id] [--format mermaid|markdown] [--output path]", "Draw flows as a Mermaid flowchart", "Draws the model that describe lists. --level step (the default) draws the steps of each flow: a shape per kind of step (source, action, router, sink), the rules of the links, a dashed link from a step to the error route of its catch, a node per error handler of the flow, and a box around the steps of a block. --level flow draws the flows of the program: a box per integration, a node per flow and a link per flowlink, service call, event source, queue or topic between two flows, and a dashed link per subscription to a step. At the step level a subscription is a dashed link from the step to the source that subscribes, when both flows are drawn in one chart.\n--flow draws one flow of the step level. --format mermaid writes one chart; markdown writes a heading and a chart per flow, ready for a Markdown page. Writes to the screen, or to a new file with --output: diagram never overwrites a file.\nOption values, expressions, URI paths, queue and topic names and file paths are never shown."},
	{"DEVELOPMENT", "convert", "<file> [--to dil|json|yaml|xml] [--output path]", "Convert a flow between DIL text, JSON, YAML and XML", "By default, .dil converts to JSON and .json/.yaml/.yml/.xml convert to DIL text; --to chooses the target format (dil, json, yaml or xml). Writes to the screen, or to a new file with --output: convert never overwrites a file. DIL text is described in docs/dil-language.md; its comments are not kept in JSON, YAML or XML."},
	{"DEVELOPMENT", "export", "<file|dir>... [--to camel-yaml|camel-xml] [--flow id] [--queue-scheme seda|jms] [--strict] [--output path]", "Transpile validated flows to Apache Camel YAML or XML", "Validates flows statically (schema checks, flow links and flowcheck) without constructing processors or decrypting ENC(...) secrets, then emits portable Apache Camel 4 YAML DSL (--to camel-yaml, default) or Camel XML DSL (--to camel-xml). Sensitive options and ENC(...) values are replaced with Camel property placeholders ({{...}}) and reported as warnings on stderr. --queue-scheme chooses seda (default), jms or activemq for queue, topic and deadletter steps. --flow exports a single flow. --strict fails if any step has no direct Camel mapping. Writes to stdout, or to a new file with --output: export never overwrites a file."},
	{"DEVELOPMENT", "test", "<file|dir>... [--output text|json]", "Run declarative flow tests hermetically", "Runs all test declarations in the specified files or directories under an empty capability sandbox. Live sources are bypassed, mocked steps are substituted without constructing real processors, and unmocked external steps are rejected."},
	{"DEVELOPMENT", "trace", "<flow|file> [body]", "Run a flow and show step-by-step message diffs", "In the shell: trace <flow> [body] traces a loaded flow.\nFrom the command line: dif trace <file> [--flow id] [--test name] [--body text] [--header k=v]... [--mock stepId=body]... [--mock-error stepId=msg]... [--output text|json] runs a flow file once (bypassing its live source) and prints per-step body and header diffs. With --test or --mock/--mock-error, execution runs hermetically under an empty capability sandbox."},
	{"DEVELOPMENT", "debug", "<flow|file> [options]", "Interactively step-debug a flow", "In the shell: debug <flow> [--break stepId]... [--break-on-error] [body] debugs a loaded flow.\nFrom the command line: dif debug <file> [--flow id] [--test name] [--break stepId]... [--break-on-error] [--body text] [--header k=v]... [--mock stepId=body]... [--mock-error stepId=msg]... runs a flow hermetically under an empty capability sandbox and pauses for interactive commands: next, continue, break, unbreak, breaks, print [body|headers|trail|all], where, eval, set body/header, help, quit."},
	{"DEVELOPMENT", "msg", "[body] [--header k=v]... [--clear]", "Inspect or edit the REPL scratch message", "Without arguments, displays the current scratch message used by eval and exec. Pass a body, --header k=v (repeatable), or --clear to reset it."},
	{"DEVELOPMENT", "eval", "<simple|map|xpath|jsonpath> <expression>", "Evaluate an expression against the scratch message", "Evaluates an expression in simple, map (difmap/1), xpath, or jsonpath against the scratch message without mutating it, and prints the value and its type."},
	{"DEVELOPMENT", "exec", "<dil-chain>", "Run an inline DIL step chain against the scratch message", "Compiles a .dil step chain (for example: setbody(language: \"simple\", expression: \"${uppercase(${body})}\") -> passthrough), runs it against the scratch message, and shows the resulting message and step-by-step trace."},
	{"DEVELOPMENT", "mcp", "[--root dir]", "Start the built-in MCP server over stdio", "Runs a Model Context Protocol (JSON-RPC 2.0) server on stdin/stdout exposing DIF's step catalog, compiler, static checks, capability auditor, hermetic test runner, and tracer to AI coding assistants.\nBy default only inline source inputs are allowed; pass --root dir to permit reading files strictly inside dir.\nRun from the command line: dif mcp [--root dir].\nA running service serves the same tools, on inline sources only, and tools that read its flows, errors and message history over HTTP with dif run --mcp-address; in gateway mode also tools that install, control and uninstall flows, unless --mcp-read-only; see docs/mcp.md."},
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
	b.WriteString("\nFlow filenames default to .json; the extension can be omitted. Explicit extensions are preserved (.dil, .json, .yaml, .yml, .xml).")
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
	case "load", "run", "init", "validate", "describe", "diagram", "convert", "export", "test", "trace", "debug":
		s += "\n\nFlow filenames default to .json: '" + c.name + " hello' uses hello.json. Explicit extensions are preserved (.dil, .json, .yaml, .yml, .xml)."
	}
	return s
}

// flowsText returns the flows as a table, for list and ps.
func flowsText(flows []api.FlowStatus, now time.Time, color bool) string {
	hasGroup := false
	for _, f := range flows {
		if f.Group != "" {
			hasGroup = true
			break
		}
	}
	rows := make([][]string, len(flows))
	for i, f := range flows {
		up := "-"
		if !f.Since.IsZero() {
			up = uptime(now.Sub(f.Since))
		}
		if hasGroup {
			rows[i] = []string{f.ID, cmp.Or(f.Group, "-"), status(f.State, color), count(f.Completed), count(f.Failed), up}
		} else {
			rows[i] = []string{f.ID, status(f.State, color), count(f.Completed), count(f.Failed), up}
		}
	}
	if hasGroup {
		return "FLOWS\n\n" +
			renderTable([]string{"ID", "GROUP", "STATUS", "COMPLETED", "FAILED", "UPTIME"}, rows, []bool{false, false, false, true, true}, nil) +
			"\n\n" + plural(len(flows), "flow")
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
