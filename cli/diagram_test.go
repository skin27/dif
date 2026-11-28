package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const catchChart = `flowchart LR
  s_in(["in<br/>rest"])
  s_charge["charge<br/>https"]
  s_queue_1[["queue-1<br/>queue"]]
  s_queue_2[["queue-2<br/>queue"]]
  s_deadletter_1[["deadletter-1<br/>deadletter"]]
  e_fallback{{"on error<br/>fallback"}}
  s_in --> s_charge
  s_charge --> s_queue_1
  s_charge -.->|"catch: 3 redeliveries"| s_queue_2
  e_fallback -.-> s_deadletter_1
`

func TestDiagramCommand(t *testing.T) {
	const catch, orders = "../testdata/examples/orders-catch.dil", "../api/testdata/dil/orders.dil"
	for _, tc := range []struct {
		args []string
		code int
		want string // in the output of a run that succeeds, else in the diagnostic
	}{
		{[]string{"diagram", catch}, 0, catchChart},
		{[]string{"diagram", "--level", "step", "--format=mermaid", catch}, 0, catchChart},
		{[]string{"diagram", catch, "--format", "markdown"}, 0, "## orders\n\n```mermaid\n" + catchChart + "```\n"},
		{[]string{"diagram", orders, "--level", "flow"}, 0, `f_submit_order -->|"service PlaceOrder"| f_place_order_provider`},
		{[]string{"diagram", orders, "--flow", "record-audit-provider"}, 0, "flowchart LR\n  s_audit_in([\"audit-in<br/>service RecordAudit\"])\n"},
		{[]string{"diagram", orders}, 0, "flowchart TB\n  subgraph f_submit_order[\"submit-order\"]\n    direction LR\n    f1_s_in"},
		// Several files and a directory are one program.
		{[]string{"diagram", catch, "../testdata/hello.dil"}, 0, "  subgraph f_hello[\"hello\"]\n    direction LR\n    f2_s_hello_source"},
		{[]string{"diagram", "../api/testdata/dil", "--level=flow"}, 0, `subgraph g_order_service_provider["order-service-provider"]`},
		{[]string{"diagram", "--help"}, 0, "Usage:\n  diagram <file|dir>..."},
		{[]string{"diagram"}, 2, "missing flow file or directory argument"},
		{[]string{"diagram", catch, "--level", "block"}, 2, "--level must be step or flow"},
		{[]string{"diagram", catch, "--format", "svg"}, 2, "--format must be mermaid or markdown"},
		{[]string{"diagram", catch, "--level", "flow", "--flow", "orders"}, 2, "--flow selects a flow of the step level"},
		{[]string{"diagram", catch, "--level"}, 2, "--level needs a value"},
		{[]string{"diagram", catch, "--unknown"}, 2, "flag provided but not defined"},
		{[]string{"diagram", "missing.dil"}, 1, "missing.dil"},
		{[]string{"diagram", t.TempDir()}, 1, "contains no visible .json, .dil, .yaml, .yml or .xml files"},
		{[]string{"diagram", orders, "--flow", "nope"}, 1, `flow "nope" not found; the flows are: submit-order,`},
	} {
		t.Run(strings.Join(tc.args[1:], " "), func(t *testing.T) {
			var out, diagnostic bytes.Buffer
			if code := Run(tc.args, nil, &out, &diagnostic); code != tc.code {
				t.Fatalf("code %d, want %d: %s", code, tc.code, diagnostic.String())
			}
			checked := &diagnostic
			if tc.code == 0 {
				checked = &out
				if diagnostic.Len() != 0 {
					t.Fatalf("diagnostic of a run that succeeded: %s", diagnostic.String())
				}
			} else if out.Len() != 0 {
				t.Fatalf("output of a run that failed: %s", out.String())
			}
			if !strings.Contains(checked.String(), tc.want) {
				t.Fatalf("missing %q in:\n%s", tc.want, checked.String())
			}
		})
	}
}

// A file path of the machine is in no chart: origins are absolute paths.
func TestDiagramShowsNoPaths(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "flow.dil")
	if err := os.WriteFile(path, []byte("flow f {\n  message as in\n    -> passthrough as out\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"diagram", path}, {"diagram", dir, "--level", "flow"}, {"diagram", path, "--format", "markdown"}} {
		var out, diagnostic bytes.Buffer
		if code := runUtility(args, &out, &diagnostic); code != 0 {
			t.Fatalf("%v: %d: %s", args, code, diagnostic.String())
		}
		if strings.Contains(out.String(), filepath.Base(dir)) || strings.Contains(out.String(), "flow.dil") {
			t.Fatalf("%v shows a path:\n%s", args, out.String())
		}
	}
}

func TestDiagramOutputNeverOverwrites(t *testing.T) {
	target := filepath.Join(t.TempDir(), "orders.md")
	args := []string{"diagram", "../testdata/examples/orders-catch.dil", "--format", "markdown", "--output", target}
	var out, diagnostic bytes.Buffer
	if code := runUtility(args, &out, &diagnostic); code != 0 || diagnostic.Len() != 0 {
		t.Fatalf("code %d: %s", code, diagnostic.String())
	}
	if want := "Created " + target + " (markdown, step level)\n"; out.String() != want {
		t.Fatalf("output %q, want %q", out.String(), want)
	}
	written, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if want := "## orders\n\n```mermaid\n" + catchChart + "```\n"; string(written) != want {
		t.Fatalf("file:\n%s\nwant:\n%s", written, want)
	}
	out.Reset()
	if code := runUtility(append(args, "--level", "flow"), &out, &diagnostic); code != 1 || out.Len() != 0 || diagnostic.Len() == 0 {
		t.Fatalf("overwrite: code %d, output %q, diagnostic %q", code, out.String(), diagnostic.String())
	}
	if after, _ := os.ReadFile(target); !bytes.Equal(after, written) {
		t.Fatal("existing file changed")
	}
}

func TestDiagramInShell(t *testing.T) {
	useLogDir(t)
	input := strings.Join([]string{
		"help", "help diagram",
		"diagram ../testdata/examples/orders-catch.dil",
		"diagram ../api/testdata/dil/orders --level flow --format markdown", // a file name defaults to .json: no such file
		"diagram ../testdata/hello --level flow",
		"diagram",
		"exit", "",
	}, "\n")
	var out, diagnostic bytes.Buffer
	if code := Run(nil, strings.NewReader(input), &out, &diagnostic); code != 0 {
		t.Fatalf("code %d: %s", code, diagnostic.String())
	}
	text := out.String()
	for _, fragment := range []string{
		"  diagram <file|dir>... [--level step|flow] [--flow id] [--format mermaid|markdown] [--output path]",
		"> help diagram\n\nUsage:\n  diagram <file|dir>...",
		"queue and topic names and file paths are never shown.",
		"'diagram hello' uses hello.json",
		"> diagram ../testdata/examples/orders-catch.dil\n\n" + catchChart,
		"orders.json",
		"> diagram ../testdata/hello --level flow\n\nflowchart LR\n  f_hello[\"hello\"]\n",
		"Error: missing flow file or directory argument",
	} {
		if !strings.Contains(text, fragment) {
			t.Fatalf("missing %q in transcript:\n%s", fragment, text)
		}
	}
	var help bytes.Buffer
	if code := Run([]string{"help"}, nil, &help, &diagnostic); code != 0 || !strings.Contains(help.String(), "  dif diagram FILE|DIR...    Draw flows as a Mermaid flowchart\n") {
		t.Fatalf("startup help (%d):\n%s", code, help.String())
	}
}

func TestDiagramCompletion(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  []string
	}{
		{"dia", []string{"diagram"}},
		{"help dia", []string{"diagram"}},
		{"diagram --", []string{"--flow", "--format", "--help", "--level", "--output"}},
		{"diagram --level ", []string{"flow", "step"}},
		{"diagram x.dil --level f", []string{"flow"}},
		{"diagram --format ", []string{"markdown", "mermaid"}},
		{"diagram --format mar", []string{"markdown"}},
		{"diagram ../testdata/hello.d", []string{"../testdata/hello.dil"}},
	} {
		got, err := completionSuggestions(tc.input)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%q: %v, want %v", tc.input, got, tc.want)
		}
	}
	// The output of diagram is a file, not a format as that of describe is.
	got, err := completionSuggestions("diagram x.dil --output ")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(got, "text") || slices.Contains(got, "json") {
		t.Fatalf("--output of diagram completes as a format: %v", got)
	}
	if got, _ := completionSuggestions("describe x.json --output "); !slices.Equal(got, []string{"json", "text"}) {
		t.Fatalf("--output of describe: %v", got)
	}
}
