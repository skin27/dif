package impl

import (
	"fmt"

	flowdef "dif/flows/definition"
)

// integrationGroup returns the logical group identifier of an integration:
// its ID, falling back to its Name ("" when neither is set).
func integrationGroup(in dilIntegration) string {
	if in.ID != "" {
		return in.ID
	}
	return in.Name
}

// inheritIntegration copies integration-level default options into df when
// df does not set them. Flow-level values always win.
func inheritIntegration(df *dilFlow, in dilIntegration) {
	if df.Options.Headers == nil {
		df.Options.Headers = in.Headers
	}
	if df.Options.Concurrency == nil {
		df.Options.Concurrency = in.Concurrency
	}
	if df.Options.Tenant == "" {
		df.Options.Tenant = in.Tenant
	}
	if df.Options.Environment == "" {
		df.Options.Environment = in.Environment
	}
}

// validateIntegrationSteps checks that an integration's shared error-handler
// steps contain only error steps (uri failedexchange, valid options, at most
// one catch-all) and the acyclic trees of steps reachable from them.
func validateIntegrationSteps(in dilIntegration) error {
	if len(in.Steps.Step) == 0 {
		return nil
	}
	group := integrationGroup(in)
	byIn := map[string]int{}
	outLinks := make([][]string, len(in.Steps.Step))
	errSteps := []int{}
	hasDefault := false
	stepIDs := map[string]bool{}
	for i, s := range in.Steps.Step {
		if s.ID == "" {
			return fmt.Errorf("integration %q: error step has no id", group)
		}
		if stepIDs[s.ID] {
			return fmt.Errorf("integration %q: duplicate step id %q", group, s.ID)
		}
		stepIDs[s.ID] = true
		if s.Compensate != nil {
			return fmt.Errorf("integration %q step %s: a step of an error route cannot have a compensate", group, s.ID)
		}
		switch s.Type {
		case "error":
			h, link, err := errorHandler(s, nil)
			if err != nil {
				return fmt.Errorf("integration %q step %s: %w", group, s.ID, err)
			}
			if h.Match == nil {
				if hasDefault {
					return fmt.Errorf("integration %q step %s: integration has more than one error step that takes every error", group, s.ID)
				}
				hasDefault = true
			}
			errSteps = append(errSteps, i)
			if link != "" {
				outLinks[i] = []string{link}
			}
		case flowdef.Source:
			return fmt.Errorf("integration %q step %s: integration cannot have a source step", group, s.ID)
		case flowdef.Action, flowdef.Router, flowdef.Sink:
			var ins, outs []string
			for _, l := range s.Links.Link {
				switch l.Bound {
				case "in":
					ins = append(ins, l.ID)
				case "out":
					outs = append(outs, l.ID)
				default:
					return fmt.Errorf("integration %q step %s: link %s has invalid bound %q", group, s.ID, l.ID, l.Bound)
				}
			}
			wantOut := 1
			if s.Type == flowdef.Sink {
				wantOut = 0
			} else if s.Type == flowdef.Router && len(outs) > 0 {
				wantOut = len(outs)
			}
			if len(ins) != 1 || len(outs) != wantOut {
				return fmt.Errorf("integration %q step %s: %s step needs 1 inbound and %d outbound links, has %d and %d",
					group, s.ID, s.Type, wantOut, len(ins), len(outs))
			}
			if _, dup := byIn[ins[0]]; dup {
				return fmt.Errorf("integration %q step %s: inbound link %s is used by more than one step", group, s.ID, ins[0])
			}
			byIn[ins[0]] = i
			outLinks[i] = outs
		default:
			return fmt.Errorf("integration %q step %s: unknown step type %q", group, s.ID, s.Type)
		}
	}
	seen := map[int]bool{}
	var todo []int
	for _, idx := range errSteps {
		seen[idx] = true
		for _, link := range outLinks[idx] {
			target, ok := byIn[link]
			if !ok {
				return fmt.Errorf("integration %q step %s: outbound link %s has no target", group, in.Steps.Step[idx].ID, link)
			}
			todo = append(todo, target)
		}
	}
	for len(todo) > 0 {
		cur := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if seen[cur] {
			return fmt.Errorf("integration %q step %s: error route contains a cycle", group, in.Steps.Step[cur].ID)
		}
		seen[cur] = true
		for _, link := range outLinks[cur] {
			target, ok := byIn[link]
			if !ok {
				return fmt.Errorf("integration %q step %s: outbound link %s has no target", group, in.Steps.Step[cur].ID, link)
			}
			todo = append(todo, target)
		}
	}
	if len(seen) != len(in.Steps.Step) {
		return fmt.Errorf("integration %q: %d steps not reachable from an error step", group, len(in.Steps.Step)-len(seen))
	}
	return nil
}

// flowHasCatchAll reports whether df already declares a catch-all error step
// (one with no match filters). When true, the flow overrides all integration-
// level error handlers.
func flowHasCatchAll(df dilFlow) bool {
	for _, s := range df.Steps.Step {
		if s.Type != "error" || s.FromIntegration {
			continue
		}
		o, err := parseErrorOptions(s.Options)
		if err == nil && len(o.matches) == 0 {
			return true
		}
	}
	return false
}

// mergeIntegrationSteps clones an integration's shared error-handler steps and
// appends them after df's own steps so flow-level handlers always take
// precedence. Link IDs are remapped to avoid collisions, colliding step IDs
// are disambiguated, and cloned steps are marked FromIntegration.
func mergeIntegrationSteps(df *dilFlow, in dilIntegration) {
	if len(in.Steps.Step) == 0 || flowHasCatchAll(*df) {
		return
	}
	usedStepIDs := map[string]bool{}
	usedLinkIDs := map[string]bool{}
	for _, s := range df.Steps.Step {
		usedStepIDs[s.ID] = true
		for _, l := range s.Links.Link {
			usedLinkIDs[l.ID] = true
		}
		for _, id := range s.AfterLinks {
			usedLinkIDs[id] = true
		}
		for _, id := range s.ErrorLinks {
			usedLinkIDs[id] = true
		}
		if s.Compensate != nil && s.Compensate.Link != "" {
			usedLinkIDs[s.Compensate.Link] = true
		}
	}
	linkMap := map[string]string{}
	mapLink := func(old string) string {
		if mapped, ok := linkMap[old]; ok {
			return mapped
		}
		cand := "@integration:" + old
		for n := 2; usedLinkIDs[cand]; n++ {
			cand = fmt.Sprintf("@integration:%s-%d", old, n)
		}
		usedLinkIDs[cand] = true
		linkMap[old] = cand
		return cand
	}
	mapStepID := func(old string) string {
		if !usedStepIDs[old] {
			usedStepIDs[old] = true
			return old
		}
		cand := "integration:" + old
		for n := 2; usedStepIDs[cand]; n++ {
			cand = fmt.Sprintf("integration:%s-%d", old, n)
		}
		usedStepIDs[cand] = true
		return cand
	}
	merged := make(oneOrMany[dilStep], len(df.Steps.Step), len(df.Steps.Step)+len(in.Steps.Step))
	copy(merged, df.Steps.Step)
	for _, s := range in.Steps.Step {
		c := dilStep{
			ID:              mapStepID(s.ID),
			Type:            s.Type,
			URI:             s.URI,
			Options:         cloneAnyMap(s.Options),
			FromIntegration: true,
		}
		if len(s.Links.Link) > 0 {
			c.Links.Link = make(oneOrMany[dilLink], len(s.Links.Link))
			for i, l := range s.Links.Link {
				l.ID = mapLink(l.ID)
				c.Links.Link[i] = l
			}
		}
		merged = append(merged, c)
	}
	df.Steps.Step = merged
}

func cloneAnyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneAnyValue(v)
	}
	return out
}

func cloneAnyValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneAnyMap(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = cloneAnyValue(e)
		}
		return out
	default:
		return v
	}
}
