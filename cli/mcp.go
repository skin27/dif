package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/signal"
	"strings"

	"dif/internal/mcp"
)

// runMCPCommand implements `dif mcp [--root <dir>]`, serving the Model Context
// Protocol over newline-delimited JSON-RPC 2.0 on stdin/stdout. Diagnostic and
// error output is written strictly to stderr so stdout remains clean JSON-RPC.
func runMCPCommand(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	doc, _ := findCommand("mcp")
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, commandHelp(doc)) }

	var root string
	fs.StringVar(&root, "root", "", "Confine local file path inputs to this directory")

	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "--help" || a == "-h" {
			fmt.Fprintln(stdout, commandHelp(doc))
			return 0
		}
	}

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "Error: unexpected argument %q\n\n%s\n", fs.Arg(0), commandHelp(doc))
		return 2
	}
	if stdin == nil {
		stdin = strings.NewReader("")
	}

	srv, err := mcp.New(mcp.Config{
		Version: Version,
		Root:    root,
		ErrLog:  stderr,
	})
	if err != nil {
		fmt.Fprintln(stderr, "Error:", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), serviceSignals()...)
	defer stop()

	if err := srv.Serve(ctx, stdin, stdout); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(stderr, "Error:", err)
		return 1
	}
	return 0
}
