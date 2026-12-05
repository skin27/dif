// Reading the options of a flow, and the integers DIL may write as text.

package impl

import (
	"fmt"
	"strconv"
	"strings"
)

// OptionError is a flow option (or the integration field that gives its
// default) with a value that is not one of those the flow allows. Its text
// never shows the value, which may be anything.
type OptionError struct {
	Option  string   // such as headers
	Allowed []string // the values allowed
}

func (e *OptionError) Error() string {
	quoted := make([]string, len(e.Allowed))
	for i, a := range e.Allowed {
		quoted[i] = strconv.Quote(a)
	}
	return "options." + e.Option + ": want " + strings.Join(quoted, " or ")
}

// headerMode reads flow.options.headers: "open" (the default, also for none)
// or "scoped", in any case; it reports whether the headers are scoped.
func headerMode(v any) (scoped bool, err error) {
	if v == nil {
		return false, nil
	}
	s, _ := v.(string)
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "open":
		return false, nil
	case "scoped":
		return true, nil
	}
	return false, &OptionError{Option: "headers", Allowed: []string{"open", "scoped"}}
}

// historyOption reads flow.options.history: true or false, also as text (DIL
// converted from XML has only text); nil when the flow does not say.
func historyOption(v any) (*bool, error) { return flowBoolOption("history", v) }

// resumeOption reads flow.options.resume: true or false, as history is read;
// false when the flow does not say.
func resumeOption(v any) (bool, error) {
	on, err := flowBoolOption("resume", v)
	return on != nil && *on, err
}

// rollbackMode reads flow.options.rollback: "auto" or "manual" (case-insensitive);
// "" when the flow does not say (which defaults to auto when any step compensates).
func rollbackMode(v any) (string, error) {
	if v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", &OptionError{Option: "rollback", Allowed: []string{"auto", "manual"}}
	}
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return "", nil
	case "auto":
		return "auto", nil
	case "manual":
		return "manual", nil
	}
	return "", &OptionError{Option: "rollback", Allowed: []string{"auto", "manual"}}
}

// flowBoolOption reads a flow option that is true or false, also as text (DIL
// converted from XML has only text); nil when the flow does not have it.
func flowBoolOption(name string, v any) (*bool, error) {
	var on bool
	switch x := v.(type) {
	case nil:
		return nil, nil
	case bool:
		on = x
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "true":
			on = true
		case "false":
		default:
			return nil, &OptionError{Option: name, Allowed: []string{"true", "false"}}
		}
	default:
		return nil, &OptionError{Option: name, Allowed: []string{"true", "false"}}
	}
	return &on, nil
}

// maxFlowConcurrency is the upper bound on flow.options.concurrency.
const maxFlowConcurrency = 1024

// parseConcurrency parses flow.options.concurrency: nil (default 0 -> 1), or
// an integer (or numeric string, as DIL converted from XML uses) in 1..1024.
func parseConcurrency(v any) (int, error) {
	if v == nil {
		return 0, nil
	}
	var n int
	switch x := v.(type) {
	case float64:
		if x != float64(int(x)) || x < 1 || x > maxFlowConcurrency {
			return 0, fmt.Errorf("options.concurrency: want an integer between 1 and %d", maxFlowConcurrency)
		}
		n = int(x)
	case int:
		if x < 1 || x > maxFlowConcurrency {
			return 0, fmt.Errorf("options.concurrency: want an integer between 1 and %d", maxFlowConcurrency)
		}
		n = x
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(x))
		if err != nil || parsed < 1 || parsed > maxFlowConcurrency {
			return 0, fmt.Errorf("options.concurrency: want an integer between 1 and %d", maxFlowConcurrency)
		}
		n = parsed
	default:
		return 0, fmt.Errorf("options.concurrency: want an integer between 1 and %d", maxFlowConcurrency)
	}
	return n, nil
}

// versionText is the version of a flow as text: DIL writes it as a number.
func versionText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case string:
		return x
	}
	return fmt.Sprint(v)
}

// nonNegativeInt returns v, a JSON number or (as DIL converted from XML has
// it) a string, as an int of 0 or more.
func nonNegativeInt(v any) (int, error) {
	var n float64
	switch x := v.(type) {
	case float64:
		n = x
	case string:
		var err error
		if n, err = strconv.ParseFloat(x, 64); err != nil {
			return 0, fmt.Errorf("want an integer, got %q", x)
		}
	default:
		return 0, fmt.Errorf("want an integer, got %v", v)
	}
	if n < 0 || n != float64(int(n)) {
		return 0, fmt.Errorf("want an integer of 0 or more, got %v", v)
	}
	return int(n), nil
}
