package impl

import (
	"errors"
	"strings"
	"testing"
)

func TestParseFlowHistoryOption(t *testing.T) {
	yes, no := true, false
	valid := []struct {
		name, opts string
		want       *bool
	}{
		{"omitted", "", nil},
		{"true", `"history":true`, &yes},
		{"false", `"history":false`, &no},
		{"text true", `"history":"true"`, &yes}, // DIL converted from XML has only text
		{"text false", `"history":" False "`, &no},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			f, err := Parse(flowWithOptions(tc.opts), Options{}, newNoop)
			if err != nil {
				t.Fatalf("Parse(%s): %v", tc.opts, err)
			}
			if (f.History == nil) != (tc.want == nil) || f.History != nil && *f.History != *tc.want {
				t.Errorf("History = %v, want %v", f.History, tc.want)
			}
		})
	}
	for _, opts := range []string{`"history":"yes"`, `"history":1`, `"history":""`, `"history":["true"]`} {
		t.Run("invalid_"+opts, func(t *testing.T) {
			_, err := Parse(flowWithOptions(opts), Options{}, newNoop)
			var oe *OptionError
			if !errors.As(err, &oe) || oe.Option != "history" || !strings.HasSuffix(err.Error(), `options.history: want "true" or "false"`) {
				t.Errorf("Parse(%s): err = %v, want an option error for history", opts, err)
			}
		})
	}
}

func TestParseFlowResumeOption(t *testing.T) {
	for opts, want := range map[string]bool{
		"":                  false,
		`"resume":true`:     true,
		`"resume":false`:    false,
		`"resume":"true"`:   true, // DIL converted from XML has only text
		`"resume":" True "`: true,
		`"resume":"false"`:  false,
	} {
		f, err := Parse(flowWithOptions(opts), Options{}, newNoop)
		if err != nil || f.Resume != want {
			t.Errorf("Parse(%s): Resume = %v, %v; want %v", opts, f, err, want)
		}
	}
	for _, opts := range []string{`"resume":"yes"`, `"resume":1`, `"resume":""`, `"resume":["true"]`} {
		_, err := Parse(flowWithOptions(opts), Options{}, newNoop)
		var oe *OptionError
		if !errors.As(err, &oe) || oe.Option != "resume" || !strings.HasSuffix(err.Error(), `options.resume: want "true" or "false"`) {
			t.Errorf("Parse(%s): err = %v, want an option error for resume", opts, err)
		}
	}
}
