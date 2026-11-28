package cli

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"dif/api"
)

// parseErrors parses the arguments of the errors command: an optional flow
// id, --last n (0: every record kept) and --output text|json.
func parseErrors(args []string) (flow string, last int, output string, err error) {
	output = "text"
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--last" || a == "--output":
			if i++; i == len(args) {
				return "", 0, "", fmt.Errorf("%s needs a value", a)
			}
			if a == "--output" {
				if output = args[i]; output != "text" && output != "json" {
					return "", 0, "", fmt.Errorf("--output must be text or json")
				}
				continue
			}
			if last, err = strconv.Atoi(args[i]); err != nil || last < 1 {
				return "", 0, "", fmt.Errorf("--last needs a positive number, not '%s'", args[i])
			}
		case strings.HasPrefix(a, "-"):
			return "", 0, "", fmt.Errorf("unknown option '%s'", a)
		case flow == "":
			flow = a
		default:
			return "", 0, "", fmt.Errorf("unexpected argument '%s'", a)
		}
	}
	return flow, last, output, nil
}

// errorsText returns the recorded failures as a table, oldest first. It shows
// no error text: --output json has it.
func errorsText(records []api.ErrorRecord, flow string) string {
	if len(records) == 0 {
		if flow != "" {
			return "No errors recorded for flow " + flow + "."
		}
		return "No errors recorded."
	}
	rows := make([][]string, len(records))
	for i, r := range records {
		tries := "-"
		if r.Attempts > 0 {
			tries = strconv.Itoa(r.Attempts)
		}
		rows[i] = []string{r.Time.Format("15:04:05"), r.Flow, cmp.Or(r.Step, "-"), r.Class, cmp.Or(r.Handler, "-"), tries, r.Outcome, shortID(r.MessageID)}
	}
	return renderTable([]string{"TIME", "FLOW", "STEP", "CLASS", "HANDLER", "TRIES", "OUTCOME", "MESSAGE-ID"}, rows, []bool{false, false, false, false, false, true}, nil) +
		"\n\n" + plural(len(records), "error") + "; use --output json for the error text and the full ids"
}

// shortID shortens a message id to its first six characters.
func shortID(id string) string {
	if id == "" {
		return "-"
	}
	if utf8.RuneCountInString(id) <= 7 {
		return id
	}
	return string([]rune(id)[:6]) + "…"
}
