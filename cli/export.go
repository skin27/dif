package cli

import (
	"context"
	"flag"
	"fmt"
	"io"

	"dif/api"
	"dif/internal/transpile/camel"
)

// runExportUtility executes `dif export <file|dir>... [--to camel-yaml|camel-xml] [--flow id] [--queue-scheme seda|jms|activemq] [--strict] [--output path]`.
func runExportUtility(args []string, stdout, stderr io.Writer) int {
	doc, _ := findCommand("export")
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, commandHelp(doc)) }

	to := camel.FormatYAML
	flowID := ""
	queueScheme := camel.QueueSchemeSEDA
	strict := false
	target := ""

	fs.StringVar(&to, "to", to, "Target format: camel-yaml or camel-xml")
	fs.StringVar(&flowID, "flow", "", "Export only the flow with this id")
	fs.StringVar(&queueScheme, "queue-scheme", queueScheme, "Camel component scheme for queue/topic/deadletter steps: seda, jms or activemq")
	fs.BoolVar(&strict, "strict", false, "Fail if any step has no direct Apache Camel mapping")
	fs.StringVar(&target, "output", "", "File to write; refuses to overwrite one")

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
	bad := func(message string) int {
		fmt.Fprintf(stderr, "Error: %s\n\n%s\n", message, commandHelp(doc))
		return 2
	}
	fail := func(err error) int { fmt.Fprintln(stderr, "Error:", err); return 1 }

	switch {
	case to != camel.FormatYAML && to != camel.FormatXML:
		return bad("--to must be camel-yaml or camel-xml")
	case queueScheme != camel.QueueSchemeSEDA && queueScheme != camel.QueueSchemeJMS && queueScheme != camel.QueueSchemeActiveMQ:
		return bad("--queue-scheme must be seda, jms or activemq")
	case len(positionals) == 0:
		return bad("missing flow file or directory argument")
	}

	sources, err := resolveTestSources(positionals)
	if err != nil {
		return fail(err)
	}
	prepared, err := api.PrepareProgram(context.Background(), sources, api.ProgramLimits{})
	if err != nil {
		return fail(err)
	}
	result, err := camel.ExportProgram(prepared, camel.Options{
		Format:      to,
		QueueScheme: queueScheme,
		Flow:        flowID,
		Strict:      strict,
	})
	if err != nil {
		return fail(err)
	}
	for _, w := range result.Warnings {
		loc := w.Flow
		if w.Step != "" {
			if loc != "" {
				loc += "/" + w.Step
			} else {
				loc = w.Step
			}
		}
		if loc != "" {
			fmt.Fprintf(stderr, "Warning [%s] %s: %s\n", w.Code, loc, w.Message)
		} else {
			fmt.Fprintf(stderr, "Warning [%s]: %s\n", w.Code, w.Message)
		}
	}
	if target == "" {
		if _, err := io.WriteString(stdout, result.Text); err != nil {
			return fail(err)
		}
		return 0
	}
	if err := createFile(target, []byte(result.Text)); err != nil {
		return fail(err)
	}
	fmt.Fprintf(stdout, "Created %s (%s)\n", target, to)
	return 0
}
