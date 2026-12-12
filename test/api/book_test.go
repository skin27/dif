package api_test

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dif/api"
)

// TestBookExamples runs the examples of the book Integration Language Design
// (testdata/book) as its readers do: every file with a test declaration
// validates without errors or warnings (dif validate --strict), builds every
// flow it has, and passes its tests (dif test). Library files, which only
// declare, are checked through the files that import them.
func TestBookExamples(t *testing.T) {
	root, err := filepath.Abs("../../testdata/book")
	if err != nil {
		t.Fatal(err)
	}
	var entries []string
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".dil" {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), "\ntest \"") {
			entries = append(entries, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("no examples with tests in testdata/book")
	}
	for _, p := range entries {
		name, _ := filepath.Rel(root, p)
		t.Run(filepath.ToSlash(name), func(t *testing.T) {
			ctx := context.Background()
			prepared, err := api.PrepareProgram(ctx, []api.ProgramSource{{Name: name, Path: p}}, api.ProgramLimits{})
			if err == nil {
				err = prepared.CheckFlowLinks(nil)
			}
			if err != nil {
				t.Fatalf("validate: %v", err)
			}
			for _, d := range prepared.Info().Diagnostics {
				if d.Severity == api.SeverityError || d.Severity == api.SeverityWarning {
					t.Errorf("validate: %s", d)
				}
			}
			runtime, err := api.NewRuntime(api.ChannelConfig{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := prepared.Load(ctx, runtime, nil, nil); err != nil {
				t.Fatalf("build: %v", err)
			}
			report, err := prepared.RunTests(ctx)
			if err != nil {
				t.Fatalf("test: %v", err)
			}
			if report.Total == 0 {
				t.Error("the example has no test declaration")
			}
			for _, r := range report.Results {
				if !r.Passed {
					t.Errorf("test %q: %v", r.Name, r.Failures)
				}
			}
		})
	}
}
