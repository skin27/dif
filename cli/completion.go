package cli

import (
	"dif/api"
	"dif/internal/diagram"
	"dif/internal/transpile/camel"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
)

// completionSuggestions explores commands in DIF's interactive shell.
func completionSuggestions(line string) ([]string, error) {
	args, err := utilityArguments(line)
	if err != nil {
		return nil, err
	}
	if len(line) > 0 && unicode.IsSpace(rune(line[len(line)-1])) {
		args = append(args, "")
	}
	if len(args) == 0 {
		args = []string{""}
	}
	prefix := args[len(args)-1]
	var choices []string
	if len(args) == 1 {
		for _, c := range commands {
			choices = append(choices, c.name)
		}
	} else {
		previous := args[len(args)-2]
		switch {
		case previous == "--output" && args[0] != "convert" && args[0] != "diagram" && args[0] != "export":
			choices = []string{"text", "json"}
		case previous == "--to" && args[0] == "export":
			choices = []string{camel.FormatYAML, camel.FormatXML}
		case previous == "--to" && args[0] == "convert":
			choices = []string{"dil", "json", "yaml", "xml"}
		case previous == "--queue-scheme":
			choices = []string{camel.QueueSchemeSEDA, camel.QueueSchemeJMS, camel.QueueSchemeActiveMQ}
		case previous == "--template":
			choices = []string{"hello", "timer", "file", "http"}
		case previous == "--level":
			choices = []string{diagram.LevelStep, diagram.LevelFlow}
		case previous == "--format" && args[0] == "history":
			choices = []string{"tree", "mermaid", "json"}
		case previous == "--by" && args[0] == "analytics":
			choices = []string{"flow", "step", "hour", "field"}
		case previous == "--format":
			choices = []string{diagram.FormatMermaid, diagram.FormatMarkdown}
		case previous == "--tier":
			choices = []string{api.TierCore, api.TierExtended}
		case previous == "--status" && args[0] == "history":
			choices = historyStatuses
		case previous == "--status" && args[0] == "replay":
			choices = []string{"failed", "handled"}
		case args[0] == "help":
			for _, c := range commands {
				choices = append(choices, c.name)
			}
		case args[0] == "eval" && len(args) == 2:
			choices = []string{"simple", "map", "difmap/1", "xpath", "jsonpath"}
		case args[0] == "group" && len(args) == 2:
			choices = []string{"list", "stats", "start", "pause", "resume", "stop"}
		case strings.HasPrefix(prefix, "-"):
			choices = []string{"--help"}
			switch args[0] {
			case "init":
				choices = append(choices, "--template", "--id")
			case "validate", "describe", "catalog", "version", "test":
				choices = append(choices, "--output")
				if args[0] == "validate" {
					choices = append(choices, "--strict")
				}
				if args[0] == "catalog" {
					choices = append(choices, "--tier", "--example", "--docs")
				}
			case "trace":
				choices = append(choices, "--flow", "--test", "--body", "--header", "--mock", "--mock-error", "--output")
			case "debug":
				choices = append(choices, "--flow", "--test", "--break", "--break-on-error", "--body", "--header", "--mock", "--mock-error")
			case "msg":
				choices = append(choices, "--header", "--clear")
			case "convert":
				choices = append(choices, "--to", "--output")
			case "export":
				choices = append(choices, "--to", "--flow", "--queue-scheme", "--strict", "--output")
			case "diagram":
				choices = append(choices, "--level", "--flow", "--format", "--output")
			case "stop", "group":
				choices = append(choices, "--force")
			case "log":
				choices = append(choices, "--lines")
			case "list", "ps", "stats":
				choices = append(choices, "--group")
			case "errors":
				choices = append(choices, "--group", "--last", "--output")
			case "history":
				choices = append(choices, "--dir", "--config", "--at", "--state", "--blame", "--lineage", "--format", "--flow", "--step", "--status", "--correlation", "--since", "--where", "--last", "--all", "--output")
			case "analytics":
				choices = append(choices, "--dir", "--config", "--address", "--flow", "--since", "--until", "--by", "--output")
			case "replay":
				choices = append(choices, "--address", "--flow", "--status", "--incomplete", "--step", "--since", "--until", "--limit", "--from", "--state", "--after", "--set", "--unset", "--body", "--dry-run", "--force", "--timeout", "--output")
			case "rollback":
				choices = append(choices, "--address", "--flow", "--to", "--incomplete", "--force", "--dry-run", "--timeout", "--output")
			}
		case args[0] == "catalog":
			for _, s := range api.StepCatalog() {
				choices = append(choices, s.Name)
			}
		case args[0] == "explain":
			choices = api.DiagnosticCodes()
		case args[0] == "list" || args[0] == "ps":
			choices = []string{"started", "paused", "stopped"}
		case args[0] == "init" || args[0] == "validate" || args[0] == "describe" || args[0] == "diagram" || args[0] == "convert" || args[0] == "export" || args[0] == "run" || args[0] == "load" || args[0] == "test" || args[0] == "trace" || args[0] == "debug":
			dir := filepath.Dir(prefix)
			entries, err := os.ReadDir(dir)
			if err != nil {
				return nil, err
			}
			for _, entry := range entries {
				candidate := prefix[:strings.LastIndexAny(prefix, `/\`)+1] + entry.Name()
				if entry.IsDir() {
					candidate += string(filepath.Separator)
				}
				choices = append(choices, candidate)
			}
		}
	}
	result := []string{}
	seen := map[string]bool{}
	for _, choice := range choices {
		if strings.HasPrefix(choice, prefix) && !seen[choice] {
			result = append(result, choice)
			seen[choice] = true
		}
	}
	sort.Strings(result)
	return result, nil
}
