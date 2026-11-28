package cli

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"dif/api"
	"dif/engine"
)

// parseList parses the arguments of list and ps: an optional state (started,
// paused or stopped) and an optional --group <name> filter.
func parseList(args []string) (state api.State, group string, err error) {
	var rawState string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--group":
			if i++; i == len(args) {
				return "", "", fmt.Errorf("--group needs a value")
			}
			group = args[i]
		case strings.HasPrefix(a, "-"):
			return "", "", fmt.Errorf("unknown option '%s'", a)
		case rawState == "":
			rawState = a
		default:
			return "", "", fmt.Errorf("unexpected argument '%s'", a)
		}
	}
	state = api.State(rawState)
	if state != "" && state != api.Started && state != api.Paused && state != api.Stopped {
		return "", "", fmt.Errorf("unknown state '%s'; use started, paused or stopped", rawState)
	}
	return state, group, nil
}

// parseStats parses the arguments of stats: an optional flow id or --group <name>.
func parseStats(args []string) (flow, group string, err error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--group":
			if i++; i == len(args) {
				return "", "", fmt.Errorf("--group needs a value")
			}
			group = args[i]
		case strings.HasPrefix(a, "-"):
			return "", "", fmt.Errorf("unknown option '%s'", a)
		case flow == "":
			flow = a
		default:
			return "", "", fmt.Errorf("unexpected argument '%s'", a)
		}
	}
	if flow != "" && group != "" {
		return "", "", fmt.Errorf("cannot specify both a flow and --group")
	}
	return flow, group, nil
}

// groupsText returns the integration groups as a table, for "group list".
func groupsText(groups []api.GroupStatus) string {
	if len(groups) == 0 {
		return "No integration groups loaded."
	}
	rows := make([][]string, len(groups))
	for i, g := range groups {
		rows[i] = []string{
			g.Group,
			strconv.Itoa(g.Flows),
			strconv.Itoa(g.Started),
			strconv.Itoa(g.Paused),
			strconv.Itoa(g.Stopped),
			count(g.Completed),
			count(g.Failed),
		}
	}
	return "GROUPS\n\n" +
		renderTable([]string{"GROUP", "FLOWS", "STARTED", "PAUSED", "STOPPED", "COMPLETED", "FAILED"}, rows,
			[]bool{false, true, true, true, true, true, true}, nil) +
		"\n\n" + plural(len(groups), "group")
}

// groupsStatsText returns aggregated message statistics per integration group.
func groupsStatsText(groups []api.GroupStatus) string {
	if len(groups) == 0 {
		return "No integration groups loaded."
	}
	rows := make([][]string, len(groups))
	var totalFlows int
	var completed, failed int64
	for i, g := range groups {
		rows[i] = []string{
			g.Group,
			strconv.Itoa(g.Flows),
			count(g.Completed),
			count(g.Failed),
			count(g.Completed + g.Failed),
		}
		totalFlows += g.Flows
		completed += g.Completed
		failed += g.Failed
	}
	return "DIF GROUP STATISTICS\n\n" + renderTable(
		[]string{"GROUP", "FLOWS", "COMPLETED", "FAILED", "TOTAL"},
		rows,
		[]bool{false, true, true, true, true},
		[]string{"TOTAL", strconv.Itoa(totalFlows), count(completed), count(failed), count(completed + failed)},
	)
}

// groupStatsText returns per-flow statistics for one integration group.
func groupStatsText(name string, flows []api.FlowStatus) string {
	rows := make([][]string, len(flows))
	var completed, failed int64
	for i, f := range flows {
		rows[i] = []string{f.ID, count(f.Completed), count(f.Failed), count(f.Completed + f.Failed)}
		completed += f.Completed
		failed += f.Failed
	}
	return "GROUP: " + name + "\n\n" + renderTable(
		[]string{"FLOW", "COMPLETED", "FAILED", "TOTAL"},
		rows,
		[]bool{false, true, true, true},
		[]string{"TOTAL", count(completed), count(failed), count(completed + failed)},
	)
}

func handleShellGroup(fields []string, eng *api.Engine, flowLogOf func(string) (*flowLog, error), groupError func(error), con *console) {
	if len(fields) == 0 {
		con.usage("group", "missing subcommand (use list, stats, start, pause, resume or stop)")
		return
	}
	sub := fields[0]
	rest := fields[1:]
	switch sub {
	case "list":
		if len(rest) > 0 {
			con.usage("group", "unexpected argument '%s'", rest[0])
			return
		}
		con.block(groupsText(eng.ListGroups()))
	case "stats":
		if len(rest) > 1 {
			con.usage("group", "unexpected argument '%s'", rest[1])
			return
		}
		if len(rest) == 0 {
			con.block(groupsStatsText(eng.ListGroups()))
			return
		}
		name := rest[0]
		rs := eng.GroupFlows(name)
		if len(rs) == 0 {
			groupError(missingGroupError(eng, name))
			return
		}
		statuses := make([]api.FlowStatus, len(rs))
		for i, r := range rs {
			statuses[i] = r.Status()
		}
		con.block(groupStatsText(name, statuses))
	case "start", "pause", "resume":
		if len(rest) < 1 {
			con.usage("group", "missing group name argument")
			return
		}
		if len(rest) > 1 {
			con.usage("group", "unexpected argument '%s'", rest[1])
			return
		}
		name := rest[0]
		var err error
		var verb string
		switch sub {
		case "start":
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			err = eng.StartGroupByID(ctx, name)
			cancel()
			verb = "started"
		case "pause":
			err = eng.PauseGroup(name)
			verb = "paused"
		case "resume":
			err = eng.ResumeGroup(name)
			verb = "resumed"
		}
		if err != nil {
			groupError(err)
			return
		}
		reportGroupAction(eng, name, verb, "", flowLogOf, con)
	case "stop":
		force := slices.Contains(rest, "--force")
		rest = slices.DeleteFunc(slices.Clone(rest), func(f string) bool { return f == "--force" })
		if len(rest) < 1 {
			con.usage("group", "missing group name argument")
			return
		}
		if len(rest) > 1 {
			con.usage("group", "unexpected argument '%s'", rest[1])
			return
		}
		name := rest[0]
		var err error
		note := ""
		if force {
			err = eng.ForceStopGroup(name)
			note = " (forced)"
		} else {
			err = eng.StopGroup(name)
		}
		if err != nil {
			groupError(err)
			return
		}
		reportGroupAction(eng, name, "stopped", note, flowLogOf, con)
	default:
		con.usage("group", "unknown subcommand '%s'; use list, stats, start, pause, resume or stop", sub)
	}
}

func reportGroupAction(eng *api.Engine, group, verb, note string, flowLogOf func(string) (*flowLog, error), con *console) {
	rs := eng.GroupFlows(group)
	names := make([]string, len(rs))
	for i, r := range rs {
		names[i] = r.ID()
		if l, err := flowLogOf(r.ID()); err == nil {
			l.logger.Printf("flow %s %s (group %s)%s", r.ID(), r.State(), group, note)
		}
	}
	con.say("integration %s %s (%s: %s)%s", group, verb, plural(len(names), "flow"), strings.Join(names, ", "), note)
}

func missingGroupError(eng *api.Engine, name string) error {
	// Delegate to PauseGroup/requireGroup error semantics via engine so suggestions match.
	// Using a fresh GroupNotFoundError built from ListGroups keeps it read-only.
	groups := eng.ListGroups()
	known := make([]string, len(groups))
	for i, g := range groups {
		known[i] = g.Group
	}
	// Check via engine.GroupNotFoundError without mutating any state.
	var suggestions []string
	for _, k := range known {
		if strings.Contains(strings.ToLower(k), strings.ToLower(name)) || strings.Contains(strings.ToLower(name), strings.ToLower(k)) {
			suggestions = append(suggestions, k)
		}
	}
	return &engine.GroupNotFoundError{Group: name, Suggestions: suggestions}
}
