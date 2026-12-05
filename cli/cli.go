// Package cli implements the dif command line.
package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dif/api"
	"dif/engine"
	"dif/message"
)

// followLines is the number of past lines "log <flow>" shows before following, as tail -f does.
const followLines = 10

// runShell opens the interactive command interface and returns its exit code.
// dif runs until "exit" or Ctrl+C; flows can be loaded, started and stopped in between.
// Flows run in the background and write their output to their log file, not to the console.
func runShell(stdin io.Reader, stdout, stderr io.Writer) int {
	con := &console{w: stdout, interactive: isTerminal(stdin), color: useColor(stdout)}
	eng := api.NewEngine()
	scratch := message.New(nil)

	var logsMu sync.Mutex
	logs := map[string]*flowLog{}                 // by flow id
	programs := map[string]*api.PreparedProgram{} // by flow id, for debugger `where` source lookup
	flowLogOf := func(id string) (*flowLog, error) {
		logsMu.Lock()
		defer logsMu.Unlock()
		if l := logs[id]; l != nil {
			return l, nil
		}
		_, err := eng.GetFlow(id) // every registered flow has a log, so this explains the miss
		if err == nil {
			err = fmt.Errorf("flow %s has no log", id)
		}
		return nil, err
	}

	// Prepare the whole input group before constructing or registering any flow.
	load := func(paths []string) ([]*api.Flow, error) {
		sources := []api.ProgramSource{}
		for _, path := range paths {
			sources = append(sources, api.ProgramSource{Name: path, Path: path})
		}
		prepared, err := api.PrepareProgram(context.Background(), sources, api.ProgramLimits{})
		if err != nil {
			return nil, err
		}
		existing := []*engine.Runner{}
		for _, status := range eng.ListFlows("") {
			r, _ := eng.GetFlow(status.ID)
			existing = append(existing, r)
		}
		groupLogs := map[string]*flowLog{}
		sequences := map[string]*atomic.Int64{}
		origins := map[string]string{}
		for _, info := range prepared.Info().Flows {
			if _, err := eng.GetFlow(info.Flow.ID); err == nil {
				return nil, fmt.Errorf("flow %s is already registered", info.Flow.ID)
			}
			sequences[info.Flow.ID] = &atomic.Int64{}
			origins[info.Flow.ID] = info.Origin
		}
		loaded, err := prepared.Load(context.Background(), nil, func(id string, res *api.Result, err error) {
			fl := groupLogs[id]
			n := sequences[id].Add(1)
			if err != nil {
				fl.logger.Error("message failed", "flow", id, "seq", n, "error", err.Error())
				return
			}
			// The shell shows the message it was sent back to the person who sent it.
			attrs := []any{"flow", id, "seq", n, "message", messageJSON(res.Message), "trail", strings.Join(res.Trail, " -> "), "duration_ms", res.Duration.Milliseconds()}
			if res.Err != nil {
				fl.logger.Warn("message error handled", append(attrs, "error", res.Err.Error())...)
				return
			}
			fl.logger.Info("message processed", attrs...)
		}, api.FlowBindings(existing))
		if err != nil {
			return nil, err
		}
		registered := false
		defer func() {
			if !registered {
				for _, fl := range groupLogs {
					fl.Close()
				}
			}
		}()
		runners := []*engine.Runner{}
		for _, flow := range loaded.Flows {
			fl, err := openFlowLog(flow.ID())
			if err != nil {
				return nil, err
			}
			groupLogs[flow.ID()] = fl
			flow.SetLogger(fl.logger) // the runner adds the flow id
			runners = append(runners, flow.Runner)
		}
		if err := eng.AddAll(runners); err != nil {
			return nil, err
		}
		if len(loaded.Views) > 0 {
			// Interactive shell runs in-memory channels: project views live.
			shellViews := make([]api.ViewSpec, len(loaded.Views))
			for i, v := range loaded.Views {
				v.Durable = false
				v.Start = "latest"
				shellViews[i] = v
			}
			loaded.Views = shellViews
			if err := loaded.StartViews(context.Background()); err != nil {
				return nil, err
			}
		}
		registered = true
		logsMu.Lock()
		for id, fl := range groupLogs {
			logs[id] = fl
			programs[id] = prepared
			fl.logger.Info("flow loaded", "flow", id, "from", origins[id])
		}
		logsMu.Unlock()
		return loaded.Flows, nil
	}
	// closeLogs closes the flows' logs once they have stopped; flows that were
	// still running when dif exits get a last line saying so.
	closeLogs := func(before []api.FlowStatus) {
		logsMu.Lock()
		defer logsMu.Unlock()
		for _, f := range before {
			if l := logs[f.ID]; l != nil && f.State != api.Stopped {
				l.logger.Info("flow stopped, dif exits", "flow", f.ID)
			}
		}
		for _, l := range logs {
			l.Close()
		}
	}

	// lifecycle runs a lifecycle operation on a flow and logs its new state.
	lifecycle := func(op func(string) error, id string, forced bool) error {
		if err := op(id); err != nil {
			return err
		}
		flow, err := eng.GetFlow(id)
		if err != nil {
			return err
		}
		if l, err := flowLogOf(id); err == nil {
			l.stateChanged(id, flow.State(), forced)
		}
		note := ""
		if forced {
			note = " (forced)"
		}
		con.say("flow %s %s%s", id, flow.State(), note)
		return nil
	}

	fmt.Fprintf(stdout, "DIF - Data Integration Framework\nVersion: %s\n\n", Version)
	fmt.Fprint(stdout, "No flows loaded.\nUse 'help' for available commands.\n\n")

	// flowError reports err, explaining an unknown flow.
	flowError := func(err error) {
		var nf *engine.NotFoundError
		if !errors.As(err, &nf) {
			con.fail("%v", err)
			return
		}
		hint := "Use 'list' to see loaded flows."
		if len(nf.Suggestions) > 0 {
			hint = "Did you mean: " + strings.Join(nf.Suggestions, ", ") + "?\n" + hint
		}
		con.fail("flow '%s' not found\n\n%s", nf.ID, hint)
	}

	// groupError reports err, explaining an unknown integration group.
	groupError := func(err error) {
		var nf *engine.GroupNotFoundError
		if !errors.As(err, &nf) {
			con.fail("%v", err)
			return
		}
		hint := "Use 'group list' to see loaded integration groups."
		if len(nf.Suggestions) > 0 {
			hint = "Did you mean: " + strings.Join(nf.Suggestions, ", ") + "?\n" + hint
		}
		con.fail("integration group '%s' not found\n\n%s", nf.Group, hint)
	}

	quit := make(chan struct{})
	var quitOnce sync.Once
	exit := func() { quitOnce.Do(func() { close(quit) }) }

	go func() {
		sc := bufio.NewScanner(stdin)
		for {
			line, ok := con.read(sc)
			if !ok {
				return // end of input: dif keeps running until Ctrl+C
			}
			cmd, rest, _ := strings.Cut(line, " ")
			fields := strings.Fields(rest)
			id, body, _ := strings.Cut(strings.TrimSpace(rest), " ")
			// args checks that the command has min to max fields; missing names a missing one.
			args := func(min, max int, missing string) bool {
				switch {
				case len(fields) < min:
					con.usage(cmd, "missing %s argument", missing)
				case len(fields) > max:
					con.usage(cmd, "unexpected argument '%s'", fields[max])
				default:
					return true
				}
				return false
			}
			switch cmd {
			case "":
			case "init", "validate", "describe", "diagram", "convert", "export", "version", "completion", "test", "explain", "history", "analytics":
				runShellUtility(cmd, rest, con)
			case "msg":
				handleShellMsg(rest, &scratch, con)
			case "eval":
				handleShellEval(rest, scratch, con)
			case "exec":
				handleShellExec(rest, scratch, con)
			case "trace":
				handleShellTrace(rest, eng, flowError, con)
			case "debug":
				handleShellDebug(rest, sc, eng, programs, flowError, con)
			case "mcp":
				con.fail("mcp runs as a top-level stdio server; start it from the command line: dif mcp [--root dir]")
			case "replay":
				con.say("%s", replayHint)
			case "rollback":
				con.say("%s", rollbackHint)
			case "view":
				handleShellView(rest, con)
			case "load", "run":
				parsed, err := utilityArguments(rest)
				if err != nil {
					con.fail("%v", err)
					break
				}
				fields = parsed
				if !args(1, len(fields), "flow file") {
					break
				}
				for _, path := range fields {
					path = flowFilePath(path)
					flows, err := load([]string{path})
					if err != nil {
						con.fail("%v", err)
						continue
					}
					if cmd == "run" {
						runners := []*engine.Runner{}
						for _, flow := range flows {
							runners = append(runners, flow.Runner)
						}
						ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
						err := engine.StartGroup(ctx, runners)
						cancel()
						if err != nil {
							flowError(err)
							continue
						}
					}
					for _, flow := range flows {
						if cmd == "load" {
							con.say("flow %s loaded from %s; it is %s", flow.ID(), path, flow.State())
						} else {
							con.say("flow %s started (loaded from %s)", flow.ID(), path)
							if fl, err := flowLogOf(flow.ID()); err == nil {
								fl.stateChanged(flow.ID(), flow.State(), false, "from", path)
							}
						}
					}
				}
			case "send", "request":
				if !args(1, len(fields), "flow") {
					break
				}
				flow, err := eng.GetFlow(id)
				if err != nil {
					flowError(err)
					break
				}
				m := flow.NewMessage()
				if body != "" {
					m[api.Body] = body
				}
				if cmd == "request" {
					ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
					reply, err := flow.Request(ctx, m)
					cancel()
					if err != nil {
						con.fail("%v", err)
					} else {
						con.say("reply from flow %s:\n%s", id, messageJSON(reply))
					}
				} else if err := flow.Send(m); err != nil {
					con.fail("%v", err)
				} else {
					con.say("message sent to flow %s; its result is in the flow's log", id)
				}
			case "start", "pause", "resume":
				if !args(1, 1, "flow") {
					break
				}
				op := map[string]func(string) error{"start": eng.StartFlow, "pause": eng.PauseFlow, "resume": eng.ResumeFlow}[cmd]
				if err := lifecycle(op, id, false); err != nil {
					flowError(err)
				}
			case "stop":
				force := slices.Contains(fields, "--force")
				fields = slices.DeleteFunc(fields, func(f string) bool { return f == "--force" })
				if !args(1, 1, "flow") {
					break
				}
				op := eng.StopFlow
				if force {
					op = eng.ForceStopFlow
				}
				if err := lifecycle(op, fields[0], force); err != nil {
					flowError(err)
				}
			case "group":
				handleShellGroup(fields, eng, flowLogOf, groupError, con)
			case "log":
				id, lines, err := parseLog(fields)
				if err != nil {
					con.usage(cmd, "%v", err)
					break
				}
				l, err := flowLogOf(id)
				if err != nil {
					flowError(err)
					break
				}
				if lines > 0 {
					tail, err := l.Tail(lines)
					if err != nil {
						con.fail("%v", err)
					}
					for _, line := range tail {
						con.say("%s", line)
					}
					break
				}
				con.say("following %s; press Enter to stop", l.path)
				stop, err := l.Follow(followLines, func(line string) { con.say("%s", line) })
				if err != nil {
					con.fail("%v", err)
					break
				}
				more := sc.Scan() // any line, usually empty, ends following
				stop()
				con.say("stopped following %s", l.path)
				if !more {
					return
				}
			case "list", "ps":
				state, group, err := parseList(fields)
				if err != nil {
					con.usage(cmd, "%v", err)
					break
				}
				if len(eng.ListFlows("")) == 0 {
					con.block("No flows loaded.")
					break
				}
				if group != "" && len(eng.GroupFlows(group)) == 0 {
					groupError(missingGroupError(eng, group))
					break
				}
				flows := eng.ListFlows(state)
				if group != "" {
					filtered := make([]api.FlowStatus, 0, len(flows))
					for _, f := range flows {
						if f.Group == group {
							filtered = append(filtered, f)
						}
					}
					flows = filtered
				}
				con.block(flowsText(flows, time.Now(), con.color))
			case "stats":
				flowID, group, err := parseStats(fields)
				if err != nil {
					con.usage(cmd, "%v", err)
					break
				}
				if group != "" {
					rs := eng.GroupFlows(group)
					if len(rs) == 0 {
						groupError(missingGroupError(eng, group))
						break
					}
					statuses := make([]api.FlowStatus, len(rs))
					for i, r := range rs {
						statuses[i] = r.Status()
					}
					con.block(groupStatsText(group, statuses))
					break
				}
				if flowID == "" {
					con.block(statsText(eng.ListFlows("")))
					break
				}
				flow, err := eng.GetFlow(flowID)
				if err != nil {
					flowError(err)
					break
				}
				con.block(flowStatsText(flow.Status(), time.Now(), con.color))
			case "errors":
				flow, group, last, output, err := parseErrors(fields)
				if err != nil {
					con.usage(cmd, "%v", err)
					break
				}
				if flow != "" {
					if _, err := eng.GetFlow(flow); err != nil {
						flowError(err)
						break
					}
				}
				if group != "" && len(eng.GroupFlows(group)) == 0 {
					groupError(missingGroupError(eng, group))
					break
				}
				var records []api.ErrorRecord
				switch {
				case group == "":
					records = api.Errors(flow, last)
				case flow == "":
					records = api.ErrorsByGroup(group, last)
				default:
					all := api.ErrorsByGroup(group, 0)
					records = make([]api.ErrorRecord, 0, len(all))
					for _, rec := range all {
						if rec.Flow == flow {
							records = append(records, rec)
						}
					}
					if last > 0 && len(records) > last {
						records = records[len(records)-last:]
					}
				}
				if output == "json" {
					b, _ := json.MarshalIndent(records, "", "  ")
					con.say("%s", b)
					break
				}
				con.block(errorsTextFor(records, flow, group))
			case "status":
				flows := eng.ListFlows("")
				completed, failed := totals(flows)
				con.say("%d flows: %d messages processed, %d failed", len(flows), completed+failed, failed)
			case "catalog":
				if strings.Contains(rest, "--") {
					runShellUtility(cmd, rest, con)
					break
				}
				if !args(0, 1, "step") {
					break
				}
				steps := api.StepCatalog()
				if id == "" {
					con.block(catalogText(steps, ""))
					break
				}
				var selected []api.StepInfo
				for _, s := range steps {
					if s.Name == id {
						selected = append(selected, s)
					}
				}
				if selected == nil {
					con.fail("step '%s' not found\n\nUse 'catalog' to see available steps.", id)
					break
				}
				con.block(stepsText(selected))
			case "help":
				if !args(0, 1, "command") {
					break
				}
				if id == "" {
					con.block(helpText())
				} else if c, ok := findCommand(id); ok {
					con.block(commandHelp(c))
				} else {
					con.fail("unknown command '%s'\n\nUse 'help' to see available commands.", id)
				}
			case "exit":
				exit()
				return
			default:
				con.fail("unknown command '%s'\n\nUse 'help' to see available commands.", cmd)
			}
		}
	}()

	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)
	defer signal.Stop(interrupt)
	go func() {
		select {
		case <-interrupt:
			exit()
		case <-quit:
		}
	}()

	<-quit
	running := eng.ListFlows("")
	srcErrs, late := shutdownFlows(eng, shellShutdownTimeout)
	for _, err := range srcErrs {
		con.fail("%v", err)
	}
	if len(late) > 0 {
		con.fail("flows did not stop within %s: %s", shellShutdownTimeout, strings.Join(late, ", "))
	}
	closeLogs(running)
	completed, failed := totals(eng.ListFlows(""))
	con.close("exit: %d messages processed, %d failed", completed+failed, failed)

	if len(srcErrs) > 0 || len(late) > 0 || failed > 0 {
		return 1
	}
	return 0
}

// shellShutdownTimeout bounds how long the shell waits for its flows to stop
// when it exits; it is the default --shutdown-timeout of dif run.
const shellShutdownTimeout = 25 * time.Second

// shutdownFlows stops every flow of eng, waiting at most timeout. It returns
// the errors of the flows' sources and the ids of the flows that were still
// running when timeout passed: a step of theirs ignores its context.
func shutdownFlows(eng *api.Engine, timeout time.Duration) (srcErrs []error, late []string) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := eng.ShutdownContext(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		for _, f := range eng.ListFlows("") {
			if f.State != api.Stopped {
				late = append(late, f.ID)
			}
		}
	}
	errs := []error{err}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		errs = joined.Unwrap()
	}
	for _, err := range errs {
		if err != nil && !errors.Is(err, context.DeadlineExceeded) { // the late flows say that
			srcErrs = append(srcErrs, err)
		}
	}
	return srcErrs, late
}

// runShellUtility executes development commands without opening
// another engine. All output passes through the console to preserve its prompt.
func runShellUtility(cmd, rest string, con *console) {
	args, err := utilityArguments(rest)
	if err != nil {
		con.fail("%v", err)
		return
	}
	var stdout, stderr bytes.Buffer
	runUtility(append([]string{cmd}, args...), &stdout, &stderr)
	if stdout.Len() > 0 {
		con.block(strings.TrimSuffix(stdout.String(), "\n"))
	}
	if stderr.Len() > 0 {
		con.say("%s", strings.TrimSuffix(stderr.String(), "\n"))
	}
}

// parseLog parses the arguments of the log command: the flow id and, with
// --lines, the number of last lines to show; 0 means follow the log.
func parseLog(args []string) (id string, lines int, err error) {
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--lines":
			if i++; i == len(args) {
				return "", 0, fmt.Errorf("--lines needs a number")
			}
			if lines, err = strconv.Atoi(args[i]); err != nil || lines < 1 {
				return "", 0, fmt.Errorf("--lines needs a positive number, not '%s'", args[i])
			}
		case strings.HasPrefix(args[i], "-"):
			return "", 0, fmt.Errorf("unknown option '%s'", args[i])
		case id == "":
			id = args[i]
		default:
			return "", 0, fmt.Errorf("unexpected argument '%s'", args[i])
		}
	}
	if id == "" {
		return "", 0, fmt.Errorf("missing flow argument")
	}
	return id, lines, nil
}

// totals returns the message counts of all flows together.
func totals(flows []api.FlowStatus) (completed, failed int64) {
	for _, f := range flows {
		completed += f.Completed
		failed += f.Failed
	}
	return completed, failed
}

const prompt = "> "

// console keeps user input and program output apart: input follows the
// prompt, output does not. Output can arrive at any time from the flow,
// so it is written above a fresh prompt when the user is typing.
type console struct {
	mu          sync.Mutex
	w           io.Writer
	interactive bool // a terminal echoes the typed commands itself
	color       bool // the terminal shows ANSI colors
	reading     bool // the prompt is showing
	closed      bool // nothing is written after close
}

// read shows the prompt and returns the next command line, or false at end of input.
func (c *console) read(sc *bufio.Scanner) (string, bool) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return "", false
	}
	if c.interactive {
		fmt.Fprint(c.w, prompt)
		c.reading = true
	}
	c.mu.Unlock()

	ok := sc.Scan()

	c.mu.Lock()
	defer c.mu.Unlock()
	c.reading = false
	if !ok {
		return "", false
	}
	line := strings.TrimSpace(sc.Text())
	if !c.interactive && !c.closed {
		fmt.Fprintf(c.w, "%s%s\n", prompt, line) // echo, so a transcript shows what was entered
	}
	return line, true
}

// block writes a block of output, such as a table, between blank lines.
func (c *console) block(s string) { c.say("\n%s\n", s) }

// fail reports an error as "Error: <message>"; lines with a hint may follow the message.
func (c *console) fail(format string, a ...any) {
	c.say("%s %s", paint("Error:", red, c.color), fmt.Sprintf(format, a...))
}

// usage reports a wrong use of command cmd, followed by its usage.
func (c *console) usage(cmd, format string, a ...any) {
	doc, _ := findCommand(cmd)
	c.fail("%s\n\nUsage:\n  %s", fmt.Sprintf(format, a...), doc.usageLine())
}

// say writes program output.
func (c *console) say(format string, a ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.write(format, a...)
	if c.reading {
		fmt.Fprint(c.w, prompt)
	}
}

// close writes a last line of output; the console is silent afterwards.
func (c *console) close(format string, a ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.write(format, a...)
	c.closed = true
}

func (c *console) write(format string, a ...any) {
	if c.closed {
		return
	}
	if c.reading {
		fmt.Fprint(c.w, "\r") // print over the waiting prompt
	}
	for _, line := range strings.Split(fmt.Sprintf(format, a...), "\n") {
		fmt.Fprintln(c.w, line)
	}
}

// isTerminal reports whether r is an interactive terminal.
func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// requestTimeout is how long the request command waits for a flow's reply.
const requestTimeout = 30 * time.Second

// messageJSON returns m as JSON, without the original body, which repeats a body.
func messageJSON(m api.Message) string {
	m = maps.Clone(m)
	delete(m, message.OriginalBody)
	b, _ := json.Marshal(m)
	return string(b)
}
