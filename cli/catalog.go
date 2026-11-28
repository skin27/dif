package cli

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"dif/api"
	names "dif/internal/suggest"
)

// exampleArgument gives --example its value when it stands without one: the
// number after it, else 1, so that "catalog content --example" prints the
// first example and "catalog content --example 2" the second.
func exampleArgument(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return append(out, args[i:]...)
		}
		if a == "--example" || a == "-example" {
			n := "1"
			if i+1 < len(args) {
				if _, err := strconv.Atoi(args[i+1]); err == nil {
					n = args[i+1]
					i++
				}
			}
			a += "=" + n
		}
		out = append(out, a)
	}
	return out
}

// tierSteps returns the steps of a tier; aliases are left out, as the step
// they are another name of is listed.
func tierSteps(steps []api.StepInfo, tier string) []api.StepInfo {
	var out []api.StepInfo
	for _, s := range steps {
		if s.Tier == tier && s.AliasOf == "" {
			out = append(out, s)
		}
	}
	return out
}

// suggestSteps returns the names of steps that name probably meant.
func suggestSteps(name string, steps []api.StepInfo) []string {
	var all []string
	for _, s := range steps {
		if !slices.Contains(all, s.Name) {
			all = append(all, s.Name)
		}
	}
	return names.Closest(name, all, 3)
}

// stepExample returns example n of the steps of one name, numbered over its
// kinds in the order of the catalog.
func stepExample(steps []api.StepInfo, arg string) (api.StepExample, error) {
	n, err := strconv.Atoi(arg)
	if err != nil || n < 1 {
		return api.StepExample{}, fmt.Errorf("--example wants a number from 1, not %q", arg)
	}
	var examples []api.StepExample
	for _, s := range steps {
		examples = append(examples, s.Examples...)
	}
	name := steps[0].Name
	switch {
	case len(examples) == 0 && steps[0].AliasOf != "":
		return api.StepExample{}, fmt.Errorf("step %s is another name of %s: see catalog %s", name, steps[0].AliasOf, steps[0].AliasOf)
	case len(examples) == 0:
		return api.StepExample{}, fmt.Errorf("step %s has no examples", name)
	case n > len(examples):
		return api.StepExample{}, fmt.Errorf("step %s has %s; there is no example %d", name, plural(len(examples), "example"), n)
	}
	return examples[n-1], nil
}

// catalogText returns the steps as a table; tier is the tier they were
// selected by, "" for all.
func catalogText(steps []api.StepInfo, tier string) string {
	header := []string{"NAME", "TYPE", "TIER", "PATTERN", "DESCRIPTION"}
	title := "DIF STEP CATALOG"
	if tier != "" {
		header = slices.Delete(header, 2, 3)
		title += ": " + strings.ToUpper(tier) + " TIER"
	}
	rows := make([][]string, len(steps))
	for i, s := range steps {
		rows[i] = []string{s.Name, strings.ToUpper(s.Kind), s.Tier, cmp.Or(s.Pattern, "-"), shorten(firstSentence(s.Description), 60)}
		if tier != "" {
			rows[i] = slices.Delete(rows[i], 2, 3)
		}
	}
	text := title + "\n\n" + renderTable(header, rows, nil, nil) + "\n\n" + plural(len(steps), "step")
	if tier == api.TierCore {
		return text + "\nUse 'catalog <step>' for one of them and 'catalog <step> --example' for a flow with a test to try."
	}
	return text + "\nStart with the steps to learn first: catalog --tier core."
}

// stepsText returns the descriptions of the kinds of one step, their examples
// numbered as --example numbers them.
func stepsText(steps []api.StepInfo) string {
	texts := make([]string, len(steps))
	first := 1
	for i, s := range steps {
		texts[i] = stepText(s, first)
		first += len(s.Examples)
	}
	return strings.Join(texts, "\n\n")
}

// stepText returns the description, options and examples of a step; its
// first example has the number first.
func stepText(s api.StepInfo, first int) string {
	text := "STEP: " + s.Name + "\nTYPE: " + strings.ToUpper(s.Kind) + "\n"
	if s.Pattern != "" {
		text += "PATTERN: " + s.Pattern + "\n"
	}
	text += "TIER: " + s.Tier + "\n"
	if s.AliasOf != "" {
		text += "ALIAS OF: " + s.AliasOf + "\n"
	}
	if len(s.Aliases) > 0 {
		text += "ALIASES: " + strings.Join(s.Aliases, ", ") + "\n"
	}
	if x := exchangeText(s); x != "" {
		text += "EXCHANGE: " + x + "\n"
	}
	text += "CAPABILITIES: " + capabilitiesText(s) + "\n"
	if len(s.Connections) > 0 {
		text += "CONNECTIONS: " + strings.Join(s.Connections, ", ") + "\n"
	}
	if e := effectText(s); e != "" {
		text += "EFFECT: " + e + "\n"
	}
	text += "\n" + s.Description + "\n\nOptions:"
	if len(s.Options) == 0 {
		text += " none"
	} else {
		rows := make([][]string, len(s.Options))
		for i, o := range s.Options {
			req := "no"
			if o.Required {
				req = "yes"
			}
			rows[i] = []string{o.Name, o.Type, defaultText(o), req, cmp.Or(valuesText(o), "-"), o.Description}
		}
		text += "\n" + indent(renderTable([]string{"NAME", "TYPE", "DEFAULT", "REQUIRED", "VALUES", "DESCRIPTION"}, rows, nil, nil), "  ")
	}
	if len(s.Examples) > 0 {
		text += "\n\nExamples:"
		for i, x := range s.Examples {
			text += fmt.Sprintf("\n  %d. %s", first+i, x.Title)
		}
		text += fmt.Sprintf("\n  Print one as a flow with its test: catalog %s --example %d", s.Name, first)
	}
	return text
}

// exchangeText says which exchanges a step supports as an endpoint: the
// default first, marked so when the flow chooses one with the option exchange,
// or the sender's choice when it supports both without it. "" when the step
// declares none.
func exchangeText(s api.StepInfo) string {
	if len(s.Exchanges) == 0 {
		return ""
	}
	if len(s.Exchanges) == 1 {
		return s.Exchanges[0]
	}
	for _, o := range s.Options {
		if o.Name == "exchange" {
			return s.Exchanges[0] + " (default), " + strings.Join(s.Exchanges[1:], ", ") + "; option exchange"
		}
	}
	return strings.Join(s.Exchanges, ", ") + " (the sender's choice)"
}

// capabilitiesText says what a step touches outside the process with its
// default options.
func capabilitiesText(s api.StepInfo) string {
	switch {
	case s.Capabilities == nil:
		return "undeclared (a policy refuses the step)"
	case len(s.Capabilities) == 0:
		return "none (it touches nothing outside the process)"
	}
	return strings.Join(s.Capabilities, ", ") + " (with its default options)"
}

// effectText says what is known of what a step does to a message, with its
// default options; "" when nothing is.
func effectText(s api.StepInfo) string {
	e := s.Effect
	if e == nil {
		return ""
	}
	var parts []string
	if e.Needs != "" {
		need := "needs a " + e.Needs + " body"
		if e.Tolerant {
			need += " (another gives a useless result)"
		}
		parts = append(parts, need)
	}
	switch {
	case e.KeepsBody:
		parts = append(parts, "keeps the body")
	case e.Makes != "" && e.Media != "":
		parts = append(parts, "makes a "+e.Makes+" body ("+e.Media+")")
	case e.Makes != "":
		parts = append(parts, "makes a "+e.Makes+" body")
	}
	if s.Kind != "source" {
		switch e.Headers {
		case "keep":
			parts = append(parts, "keeps the other headers")
		case "add":
			parts = append(parts, "may add headers")
		case "remove":
			parts = append(parts, "may remove headers")
		}
	}
	if e.Stops {
		parts = append(parts, "drops the message")
	} else if e.Reply {
		parts = append(parts, "may choose the reply or end the message before the end of the flow")
	}
	return strings.Join(parts, "; ")
}

// defaultText is the default of an option as the catalog shows it.
func defaultText(o api.OptionInfo) string {
	switch {
	case o.Default == "":
		return `""`
	case o.Default != nil:
		return fmt.Sprint(o.Default)
	}
	return "-"
}

// valuesText is what values an option may have, when its schema restricts
// them: its enum, or its minimum.
func valuesText(o api.OptionInfo) string {
	if len(o.Enum) > 0 {
		values := make([]string, len(o.Enum))
		for i, v := range o.Enum {
			values[i] = fmt.Sprint(v)
		}
		return strings.Join(values, ", ")
	}
	if o.Minimum != nil {
		return ">= " + strconv.FormatFloat(*o.Minimum, 'f', -1, 64)
	}
	return ""
}
