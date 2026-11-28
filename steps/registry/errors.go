package registry

import (
	"fmt"
	"strings"
)

// Kinds of an OptionProblem.
const (
	OptionUnknown = "unknown" // the schema has no such option
	OptionType    = "type"    // the value is not of the option's type
	OptionEnum    = "enum"    // the value is not one of the option's values
	OptionRange   = "range"   // the value is less than the option's minimum
	OptionMissing = "missing" // a required option is not set
)

// OptionProblem is one problem with one option of a step.
type OptionProblem struct {
	Option  string
	Kind    string // OptionUnknown, OptionType, OptionEnum, OptionRange or OptionMissing
	Message string // such as "unknown option methd"; it shows a value only if the validation did
	// Suggestions are the options of the schema the unknown option probably
	// meant, best first.
	Suggestions []string
}

// OptionErrors is the error of options that do not match a step's schema: all
// of their problems, in a stable order.
type OptionErrors struct {
	Problems []OptionProblem
}

func (e *OptionErrors) Error() string {
	messages := make([]string, len(e.Problems))
	for i, p := range e.Problems {
		messages[i] = p.Message
	}
	return strings.Join(messages, "; ")
}

// UnknownStepError is the error of a step whose name no step is registered
// under for its kind.
type UnknownStepError struct {
	Name string // the scheme of the step's URI
	Kind string // the kind of the step: source, action, router or sink
	// Kinds are the kinds the name is registered for; empty when it is not
	// registered at all.
	Kinds []string
	// Suggestions are the registered steps the name probably meant, best first.
	Suggestions []string
}

func (e *UnknownStepError) Error() string {
	return fmt.Sprintf("no processor for %q (%s)", e.Name, e.Kind)
}

// Problem says what is wrong in words, for a diagnostic: "no step named
// htps", or "timer is no sink step; it is a source".
func (e *UnknownStepError) Problem() string {
	if len(e.Kinds) == 0 {
		return "no step named " + e.Name
	}
	return e.Name + " is no " + e.Kind + " step; it is " + strings.Join(articled(e.Kinds), " or ")
}

func articled(kinds []string) []string {
	out := make([]string, len(kinds))
	for i, k := range kinds {
		if strings.IndexByte("aeiou", k[0]) >= 0 {
			out[i] = "an " + k
		} else {
			out[i] = "a " + k
		}
	}
	return out
}
