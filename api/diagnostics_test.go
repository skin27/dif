package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
