package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestPrepareProgramReportsEveryStepProblem: validation reports the unknown
// steps and the option problems of all steps of all flows, each where it is
// written, while the error reads as that of the first.
func TestPrepareProgramReportsEveryStepProblem(t *testing.T) {
	path := filepath.Join(t.TempDir(), "two.dil")
	src := `flow one {
  timer:t(perid: 5) -> htps:/x(connection: "missing") as call -> log
}
flow two {
  timer:t -> setbody(language: "groovy") -> setheader -> log(level: "INFO")
}
`
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := PrepareProgram(context.Background(), []ProgramSource{{Name: path, Path: path}}, ProgramLimits{})
	var de *DiagnosticsError
	if !errors.As(err, &de) {
		t.Fatalf("err = %T %v", err, err)
	}
	if want := path + `: integration "": flow one: step timer-1: timer: unknown option perid`; err.Error() != want {
		t.Errorf("err = %q, want %q", err, want)
	}
	type found struct {
		flow, step, code, option, hint string
		line, col                      int
	}
	want := []found{
		{"one", "timer-1", CodeUnknownOption, "perid", "did you mean period?", 2, 11},
		// Its unknown connection is moot: the step is unknown.
		{"one", "call", CodeUnknownStep, "", "did you mean https?", 2, 24},
		{"two", "setbody-1", CodeOptionEnum, "language", "", 5, 22},
		{"two", "setheader-1", CodeMissingOption, "name", "", 5, 45},
		{"two", "log-1", CodeUnknownOption, "level", "", 5, 62},
	}
	ds := ErrorDiagnostics(err)
	if len(ds) != len(want) {
		t.Fatalf("diagnostics: %v", ds)
	}
	for i, w := range want {
		d := ds[i]
		got := found{d.Flow, d.Step, d.Code, d.Option, d.Hint, d.Line, d.Col}
		if got != w || d.File != path || d.Severity != SeverityError {
			t.Errorf("diagnostic %d = %+v, want %+v", i, d, w)
		}
		if strings.Contains(d.Message, "groovy") {
			t.Errorf("diagnostic %d shows a value: %s", i, d.Message)
		}
	}

	// A syntax error is a diagnostic too.
	if err := os.WriteFile(path, []byte("flow one {\n  timer:t ->\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = PrepareProgram(context.Background(), []ProgramSource{{Name: path, Path: path}}, ProgramLimits{})
	ds = ErrorDiagnostics(err)
	if len(ds) != 1 || ds[0].Code != CodeSyntaxError || ds[0].File != path || ds[0].Line != 3 || ds[0].Col != 1 {
		t.Errorf("syntax error: %v %+v", err, ds)
	}
	if ErrorDiagnostics(errors.New("other")) != nil {
		t.Error("an error without diagnostics has some")
	}
}

func TestExplainDiagnostic(t *testing.T) {
	for _, code := range DiagnosticCodes() {
		text, ok := ExplainDiagnostic(code)
		if !ok || text == "" || strings.Count(text, "\n") > 1 {
			t.Errorf("%s: %q", code, text)
		}
	}
	if _, ok := ExplainDiagnostic("nope"); ok {
		t.Error("nope is explained")
	}
	if s := SuggestDiagnosticCodes("unknown-opton"); len(s) == 0 || s[0] != CodeUnknownOption {
		t.Errorf("suggestions: %v", s)
	}
}

// TestDiagnosticOfABlockStepIsAtItsCall: a step of a block is not written in
// the flow, so a diagnostic about it, and the debugger's source context, point
// at the call of the block. A step of the flow whose id has a slash is found
// where it is written.
func TestDiagnosticOfABlockStepIsAtItsCall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "block.dil")
	src := `processor tagging {
  parameters: []
  steps: [
    {id: "first", uri: "setheader", options: {name: "a", value: "1"}}
    {uri: "setheader", options: {name: "b", value: "${header.nowhere}"}}
  ]
}

flow one {
  timer:t as in
    -> processor:tagging as intake
    -> setheader(name: "c", value: "${header.nowhere}") as "a/b"
    -> log
}
`
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareProgram(context.Background(), []ProgramSource{{Name: path, Path: path}}, ProgramLimits{})
	if err != nil {
		t.Fatal(err)
	}
	type found struct {
		step, code string
		line, col  int
	}
	var got []found
	for _, d := range prepared.Info().Diagnostics {
		got = append(got, found{d.Step, d.Code, d.Line, d.Col})
		if d.File != path {
			t.Errorf("diagnostic %+v: file %q", d, d.File)
		}
	}
	want := []found{
		{"intake/2", "header-not-set", 11, 8}, // at processor of the call
		{"a/b", "header-not-set", 12, 8},      // where it is written
	}
	if !slices.Equal(got, want) {
		t.Fatalf("diagnostics = %+v, want %+v", got, want)
	}

	sc, ok := prepared.StepSourceContext("one", "intake/first", 0)
	if !ok || sc.Line != 11 || sc.Col != 8 || len(sc.Lines) != 1 || !strings.Contains(sc.Lines[0].Text, "processor:tagging as intake") {
		t.Errorf("source context of intake/first = %+v (%v), want the line of the call", sc, ok)
	}
	if sc, ok = prepared.StepSourceContext("one", "a/b", 0); !ok || sc.Line != 12 {
		t.Errorf("source context of a/b = %+v (%v), want its own line", sc, ok)
	}
	if _, ok = prepared.StepSourceContext("one", "nope/first", 0); ok {
		t.Error("a step of a call that is not there has a source context")
	}
	if got := prepared.StepBlock("one", "intake/2"); got != "intake" {
		t.Errorf("block of intake/2 = %q", got)
	}
	if got := prepared.StepBlock("one", "a/b"); got != "" {
		t.Errorf("block of a/b = %q, want none: it is a step of the flow", got)
	}
}
