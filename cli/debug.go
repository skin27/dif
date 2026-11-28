package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"dif/api"
	"dif/engine"
	"dif/message"
)

// debugCredentialHeaders mirrors steps/impl/log_action.go so credential header
// values are always masked as *** in debugger output and diffs.
var debugCredentialHeaders = map[string]bool{
	"authorization":       true,
	"proxy-authorization": true,
	"cookie":              true,
	"set-cookie":          true,
	"x-api-key":           true,
	"api-key":             true,
	"x-auth-token":        true,
	"x-access-token":      true,
	"x-csrf-token":        true,
	"x-xsrf-token":        true,
}

func isCredentialHeader(name string) bool {
	return debugCredentialHeaders[strings.ToLower(strings.TrimSpace(name))]
}

func parseMockBodyFlag(raw string) (api.DebugMock, error) {
	step, body, ok := strings.Cut(raw, "=")
	step = strings.TrimSpace(step)
	if !ok || step == "" {
		return api.DebugMock{}, fmt.Errorf("mock %q must be stepId=body", raw)
	}
	return api.DebugMock{Step: step, Body: body, HasBody: true}, nil
}

func parseMockErrorFlag(raw string) (api.DebugMock, error) {
	step, errMsg, ok := strings.Cut(raw, "=")
	step = strings.TrimSpace(step)
	if !ok || step == "" || errMsg == "" {
		return api.DebugMock{}, fmt.Errorf("mock-error %q must be stepId=message", raw)
	}
	return api.DebugMock{Step: step, Error: errMsg}, nil
}

// runDebugUtility executes:
// dif debug <file> [--flow id] [--test name] [--break stepId]... [--break-on-error]
//
//	[--body text] [--header k=v]... [--mock stepId=body]... [--mock-error stepId=msg]...
func runDebugUtility(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	doc, _ := findCommand("debug")
	fs := flag.NewFlagSet("debug", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, commandHelp(doc)) }

	var (
		flowID       string
		testName     string
		body         string
		hasBody      bool
		breakOnError bool
		headers      headerFlag
		breaks       []string
		mocks        []api.DebugMock
	)
	fs.StringVar(&flowID, "flow", "", "Flow id to debug when a file defines more than one flow")
	fs.StringVar(&testName, "test", "", "Declarative test name to load input and mocks from")
	fs.Func("break", "Pause before this step id (repeatable)", func(v string) error {
		v = strings.TrimSpace(v)
		if v == "" {
			return fmt.Errorf("--break requires a step id")
		}
		breaks = append(breaks, v)
		return nil
	})
	fs.BoolVar(&breakOnError, "break-on-error", false, "Pause when a step fails before error route handoff")
	fs.Func("body", "Override the input message body", func(v string) error {
		body = v
		hasBody = true
		return nil
	})
	fs.Var(&headers, "header", "Set an input message header as key=value (repeatable)")
	fs.Func("mock", "Mock a step response as stepId=body (repeatable)", func(v string) error {
		m, err := parseMockBodyFlag(v)
		if err != nil {
			return err
		}
		mocks = append(mocks, m)
		return nil
	})
	fs.Func("mock-error", "Mock a step failure as stepId=message (repeatable)", func(v string) error {
		m, err := parseMockErrorFlag(v)
		if err != nil {
			return err
		}
		mocks = append(mocks, m)
		return nil
	})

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
	if len(positionals) != 1 {
		fmt.Fprintf(stderr, "Error: expected exactly one flow file argument\n\n%s\n", commandHelp(doc))
		return 2
	}

	path := flowFilePath(positionals[0])
	prepared, err := api.PrepareProgram(context.Background(), []api.ProgramSource{{Name: path, Path: path}}, api.ProgramLimits{})
	if err != nil {
		fmt.Fprintln(stderr, "Error:", err)
		return 1
	}

	opts := api.DebugOptions{
		FlowID:   flowID,
		TestName: testName,
		Body:     body,
		HasBody:  hasBody,
		Headers:  headers.values,
		Mocks:    mocks,
	}
	info, err := prepared.ResolveDebugInfo(opts)
	if err != nil {
		fmt.Fprintln(stderr, "Error:", err)
		return 1
	}

	tr := engine.NewTrace()
	session := newDebugSession(bufio.NewScanner(stdin), stdout, useColor(stdout), prepared, tr, info.FlowID, info.MockedSteps, breaks, breakOnError)

	// Print session banner.
	var meta []string
	if info.TestName != "" {
		meta = append(meta, fmt.Sprintf("test %q", info.TestName))
	}
	if len(info.MockedSteps) > 0 {
		meta = append(meta, plural(len(info.MockedSteps), "mocked step"))
	}
	if info.Sandboxed {
		meta = append(meta, "sandboxed")
	}
	if len(meta) > 0 {
		fmt.Fprintf(stdout, "Debugging flow %q (%s)\n", info.FlowID, strings.Join(meta, ", "))
	} else {
		fmt.Fprintf(stdout, "Debugging flow %q\n", info.FlowID)
	}

	runCtx := engine.WithTrace(context.Background(), tr)
	_, res, _, runErr := prepared.DebugFlow(runCtx, opts, session)
	return session.finish(res, runErr, stderr)
}

// handleShellDebug implements `debug <flow> [--break stepId]... [--break-on-error] [body]`
// inside the interactive DIF shell.
func handleShellDebug(rest string, sc *bufio.Scanner, eng *api.Engine, programs map[string]*api.PreparedProgram, flowError func(error), con *console) {
	trimmed := strings.TrimSpace(rest)
	if trimmed == "" {
		con.usage("debug", "missing flow argument")
		return
	}
	id, afterID, _ := strings.Cut(trimmed, " ")
	flow, err := eng.GetFlow(id)
	if err != nil {
		flowError(err)
		return
	}

	var (
		breaks       []string
		breakOnError bool
		body         string
	)
	rem := strings.TrimSpace(afterID)
	for rem != "" {
		tok, next, _ := strings.Cut(rem, " ")
		switch {
		case tok == "--break-on-error":
			breakOnError = true
			rem = strings.TrimSpace(next)
		case tok == "--break":
			stepID, afterStep, _ := strings.Cut(strings.TrimSpace(next), " ")
			if stepID == "" {
				con.usage("debug", "--break requires a step id")
				return
			}
			breaks = append(breaks, stepID)
			rem = strings.TrimSpace(afterStep)
		case strings.HasPrefix(tok, "--break="):
			stepID := strings.TrimPrefix(tok, "--break=")
			if stepID == "" {
				con.usage("debug", "--break requires a step id")
				return
			}
			breaks = append(breaks, stepID)
			rem = strings.TrimSpace(next)
		default:
			body = rem
			rem = ""
		}
	}

	m := flow.NewMessage()
	if body != "" {
		m[api.Body] = body
	}

	tr := engine.NewTrace()
	var prepared *api.PreparedProgram
	if programs != nil {
		prepared = programs[id]
	}
	session := newDebugSession(sc, con.w, con.color, prepared, tr, id, nil, breaks, breakOnError)
	fmt.Fprintf(con.w, "Debugging flow %q\n", id)
	res, _, runErr := flow.Debug(engine.WithTrace(context.Background(), tr), m, session)
	session.finish(res, runErr, con.w)
}

type debugSession struct {
	scanner      *bufio.Scanner
	out          io.Writer
	color        bool
	prepared     *api.PreparedProgram
	trace        *engine.Trace
	traceSeen    int
	flowID       string
	mockedSteps  map[string]bool
	breakpoints  map[string]bool
	breakOnError bool
	stepMode     bool
}

func newDebugSession(
	scanner *bufio.Scanner,
	out io.Writer,
	color bool,
	prepared *api.PreparedProgram,
	trace *engine.Trace,
	flowID string,
	mockedSteps map[string]bool,
	breaks []string,
	breakOnError bool,
) *debugSession {
	bp := make(map[string]bool, len(breaks))
	for _, b := range breaks {
		bp[b] = true
	}
	return &debugSession{
		scanner:      scanner,
		out:          out,
		color:        color,
		prepared:     prepared,
		trace:        trace,
		flowID:       flowID,
		mockedSteps:  mockedSteps,
		breakpoints:  bp,
		breakOnError: breakOnError,
		stepMode:     len(bp) == 0 && !breakOnError,
	}
}

// atBreakpoint reports whether a breakpoint is set at the step, or at the block
// the step is a step of: a breakpoint at a block pauses before each of its steps.
func (s *debugSession) atBreakpoint(flowID, stepID string) bool {
	if s.breakpoints[stepID] {
		return true
	}
	if len(s.breakpoints) == 0 || s.prepared == nil {
		return false
	}
	block := s.prepared.StepBlock(flowID, stepID)
	return block != "" && s.breakpoints[block]
}

func (s *debugSession) BeforeStep(ctx context.Context, ev engine.StepEvent) engine.DebugAction {
	if !s.stepMode && !s.atBreakpoint(ev.FlowID, ev.StepID) {
		return engine.DebugAction{Kind: engine.DebugContinue}
	}
	s.flushTrace()

	var tags strings.Builder
	if s.mockedSteps[ev.StepID] {
		tags.WriteString(" [MOCKED]")
	}
	if ev.Detached {
		tags.WriteString(" [detached]")
	}
	fmt.Fprintf(s.out, "Paused before step %q (%s: %s)%s\n", ev.StepID, ev.Kind, ev.URI, tags.String())
	return s.promptLoop(ctx, ev.FlowID, ev.StepID, ev.Kind, ev.URI, ev.Message, ev.Trail, false)
}

func (s *debugSession) OnStepError(ctx context.Context, ev engine.StepErrorEvent) engine.DebugAction {
	if !s.stepMode && !s.breakOnError {
		return engine.DebugAction{Kind: engine.DebugContinue}
	}
	s.flushTrace()
	fmt.Fprintf(s.out, "Paused on error at step %q (%s: %s, attempts: %d): %v\n", ev.StepID, ev.Kind, ev.URI, ev.Attempts, ev.Err)
	var trail []string
	if t, ok := ev.Message[message.Trail].(string); ok && t != "" {
		trail = strings.Fields(t)
	}
	return s.promptLoop(ctx, ev.FlowID, ev.StepID, ev.Kind, ev.URI, ev.Message, trail, true)
}

func (s *debugSession) flushTrace() {
	if s.trace == nil {
		return
	}
	steps := s.trace.Snapshot()
	for s.traceSeen < len(steps) {
		st := steps[s.traceSeen]
		s.traceSeen++
		diff := formatDebugStepDiff(st, s.color)
		fmt.Fprintf(s.out, "  step %s (%s: %s) %dms: %s\n", st.StepID, st.Kind, st.URI, st.DurationMs, diff)
	}
}

func (s *debugSession) finish(res *api.Result, runErr error, errOut io.Writer) int {
	s.flushTrace()
	if errors.Is(runErr, engine.ErrDebugAborted) {
		fmt.Fprintln(s.out, "Debug session aborted.")
		return 0
	}
	if runErr != nil {
		fmt.Fprintf(errOut, "Error: %v\n", runErr)
		return 1
	}
	if res == nil {
		return 0
	}
	trailStr := strings.Join(res.Trail, " -> ")
	if res.Err != nil {
		fmt.Fprintf(s.out, "Flow handled error in %dms (error: %v, trail: %s)\n", res.Duration.Milliseconds(), res.Err, trailStr)
	} else {
		fmt.Fprintf(s.out, "Flow completed in %dms (trail: %s)\n", res.Duration.Milliseconds(), trailStr)
	}
	if res.Message != nil {
		fmt.Fprintf(s.out, "  body: %s\n", formatDebugBody(res.Message[message.Body]))
		hdrs := userHeadersOf(res.Message)
		if len(hdrs) > 0 {
			for _, k := range slices.Sorted(maps.Keys(hdrs)) {
				fmt.Fprintf(s.out, "  header %s: %s\n", k, formatRedactedHeaderValue(k, hdrs[k]))
			}
		}
	}
	return 0
}

func (s *debugSession) promptLoop(
	ctx context.Context,
	flowID, stepID, kind, uri string,
	msg message.Message,
	trail []string,
	isError bool,
) engine.DebugAction {
	cur := msg.Copy()
	mutated := false

	prompt := fmt.Sprintf("(debug %s)> ", stepID)
	if isError {
		prompt = fmt.Sprintf("(debug error:%s)> ", stepID)
	}

	resultAction := func(k engine.DebugActionKind) engine.DebugAction {
		if mutated {
			return engine.DebugAction{Kind: k, Message: cur}
		}
		return engine.DebugAction{Kind: k}
	}

	for {
		fmt.Fprint(s.out, prompt)
		if !s.scanner.Scan() {
			return engine.DebugAction{Kind: engine.DebugAbort}
		}
		rawLine := s.scanner.Text()
		line := strings.TrimSpace(rawLine)
		if line == "" {
			s.stepMode = true
			return resultAction(engine.DebugStepNext)
		}
		cmd, rest, _ := strings.Cut(line, " ")
		cmd = strings.ToLower(cmd)
		rest = strings.TrimSpace(rest)

		switch cmd {
		case "n", "next":
			s.stepMode = true
			return resultAction(engine.DebugStepNext)
		case "c", "continue":
			s.stepMode = false
			return resultAction(engine.DebugContinue)
		case "b", "break":
			if rest == "" {
				fmt.Fprintln(s.out, "Usage: break <stepId>")
				continue
			}
			s.breakpoints[rest] = true
			fmt.Fprintf(s.out, "Breakpoint set at %q\n", rest)
		case "unbreak":
			if rest == "" {
				fmt.Fprintln(s.out, "Usage: unbreak <stepId>")
				continue
			}
			if s.breakpoints[rest] {
				delete(s.breakpoints, rest)
				fmt.Fprintf(s.out, "Breakpoint removed at %q\n", rest)
			} else {
				fmt.Fprintf(s.out, "No breakpoint at %q\n", rest)
			}
		case "breaks":
			if len(s.breakpoints) == 0 {
				fmt.Fprintln(s.out, "No breakpoints set.")
				continue
			}
			for _, bp := range slices.Sorted(maps.Keys(s.breakpoints)) {
				fmt.Fprintf(s.out, "  %s\n", bp)
			}
		case "p", "print":
			s.printMessage(rest, cur, trail)
		case "where":
			s.printWhere(flowID, stepID, kind, uri)
		case "eval":
			lang, expr, ok := strings.Cut(rest, " ")
			expr = strings.TrimSpace(expr)
			if lang == "" || !ok || expr == "" {
				fmt.Fprintln(s.out, "Usage: eval <simple|map|xpath|jsonpath> <expression>")
				continue
			}
			val, typeName, err := api.EvalExpression(ctx, lang, expr, cur)
			if err != nil {
				fmt.Fprintf(s.out, "Error: %v\n", err)
				continue
			}
			fmt.Fprintf(s.out, "(%s) %s\n", typeName, formatFullValue(val))
		case "set":
			target, val, hasVal := strings.Cut(rest, " ")
			target = strings.ToLower(strings.TrimSpace(target))
			switch target {
			case "body":
				if !hasVal {
					fmt.Fprintln(s.out, "Usage: set body <value>")
					continue
				}
				cur[message.Body] = val
				mutated = true
				fmt.Fprintln(s.out, "body updated")
			case "header":
				k, v, ok := strings.Cut(val, "=")
				k = strings.TrimSpace(k)
				if !ok || k == "" {
					fmt.Fprintln(s.out, "Usage: set header <key>=<value>")
					continue
				}
				cur[k] = v
				mutated = true
				if isCredentialHeader(k) {
					fmt.Fprintf(s.out, "header %s updated (***)\n", k)
				} else {
					fmt.Fprintf(s.out, "header %s updated\n", k)
				}
			case "var":
				k, v, ok := strings.Cut(val, "=")
				k = strings.TrimSpace(k)
				if !ok || k == "" {
					fmt.Fprintln(s.out, "Usage: set var <key>=<value>")
					continue
				}
				cur.SetVar(k, v)
				mutated = true
				fmt.Fprintf(s.out, "var %s updated\n", k)
			default:
				fmt.Fprintln(s.out, "Usage: set body <value> | set header <key>=<value> | set var <key>=<value>")
			}
		case "h", "help":
			fmt.Fprintln(s.out, debugHelpText())
		case "q", "quit":
			return engine.DebugAction{Kind: engine.DebugAbort}
		default:
			fmt.Fprintf(s.out, "Unknown debugger command %q (type 'help' for commands)\n", cmd)
		}
	}
}

func (s *debugSession) printMessage(arg string, m message.Message, trail []string) {
	mode := strings.ToLower(strings.TrimSpace(arg))
	if mode == "" {
		mode = "all"
	}
	switch mode {
	case "body":
		fmt.Fprintln(s.out, formatDebugBody(m[message.Body]))
	case "headers":
		hdrs := userHeadersOf(m)
		if len(hdrs) == 0 {
			fmt.Fprintln(s.out, "(no headers)")
			return
		}
		for _, k := range slices.Sorted(maps.Keys(hdrs)) {
			fmt.Fprintf(s.out, "  %s: %s\n", k, formatRedactedHeaderValue(k, hdrs[k]))
		}
	case "vars":
		vars := m.VarsCopy()
		if len(vars) == 0 {
			fmt.Fprintln(s.out, "(no vars)")
			return
		}
		for _, k := range slices.Sorted(maps.Keys(vars)) {
			fmt.Fprintf(s.out, "  %s: %s\n", k, formatFullValue(vars[k]))
		}
	case "trail":
		if len(trail) == 0 {
			fmt.Fprintln(s.out, "(empty)")
			return
		}
		fmt.Fprintln(s.out, strings.Join(trail, " -> "))
	case "all":
		fmt.Fprintf(s.out, "body: %s\n", formatDebugBody(m[message.Body]))
		hdrs := userHeadersOf(m)
		if len(hdrs) == 0 {
			fmt.Fprintln(s.out, "headers: (none)")
		} else {
			fmt.Fprintln(s.out, "headers:")
			for _, k := range slices.Sorted(maps.Keys(hdrs)) {
				fmt.Fprintf(s.out, "  %s: %s\n", k, formatRedactedHeaderValue(k, hdrs[k]))
			}
		}
		if vars := m.VarsCopy(); len(vars) > 0 {
			fmt.Fprintln(s.out, "vars:")
			for _, k := range slices.Sorted(maps.Keys(vars)) {
				fmt.Fprintf(s.out, "  %s: %s\n", k, formatFullValue(vars[k]))
			}
		}
		if len(trail) == 0 {
			fmt.Fprintln(s.out, "trail: (empty)")
		} else {
			fmt.Fprintf(s.out, "trail: %s\n", strings.Join(trail, " -> "))
		}
	default:
		fmt.Fprintln(s.out, "Usage: print [body|headers|vars|trail|all]")
	}
}

func (s *debugSession) printWhere(flowID, stepID, kind, uri string) {
	if s.prepared != nil {
		if sc, ok := s.prepared.StepSourceContext(flowID, stepID, 2); ok {
			fmt.Fprintf(s.out, "%s:%d\n", sc.File, sc.Line)
			width := 1
			if len(sc.Lines) > 0 {
				width = len(strconv.Itoa(sc.Lines[len(sc.Lines)-1].Number))
			}
			for _, ln := range sc.Lines {
				marker := " "
				if ln.Number == sc.Line {
					marker = ">"
				}
				fmt.Fprintf(s.out, "%s %*d | %s\n", marker, width, ln.Number, ln.Text)
			}
			return
		}
	}
	fmt.Fprintf(s.out, "flow: %s, step: %s (%s: %s) [no .dil source available]\n", flowID, stepID, kind, uri)
}

func formatDebugBody(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case []byte:
		return string(x)
	default:
		if b, err := json.Marshal(x); err == nil {
			return string(b)
		}
		return fmt.Sprint(x)
	}
}

func formatRedactedHeaderValue(key string, val any) string {
	if isCredentialHeader(key) {
		return "***"
	}
	return formatFullValue(val)
}

func formatDebugStepDiff(s engine.StepTrace, color bool) string {
	var parts []string
	if s.Error != "" {
		parts = append(parts, paint("ERROR: "+s.Error, red, color))
	}
	if !reflect.DeepEqual(s.BodyBefore, s.BodyAfter) {
		parts = append(parts, fmt.Sprintf("body: %s -> %s", formatCompactValue(s.BodyBefore), formatCompactValue(s.BodyAfter)))
	}
	for _, k := range slices.Sorted(maps.Keys(s.HeadersAdded)) {
		if isCredentialHeader(k) {
			parts = append(parts, fmt.Sprintf("+%s=***", k))
		} else {
			parts = append(parts, fmt.Sprintf("+%s=%s", k, formatCompactValue(s.HeadersAdded[k])))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(s.HeadersChanged)) {
		if isCredentialHeader(k) {
			parts = append(parts, fmt.Sprintf("~%s: *** -> ***", k))
		} else {
			d := s.HeadersChanged[k]
			parts = append(parts, fmt.Sprintf("~%s: %s -> %s", k, formatCompactValue(d.Before), formatCompactValue(d.After)))
		}
	}
	for _, k := range s.HeadersRemoved {
		parts = append(parts, "-"+k)
	}
	for _, k := range slices.Sorted(maps.Keys(s.VarsAdded)) {
		parts = append(parts, fmt.Sprintf("+var.%s=%s", k, formatCompactValue(s.VarsAdded[k])))
	}
	for _, k := range slices.Sorted(maps.Keys(s.VarsChanged)) {
		d := s.VarsChanged[k]
		parts = append(parts, fmt.Sprintf("~var.%s: %s -> %s", k, formatCompactValue(d.Before), formatCompactValue(d.After)))
	}
	for _, k := range s.VarsRemoved {
		parts = append(parts, "-var."+k)
	}
	if len(parts) == 0 {
		return "(no changes)"
	}
	return strings.Join(parts, "; ")
}

func debugHelpText() string {
	return strings.Join([]string{
		"Debugger commands:",
		"  n, next                              Step over current step and pause at next",
		"  c, continue                          Continue until next breakpoint (or error with --break-on-error)",
		"  b, break <stepId>                    Set a breakpoint at stepId (at a block: before each of its steps)",
		"  unbreak <stepId>                     Remove a breakpoint",
		"  breaks                               List active breakpoints",
		"  p, print [body|headers|vars|trail|all] Inspect paused message (credential headers masked)",
		"  where                                Show .dil source lines around current step",
		"  eval <simple|map|xpath|jsonpath> <e> Evaluate an expression against the paused message",
		"  set body <value>                     Replace the paused message body",
		"  set header <key>=<value>             Set a header on the paused message",
		"  set var <key>=<value>                Set a flow variable on the paused message",
		"  h, help                              Show this help",
		"  q, quit                              Abort debugging cleanly",
	}, "\n")
}
