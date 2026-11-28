package cli

import (
	"strings"
	"testing"

	"dif/engine"
)

func TestFormatStepDiffIncludesVars(t *testing.T) {
	st := engine.StepTrace{
		StepID:      "vars",
		Kind:        "action",
		URI:         "setvar",
		BodyBefore:  "same",
		BodyAfter:   "same",
		VarsAdded:   map[string]any{"customerId": "C042"},
		VarsChanged: map[string]engine.HeaderDiff{"count": {Before: 1, After: 2}},
		VarsRemoved: []string{"tmp"},
	}
	diff := formatStepDiff(st, false)
	for _, want := range []string{`+var.customerId="C042"`, `~var.count: 1 -> 2`, `-var.tmp`} {
		if !strings.Contains(diff, want) {
			t.Errorf("formatStepDiff = %q, want substring %q", diff, want)
		}
	}
}
