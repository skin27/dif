// Wiring the links of a linear flow whose steps declare none.

package impl

import (
	"fmt"
	"strings"

	flowdef "dif/flows/definition"
)

// wireImplicitLinks wires a linear flow whose non-error steps omit explicit
// links. It applies only when there are at least 2 non-error steps, none of
// them declares any link, and none of them is a router. Missing step IDs are
// generated deterministically from the step URI scheme, missing step types are
// inferred from position (first: source, middle: action, last: sink), and
// sequential links (l1, l2, ...) connect each step to the next.
func wireImplicitLinks(df *dilFlow) {
	var indices []int
	for i, s := range df.Steps.Step {
		if s.Type == "error" {
			continue
		}
		if len(s.Links.Link) > 0 || s.Type == flowdef.Router || s.Compensate != nil {
			return
		}
		indices = append(indices, i)
	}
	if len(indices) < 2 {
		return
	}

	usedStepIDs := map[string]bool{}
	usedLinkIDs := map[string]bool{}
	for _, s := range df.Steps.Step {
		if s.ID != "" {
			usedStepIDs[s.ID] = true
		}
		for _, l := range s.Links.Link {
			if l.ID != "" {
				usedLinkIDs[l.ID] = true
			}
		}
	}

	// Copy the step slice so callers sharing a backing array are not mutated.
	steps := make(oneOrMany[dilStep], len(df.Steps.Step))
	copy(steps, df.Steps.Step)

	schemeCounts := map[string]int{}
	for pos, idx := range indices {
		s := &steps[idx]
		if s.ID == "" {
			scheme, _, _ := strings.Cut(s.URI, ":")
			if scheme == "" {
				scheme = "step"
			}
			for {
				schemeCounts[scheme]++
				cand := fmt.Sprintf("%s-%d", scheme, schemeCounts[scheme])
				if !usedStepIDs[cand] {
					s.ID = cand
					usedStepIDs[cand] = true
					break
				}
			}
		}
		if s.Type == "" {
			switch pos {
			case 0:
				s.Type = flowdef.Source
			case len(indices) - 1:
				s.Type = flowdef.Sink
			default:
				s.Type = flowdef.Action
			}
		}
	}

	linkNum := 0
	for pos := 0; pos < len(indices)-1; pos++ {
		var lid string
		for {
			linkNum++
			cand := fmt.Sprintf("l%d", linkNum)
			if !usedLinkIDs[cand] {
				lid = cand
				usedLinkIDs[cand] = true
				break
			}
		}
		cur := &steps[indices[pos]]
		next := &steps[indices[pos+1]]
		cur.Links.Link = append(append(oneOrMany[dilLink](nil), cur.Links.Link...), dilLink{ID: lid, Bound: "out"})
		next.Links.Link = append(append(oneOrMany[dilLink](nil), next.Links.Link...), dilLink{ID: lid, Bound: "in"})
	}
	df.Steps.Step = steps
}
