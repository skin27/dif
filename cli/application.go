package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"

	"dif/api"
	flowimpl "dif/flows/impl"
	"dif/internal/dilformat"
)

// Run dispatches foreground service commands, utilities, or the interactive shell.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return runShell(stdin, stdout, stderr)
	}
	switch args[0] {
	case "run":
		return runServiceCommand(args[1:], stdout, stderr, false)
	case "validate":
		return runServiceCommand(args[1:], stdout, stderr, true)
	case "debug":
		return runDebugUtility(args, stdin, stdout, stderr)
	case "mcp":
		return runMCPCommand(args[1:], stdin, stdout, stderr)
	case "version", "describe", "diagram", "catalog", "init", "convert", "export", "test", "trace", "explain", "history", "analytics", "replay", "rollback", "view":
		return runUtility(args, stdout, stderr)
	case "--version":
		return runUtility(append([]string{"version"}, args[1:]...), stdout, stderr)
	}
	if len(args) == 1 && (args[0] == "help" || args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(stdout, startupHelp())
		return 0
	}
	fmt.Fprintln(stderr, "Error: commands are entered inside the interactive shell.\n"+startupHelp())
	return 2
}

func startupHelp() string {
	return "Usage:\n  dif                       Start the interactive shell\n  dif run --file FLOW.json   Start a foreground service\n  dif run --dir DIRECTORY    Start a group of flows\n  dif run --help             Service options\n  dif validate [inputs]      Validate without starting flows\n  dif explain [CODE]         Explain a diagnostic code of validate\n  dif describe FLOW.json     Describe a flow\n  dif diagram FILE|DIR...    Draw flows as a Mermaid flowchart\n  dif convert FILE           Convert a flow between DIL formats (.dil, .json, .yaml, .xml)\n  dif export FILE|DIR...     Transpile validated flows to Apache Camel YAML or XML\n  dif test FILE|DIR...       Run declarative flow tests hermetically\n  dif catalog [STEP]         List the steps (--tier core: those to learn first)\n  dif catalog STEP --example Print an example flow of the step, with its test\n  dif trace FILE [options]   Run a flow once and show step-by-step diffs\n  dif debug FILE [options]   Interactively step-debug a flow hermetically\n  dif history [MESSAGE-ID]   Show the recorded history of messages (--dir or --config)\n  dif analytics [options]    Show operational analytics from message history (--dir, --config, or --address)\n  dif replay [MESSAGE-ID]    Replay failed messages of a running service (--address)\n  dif view [NAME]            Inspect and query materialized views (--dir, --config, or --address)\n  dif mcp [--root DIR]       Start the MCP server over stdio (JSON-RPC 2.0)\n  dif version              Show build information\n  dif help                  Show this help\n\nRun dif.exe (or .\\dif.exe in PowerShell) without arguments for the shell.\nAt the > prompt, type help to explore commands, or help <command> for details."
}

// runUtility executes development commands in the existing shell session.
func runUtility(args []string, stdout, stderr io.Writer) int {
	doc, ok := findCommand(args[0])
	if !ok {
		fmt.Fprintf(stderr, "Error: unknown command %q\n", args[0])
		return 2
	}
	if doc.name == "test" {
		return runTestUtility(args, stdout, stderr)
	}
	if doc.name == "trace" {
		return runTraceUtility(args, stdout, stderr)
	}
	if doc.name == "diagram" {
		return runDiagramUtility(args, stdout, stderr)
	}
	if doc.name == "export" {
		return runExportUtility(args, stdout, stderr)
	}
	if doc.name == "history" {
		return runHistoryUtility(args, stdout, stderr)
	}
	if doc.name == "analytics" {
		return runAnalyticsUtility(args, stdout, stderr)
	}
	if doc.name == "replay" {
		return runReplayUtility(args, stdout, stderr)
	}
	if doc.name == "rollback" {
		return runRollbackUtility(args, stdout, stderr)
	}
	if doc.name == "view" {
		return runViewUtility(args, stdout, stderr)
	}
	if doc.name == "completion" && !(len(args) == 2 && (args[1] == "--help" || args[1] == "-h")) {
		suggestions, err := completionSuggestions(strings.Join(args[1:], " "))
		if err != nil {
			fmt.Fprintln(stderr, "Error:", err)
			return 1
		}
		if len(suggestions) == 0 {
			fmt.Fprintln(stdout, "No completions found.")
		}
		for _, suggestion := range suggestions {
			fmt.Fprintln(stdout, suggestion)
		}
		return 0
	}
	fs := flag.NewFlagSet(doc.name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, commandHelp(doc)) }
	output, template, id, to, target := "text", "hello", "", "", ""
	strict := false
	tier, docs, example := "", "", ""
	switch doc.name {
	case "validate", "describe", "catalog", "version":
		fs.StringVar(&output, "output", "text", "Output format: text or json")
		if doc.name == "validate" {
			fs.BoolVar(&strict, "strict", false, "Fail on warnings of the static checks too")
		}
		if doc.name == "catalog" {
			fs.StringVar(&tier, "tier", "", "List the steps of one tier: core or extended")
			fs.StringVar(&docs, "docs", "", "Write a Markdown page per step to this directory")
			fs.StringVar(&example, "example", "", "Print example n of the step as DIL text")
			args = exampleArgument(args)
		}
	case "init":
		fs.StringVar(&template, "template", "hello", "Starter template")
		fs.StringVar(&id, "id", "", "Flow id (defaults to filename)")
	case "convert":
		fs.StringVar(&to, "to", "", "Target format: dil, json, yaml or xml")
		fs.StringVar(&target, "output", "", "File to write; refuses to overwrite one")
	}
	// Allow flags before or after positional arguments; -- protects dash-prefixed paths.
	var options, positionals []string
	for i := 1; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if a == "--help" || a == "-h" {
			fmt.Fprintln(stdout, commandHelp(doc))
			return 0
		}
		if strings.HasPrefix(a, "-") {
			options = append(options, a)
			if f := fs.Lookup(strings.TrimLeft(a, "-")); !strings.Contains(a, "=") && f != nil && takesValue(f) {
				if i+1 == len(args) {
					fmt.Fprintf(stderr, "Error: %s needs a value\n", a)
					return 2
				}
				i++
				options = append(options, args[i])
			}
		} else {
			positionals = append(positionals, a)
		}
	}
	if err := fs.Parse(options); err != nil {
		return 2
	}
	bad := func(message string) int {
		fmt.Fprintf(stderr, "Error: %s\n\n%s\n", message, commandHelp(doc))
		return 2
	}
	fail := func(err error) int { fmt.Fprintln(stderr, "Error:", err); return 1 }
	if output != "text" && output != "json" {
		return bad("--output must be text or json")
	}
	n := len(positionals)
	switch doc.name {
	case "validate":
		if n == 0 {
			return bad("missing flow file argument")
		}
	case "describe", "init", "convert":
		if n != 1 {
			return bad("expected exactly one argument")
		}
	case "version":
		if n != 0 {
			return bad("unexpected argument")
		}
	case "catalog":
		switch {
		case n > 1:
			return bad("expected at most one step argument")
		case tier != "" && tier != api.TierCore && tier != api.TierExtended:
			return bad("--tier must be core or extended")
		case tier != "" && n > 0:
			return bad("--tier selects steps of the list; leave out the step")
		case example != "" && n == 0:
			return bad("--example needs a step: catalog <step> --example [n]")
		case docs != "" && (n > 0 || tier != "" || example != ""):
			return bad("--docs writes the pages of all steps; leave out the step, --tier and --example")
		}
	case "explain":
		if n > 1 {
			return bad("expected at most one code argument")
		}
	}
	if doc.name == "init" || doc.name == "validate" || doc.name == "describe" || doc.name == "convert" {
		for i, path := range positionals {
			positionals[i] = flowFilePath(path)
		}
	}
	switch doc.name {
	case "version":
		v := versionInfo{Version: Version, Go: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH, Revision: "unknown"}
		if b, ok := debug.ReadBuildInfo(); ok {
			for _, s := range b.Settings {
				if s.Key == "vcs.revision" {
					v.Revision = s.Value
				}
				if s.Key == "vcs.modified" {
					v.Modified = s.Value == "true"
				}
			}
		}
		if output == "json" {
			return writeJSON(stdout, stderr, v)
		}
		fmt.Fprintf(stdout, "DIF %s\nRevision: %s (modified: %t)\nGo: %s\nPlatform: %s\n", v.Version, v.Revision, v.Modified, v.Go, v.Platform)
	case "explain":
		if n == 0 {
			fmt.Fprintln(stdout, codesText())
			break
		}
		code := positionals[0]
		text, ok := api.ExplainDiagnostic(code)
		if !ok {
			msg := fmt.Sprintf("unknown diagnostic code %q", code)
			if s := api.SuggestDiagnosticCodes(code); len(s) > 0 {
				msg += "; did you mean " + strings.Join(s, " or ") + "?"
			}
			fmt.Fprintln(stderr, "Error: "+msg+"\nRun 'explain' without a code to list the codes.")
			return 1
		}
		fmt.Fprintf(stdout, "%s: %s\n", code, text)
	case "catalog":
		steps := api.StepCatalog()
		if docs != "" {
			written, err := writeStepDocs(docs, steps)
			if err != nil {
				return fail(err)
			}
			fmt.Fprintf(stdout, "Wrote %s and index.md to %s\n", plural(written, "step page"), docs)
			return 0
		}
		if tier != "" {
			steps = tierSteps(steps, tier)
		}
		if n == 1 {
			selected := []api.StepInfo{}
			for _, s := range steps {
				if s.Name == positionals[0] {
					selected = append(selected, s)
				}
			}
			if len(selected) == 0 {
				msg := fmt.Sprintf("step %q not found", positionals[0])
				if s := suggestSteps(positionals[0], steps); len(s) > 0 {
					msg += "; did you mean " + strings.Join(s, " or ") + "?"
				}
				return fail(errors.New(msg))
			}
			steps = selected
		}
		if example != "" {
			x, err := stepExample(steps, example)
			if err != nil {
				return fail(err)
			}
			if output == "json" {
				return writeJSON(stdout, stderr, x)
			}
			if _, err := io.WriteString(stdout, x.DIL); err != nil {
				return fail(err)
			}
			return 0
		}
		if output == "json" {
			return writeJSON(stdout, stderr, steps)
		}
		if n == 0 {
			fmt.Fprintln(stdout, catalogText(steps, tier))
		} else {
			fmt.Fprintln(stdout, stepsText(steps))
		}
	case "validate":
		sources := []api.ProgramSource{}
		for _, path := range positionals {
			sources = append(sources, api.ProgramSource{Name: path, Path: path})
		}
		prepared, err := api.PrepareProgram(context.Background(), sources, api.ProgramLimits{})
		if err == nil {
			err = prepared.CheckFlowLinks(nil)
		}
		if err != nil && writeFailure(stdout, stderr, err, output, positionals) {
			return 1
		}
		var diagnostics map[string][]api.Diagnostic
		if err == nil {
			diagnostics = diagnosticsOf(prepared.Info(), positionals)
		}
		results := []validationInfo{}
		failed := false
		for _, path := range positionals {
			r := validationInfo{Path: path, Valid: err == nil}
			if err != nil {
				r.Error = err.Error()
			} else {
				r = validationResult(path, diagnostics[path], strict)
				failed = failed || !r.Valid
				if output == "text" {
					printValidation(stdout, path, diagnostics[path], strict)
				}
			}
			results = append(results, r)
		}
		if err != nil {
			fmt.Fprintf(stderr, "Error: %v\n", err)
		} else if failed {
			fmt.Fprintln(stderr, staticChecksFailed(strict))
		}
		if output == "json" {
			if c := writeJSON(stdout, stderr, results); c != 0 {
				return c
			}
		}
		if err != nil || failed {
			return 1
		}
		return 0
	case "describe":
		program, err := api.InspectProgram(positionals[0])
		if err != nil {
			return fail(err)
		}
		single := len(program.Flows) == 1 && len(program.Documents) == 1 && len(program.Documents[0].Stores) == 0 && len(program.Documents[0].Views) == 0
		if output == "json" {
			if single {
				return writeJSON(stdout, stderr, program.Flows[0].Flow)
			}
			return writeJSON(stdout, stderr, program)
		}
		if !single {
			for _, doc := range program.Documents {
				fmt.Fprintf(stdout, "DOCUMENT: %s\n", doc.Name)
				for _, imp := range doc.Imports {
					fmt.Fprintf(stdout, "  IMPORT: %s -> %s\n", imp.Namespace, imp.Document)
				}
				for _, in := range doc.Integrations {
					fmt.Fprintf(stdout, "  INTEGRATION: %s (%s); type: %s; version: %s\n", in.ID, in.Name, in.Type, in.Version)
				}
				for _, f := range doc.Formats {
					fmt.Fprintf(stdout, "  FORMAT: %s (%s)\n", f.Name, f.MediaType)
				}
				for _, m := range doc.Maps {
					fmt.Fprintf(stdout, "  MAP: %s (%s); %s -> %s\n", m.Name, m.Language, m.Input, m.Output)
				}
				for _, svc := range doc.Services {
					fmt.Fprintf(stdout, "  SERVICE: %s (%s); %s -> %s\n", svc.Name, svc.ExchangePattern, contractPayloadLabel(svc.Input), contractPayloadLabel(svc.Output))
				}
				for _, s := range doc.Stores {
					maxKeys := "default"
					if s.MaxKeys > 0 {
						maxKeys = fmt.Sprint(s.MaxKeys)
					}
					fmt.Fprintf(stdout, "  STORE: %s; durable: %t; ttl: %d ms; maxKeys: %s\n", s.Name, s.Durable, s.TTL, maxKeys)
				}
				for _, v := range doc.Views {
					fieldParts := make([]string, len(v.Fields))
					for i, f := range v.Fields {
						fieldParts[i] = f.Name + ":" + f.Op
					}
					fmt.Fprintf(stdout, "  VIEW: %s; from: %s/%s; durable: %t; start: %s; fields: %s\n", v.Name, v.Flow, v.Step, v.Durable, v.Start, strings.Join(fieldParts, ", "))
				}
			}
		}
		for _, flow := range program.Flows {
			if !single {
				fmt.Fprintf(stdout, "\nORIGIN: %s; INTEGRATION: %s\n", flow.Origin, flow.Integration.ID)
			}
			describeFlow(stdout, flow.Flow)
			if !single {
				for _, ref := range flow.References {
					fmt.Fprintf(stdout, "  REFERENCE: %s %s (step: %s)\n", ref.Kind, ref.Name, ref.Step)
				}
			}
		}
	case "init":
		path := positionals[0]
		if id == "" {
			id = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		}
		data, err := flowimpl.Template(template, id)
		if err != nil {
			return bad(err.Error())
		}
		if f, ok := dilformat.FormatForExt(path); ok && f != dilformat.FormatJSON {
			if data, err = dilformat.FromJSON(data, f); err != nil {
				return fail(err)
			}
		}
		if err := createFile(path, data); err != nil {
			return fail(err)
		}
		fmt.Fprintf(stdout, "Created %s (%s template, flow %s)\n", path, template, id)
	case "convert":
		path := positionals[0]
		data, err := os.ReadFile(path)
		if err != nil {
			return fail(err)
		}
		srcFmt := dilformat.Detect(path, data)
		var dstFmt dilformat.Format
		if to == "" {
			if srcFmt == dilformat.FormatDIL {
				dstFmt = dilformat.FormatJSON
			} else {
				dstFmt = dilformat.FormatDIL
			}
		} else {
			var ok bool
			dstFmt, ok = dilformat.ParseFormat(to)
			if !ok {
				return bad("--to must be dil, json, yaml or xml")
			}
		}
		if srcFmt == dstFmt {
			return fail(fmt.Errorf("%s is DIL %s already", path, dilformat.Label(srcFmt)))
		}
		jsonData, err := dilformat.ToJSON(path, path, data)
		if err != nil {
			return fail(err)
		}
		outData, err := dilformat.FromJSON(jsonData, dstFmt)
		if err != nil {
			return fail(err)
		}
		if target == "" {
			if _, err := stdout.Write(outData); err != nil {
				return fail(err)
			}
			return 0
		}
		if err := createFile(target, outData); err != nil {
			return fail(err)
		}
		fmt.Fprintf(stdout, "Created %s (DIL %s, from %s)\n", target, dilformat.Label(dstFmt), path)
	}
	return 0
}

// createFile writes data to a new file at path; it never overwrites one.
func createFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

type versionInfo struct {
	Version  string `json:"version"`
	Revision string `json:"revision"`
	Modified bool   `json:"modified"`
	Go       string `json:"go"`
	Platform string `json:"platform"`
}

type validationInfo struct {
	Path        string           `json:"path"`
	Valid       bool             `json:"valid"`
	Error       string           `json:"error,omitempty"`
	Diagnostics []api.Diagnostic `json:"diagnostics,omitempty"` // of the static checks
}

func writeJSON(stdout, stderr io.Writer, value any) int {
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(value); err != nil {
		fmt.Fprintln(stderr, "Error:", err)
		return 1
	}
	return 0
}

func contractPayloadLabel(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func describeFlow(out io.Writer, info *api.FlowInfo) {
	fmt.Fprintf(out, "FLOW: %s\nNAME: %s\nSOURCE: %s\n", info.ID, info.Name, info.Source)
	if info.Concurrency > 1 || info.Partitioned {
		conc := info.Concurrency
		if conc < 1 {
			conc = 1
		}
		if info.Partitioned {
			fmt.Fprintf(out, "CONCURRENCY: %d (partitioned)\n", conc)
		} else {
			fmt.Fprintf(out, "CONCURRENCY: %d\n", conc)
		}
	}
	if info.History != nil {
		fmt.Fprintf(out, "HISTORY: %t\n", *info.History)
	}
	if info.Resume {
		fmt.Fprintln(out, "RESUME: true")
	}
	if info.Rollback != "" {
		fmt.Fprintf(out, "ROLLBACK: %s\n", info.Rollback)
	}
	if svc := info.Service; svc != nil {
		fmt.Fprintf(out, "SERVICE: %s; pattern: %s; origin: %s\n", svc.Name, svc.ExchangePattern, svc.Origin)
	}
	fmt.Fprintln(out)
	rows := [][]string{}
	for _, s := range info.Steps {
		links := []string{}
		for _, l := range s.Links {
			target := l.Target
			if l.Rule != "" {
				target += " (" + l.Rule + ")"
			}
			if l.Format != "" {
				target += " [" + l.Format + "]"
			}
			links = append(links, target)
		}
		rows = append(rows, []string{s.ID, s.Kind, s.Step, strings.Join(links, ", ")})
	}
	fmt.Fprintln(out, renderTable([]string{"ID", "KIND", "STEP", "NEXT"}, rows, nil, nil))
	for _, s := range info.Steps {
		if m := s.Mapping; m != nil {
			fmt.Fprintf(out, "MAP: %s; step: %s; language: %s; %s -> %s; origin: %s\n", m.Name, s.ID, m.Language, m.Input, m.Output, m.Origin)
		}
		if svc := s.Service; svc != nil && s.Kind != "source" {
			fmt.Fprintf(out, "SERVICE: %s; step: %s; pattern: %s; origin: %s\n", svc.Name, s.ID, svc.ExchangePattern, svc.Origin)
		}
		if c := s.Compensate; c != nil {
			fmt.Fprintf(out, "COMPENSATE: %s; step: %s; retries: %d; delay: %d ms; route: %s\n", c.ID, s.ID, c.Redeliveries, c.DelayMillis, c.Target)
		}
	}
	describeError := func(e *api.ErrorInfo) {
		fmt.Fprintf(out, "\nERROR: %s; retries: %d; delay: %d ms; route: %s", e.ID, e.Redeliveries, e.DelayMillis, e.Target)
		if len(e.Matches) > 0 {
			fmt.Fprintf(out, "; takes errors by: %s", strings.Join(e.Matches, ", "))
		}
		if e.Unhandled {
			fmt.Fprint(out, "; unhandled: the message still fails")
		}
		fmt.Fprintln(out)
	}
	for i := range info.ErrorHandlers {
		describeError(&info.ErrorHandlers[i])
	}
	if info.Error != nil {
		describeError(info.Error)
	}
	fmt.Fprintln(out, "\nCONFIGURATION (values omitted):")
	if len(info.Configuration) == 0 {
		fmt.Fprintln(out, "  No required options or environment fallbacks.")
	}
	for _, c := range info.Configuration {
		fmt.Fprintf(out, "  %s: %s (required: %t)", c.StepID, c.Option, c.Required)
		if c.Environment != "" {
			fmt.Fprintf(out, "; environment fallback: %s", c.Environment)
		}
		fmt.Fprintln(out)
	}
	describeCapabilities(out, info)
}

// describeCapabilities writes the flow's part of the capability manifest, one
// line per capability.
func describeCapabilities(out io.Writer, info *api.FlowInfo) {
	fmt.Fprintln(out, "\nCAPABILITIES (outside the process):")
	n := 0
	for _, s := range info.Steps {
		if s.CapabilitiesUndeclared {
			fmt.Fprintf(out, "  %s: undeclared (the step declares no capabilities)\n", s.ID)
			n++
		}
		for _, c := range s.Capabilities {
			fmt.Fprintf(out, "  %s: %s\n", s.ID, c)
			n++
		}
	}
	if n == 0 {
		fmt.Fprintln(out, "  None: the flow touches nothing outside the process.")
	}
}
