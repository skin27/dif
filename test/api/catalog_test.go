package api_test

import (
	"context"
	"fmt"
	"testing"

	"dif/api"
	"dif/internal/dilsyntax"
)

// TestCatalogExamples runs every example of the step catalog as a user would
// after dif catalog <step> --example n > example.dil: the text compiles,
// validates without errors or warnings (dif validate --strict), and the test
// declarations in it pass (dif test). Every example has at least one test.
func TestCatalogExamples(t *testing.T) {
	n := 0
	for _, s := range api.StepCatalog() {
		for i, x := range s.Examples {
			n++
			name := fmt.Sprintf("%s-%s-%d.dil", s.Name, s.Kind, i+1)
			t.Run(name, func(t *testing.T) {
				if _, err := dilsyntax.Compile(name, []byte(x.DIL)); err != nil {
					t.Fatalf("compile: %v", err)
				}
				sources := []api.ProgramSource{{Name: name, Data: []byte(x.DIL)}}
				prepared, err := api.PrepareProgram(context.Background(), sources, api.ProgramLimits{})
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
				report, err := prepared.RunTests(context.Background())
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
	if n == 0 {
		t.Fatal("the catalog has no examples")
	}
}

// TestCoreStepsHaveExamples checks that every step of the core tier has an
// example to start from; an alias has those of its step.
func TestCoreStepsHaveExamples(t *testing.T) {
	core := 0
	for _, s := range api.StepCatalog() {
		if s.Tier != api.TierCore || s.AliasOf != "" {
			continue
		}
		core++
		if len(s.Examples) == 0 {
			t.Errorf("core step %s (%s) has no example: add steps/impl/examples/%s-%s/1-<slug>.dil", s.Name, s.Kind, s.Name, s.Kind)
		}
	}
	if core < 20 || core > 35 {
		t.Errorf("the core tier has %d steps; it is meant to be about 25", core)
	}
}
