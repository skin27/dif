package cli

import (
	"context"
	"flag"
	"fmt"
	"io"

	"dif/api"
	"dif/internal/diagram"
)

// runDiagramUtility executes `dif diagram <file|dir>... [--level step|flow] [--flow id] [--format mermaid|markdown] [--output path]`.
func runDiagramUtility(args []string, stdout, stderr io.Writer) int {
	doc, _ := findCommand("diagram")
	fs := flag.NewFlagSet("diagram", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, commandHelp(doc)) }
	level, flowID, format, target := diagram.LevelStep, "", diagram.FormatMermaid, ""
	fs.StringVar(&level, "level", level, "What to draw: step or flow")
	fs.StringVar(&flowID, "flow", "", "Draw only the flow with this id (step level)")
	fs.StringVar(&format, "format", format, "Output format: mermaid or markdown")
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
	case level != diagram.LevelStep && level != diagram.LevelFlow:
		return bad("--level must be step or flow")
	case format != diagram.FormatMermaid && format != diagram.FormatMarkdown:
		return bad("--format must be mermaid or markdown")
	case flowID != "" && level == diagram.LevelFlow:
		return bad("--flow selects a flow of the step level; leave it out with --level flow")
	case len(positionals) == 0:
		return bad("missing flow file or directory argument")
	}

	sources, err := resolveTestSources(positionals)
	if err != nil {
		return fail(err)
	}
	// As describe does: the whole program must be valid, its flow links included.
	prepared, err := api.PrepareProgram(context.Background(), sources, api.ProgramLimits{})
	if err == nil {
		err = prepared.CheckFlowLinks(nil)
	}
	if err != nil {
		return fail(err)
	}
	result, err := diagram.Render(prepared.Info(), format, diagram.Options{Level: level, Flow: flowID})
	if err != nil {
		return fail(err)
	}
	for _, w := range result.Warnings {
		fmt.Fprintln(stderr, "Warning:", w)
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
	fmt.Fprintf(stdout, "Created %s (%s, %s level)\n", target, format, level)
	return 0
}
