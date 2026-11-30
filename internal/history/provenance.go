package history

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"dif/message"
)

// BlameEntry records one transition that created, modified, or deleted a field.
type BlameEntry struct {
	Time      time.Time `json:"time"`
	Flow      string    `json:"flow"`
	Step      string    `json:"step"`
	Status    string    `json:"status"`
	StateID   string    `json:"stateId"`
	MessageID string    `json:"messageId,omitempty"`
	Exec      string    `json:"exec"`
	Op        string    `json:"op"` // OpSet, OpDelete, or OpAppend
	Before    any       `json:"before,omitempty"`
	After     any       `json:"after,omitempty"`
}

// Blame traces every transition across a message's executions (or all
// executions sharing a correlation id when no message matches idOrCorr) that
// created, modified, or deleted fieldPath.
//
// fieldPath may name a top-level message key (such as "status", "orderId", or
// "body") or a dot-separated path inside a map or JSON-object string value
// (such as "body.customer.segment"). It works whether the transition stored
// OpPatch or OpSet.
func (r *Reader) Blame(ctx context.Context, idOrCorr, fieldPath string) ([]BlameEntry, error) {
	if idOrCorr == "" {
		return nil, fmt.Errorf("history: blame requires a message or correlation id")
	}
	if fieldPath == "" {
		return nil, fmt.Errorf("history: blame requires a field path")
	}
	r.sync()
	list, err := r.Timeline(ctx, Filter{MessageID: idOrCorr, Changes: true})
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		list, err = r.Timeline(ctx, Filter{CorrelationID: idOrCorr, Changes: true})
		if err != nil {
			return nil, err
		}
	}
	if len(list) == 0 {
		return nil, nil
	}

	// Reconstruct message state across transitions in log order so we can
	// compare exact before/after values even across snapshots and OpSet edits.
	states := make(map[string]message.Message, len(list))
	getParent := func(parentID string) message.Message {
		if parentID == "" {
			return nil
		}
		if m, ok := states[parentID]; ok {
			return m
		}
		if st, err := r.message(parentID); err == nil {
			states[parentID] = st.Message
			return st.Message
		}
		return nil
	}

	var entries []BlameEntry
	for _, tr := range list {
		if tr.End() {
			if tr.Parent != "" {
				if pm := getParent(tr.Parent); pm != nil {
					states[tr.ID] = pm
				}
			}
			continue
		}
		beforeMsg := getParent(tr.Parent)
		var afterMsg message.Message
		if tr.Snapshot {
			afterMsg = message.Message{}
		} else if beforeMsg != nil {
			afterMsg = cloneMessageMap(beforeMsg)
		} else {
			// Snapshot wasn't in our timeline (e.g. parent expired): reconstruct directly.
			if st, err := r.message(tr.ID); err == nil {
				afterMsg = st.Message
			} else {
				afterMsg = message.Message{}
			}
		}
		if len(tr.Changes) > 0 {
			applyPublicChanges(afterMsg, tr.Changes)
		}
		states[tr.ID] = afterMsg

		beforeVal, beforeOK := extractField(beforeMsg, fieldPath)
		afterVal, afterOK := extractField(afterMsg, fieldPath)

		switch {
		case !beforeOK && afterOK:
			entries = append(entries, BlameEntry{
				Time: tr.Time, Flow: tr.Flow, Step: tr.Step, Status: tr.Status,
				StateID: tr.ID, MessageID: tr.MessageID, Exec: tr.Exec,
				Op: OpSet, After: afterVal,
			})
		case beforeOK && !afterOK:
			entries = append(entries, BlameEntry{
				Time: tr.Time, Flow: tr.Flow, Step: tr.Step, Status: tr.Status,
				StateID: tr.ID, MessageID: tr.MessageID, Exec: tr.Exec,
				Op: OpDelete, Before: beforeVal,
			})
		case beforeOK && afterOK && !same(beforeVal, afterVal):
			op := OpSet
			for _, c := range tr.Changes {
				if c.Key == fieldPath && c.Op == OpAppend {
					op = OpAppend
					break
				}
			}
			entries = append(entries, BlameEntry{
				Time: tr.Time, Flow: tr.Flow, Step: tr.Step, Status: tr.Status,
				StateID: tr.ID, MessageID: tr.MessageID, Exec: tr.Exec,
				Op: op, Before: beforeVal, After: afterVal,
			})
		}
	}
	return entries, nil
}

func cloneMessageMap(m message.Message) message.Message {
	if m == nil {
		return nil
	}
	out := make(message.Message, len(m))
	for k, v := range m {
		if sub, ok := v.(map[string]any); ok && sub != nil {
			out[k] = cloneMap(sub)
		} else {
			out[k] = v
		}
	}
	return out
}

func applyPublicChanges(m message.Message, cs []Change) {
	for _, c := range cs {
		switch c.Op {
		case OpDelete:
			delete(m, c.Key)
		case OpSet:
			if c.Omitted != "" {
				delete(m, c.Key)
				continue
			}
			if sub, ok := c.Value.(map[string]any); ok && sub != nil {
				m[c.Key] = cloneMap(sub)
			} else {
				m[c.Key] = c.Value
			}
		case OpAppend:
			if c.Omitted != "" {
				delete(m, c.Key)
				continue
			}
			old, ok := m[c.Key].(string)
			suffix, _ := c.Value.(string)
			if ok {
				m[c.Key] = old + suffix
			}
		case OpPatch:
			if c.Omitted != "" {
				delete(m, c.Key)
				continue
			}
			applyPublicPatch(m, c)
		}
	}
}

func applyPublicPatch(m message.Message, c Change) {
	switch c.Format {
	case PatchFormatJSON:
		oldStr, ok := m[c.Key].(string)
		if !ok {
			return
		}
		obj, ok := parseJSONObject(oldStr)
		if !ok {
			return
		}
		applyPublicPatchOps(obj, c.Patch)
		if b, err := json.Marshal(obj); err == nil {
			m[c.Key] = string(b)
		}
	case "":
		oldMap, ok := m[c.Key].(map[string]any)
		if !ok || oldMap == nil {
			return
		}
		cloned := cloneMap(oldMap)
		applyPublicPatchOps(cloned, c.Patch)
		m[c.Key] = cloned
	}
}

func applyPublicPatchOps(root map[string]any, ops []PatchOp) {
	for _, op := range ops {
		parts := strings.Split(op.Path, ".")
		if len(parts) == 0 {
			continue
		}
		cur := root
		missing := false
		for _, part := range parts[:len(parts)-1] {
			next, ok := cur[part].(map[string]any)
			if !ok || next == nil {
				if op.Op == OpDelete {
					missing = true
					break
				}
				next = map[string]any{}
				cur[part] = next
			}
			cur = next
		}
		if missing {
			continue
		}
		leaf := parts[len(parts)-1]
		switch op.Op {
		case OpDelete:
			delete(cur, leaf)
		case OpSet:
			if sub, ok := op.Value.(map[string]any); ok && sub != nil {
				cur[leaf] = cloneMap(sub)
			} else {
				cur[leaf] = op.Value
			}
		}
	}
}

// extractField reads fieldPath from m, supporting both top-level keys (including
// dotted metadata keys such as "metadata.trail") and nested paths inside maps
// or JSON-object string values (such as "body.customer.segment").
func extractField(m message.Message, fieldPath string) (any, bool) {
	if m == nil {
		return nil, false
	}
	if v, ok := m[fieldPath]; ok {
		return v, true
	}
	topKey, subPath, hasDot := strings.Cut(fieldPath, ".")
	if !hasDot {
		return nil, false
	}
	raw, ok := m[topKey]
	if !ok {
		return nil, false
	}
	return resolveNestedField(raw, subPath)
}

func resolveNestedField(raw any, subPath string) (any, bool) {
	var cur map[string]any
	switch x := raw.(type) {
	case map[string]any:
		cur = x
	case string:
		obj, ok := parseJSONObject(x)
		if !ok {
			return nil, false
		}
		cur = obj
	default:
		return nil, false
	}
	parts := strings.Split(subPath, ".")
	for i, part := range parts {
		if cur == nil {
			return nil, false
		}
		v, ok := cur[part]
		if !ok {
			return nil, false
		}
		if i == len(parts)-1 {
			return v, true
		}
		next, ok := v.(map[string]any)
		if !ok {
			if s, isStr := v.(string); isStr {
				next, ok = parseJSONObject(s)
			}
		}
		if !ok {
			return nil, false
		}
		cur = next
	}
	return nil, false
}

// LineageNode is one transition vertex in a cross-flow execution DAG.
type LineageNode struct {
	ID            string        `json:"id"`
	Exec          string        `json:"exec"`
	Flow          string        `json:"flow"`
	Step          string        `json:"step"`
	Kind          string        `json:"kind,omitempty"`
	Scheme        string        `json:"scheme,omitempty"`
	Status        string        `json:"status"`
	MessageID     string        `json:"messageId,omitempty"`
	CorrelationID string        `json:"correlationId,omitempty"`
	Time          time.Time     `json:"time"`
	Duration      time.Duration `json:"durationNanos,omitempty"`
	Error         string        `json:"error,omitempty"`
	Note          string        `json:"note,omitempty"`
}

// LineageEdge is a directed causal link between two transitions.
type LineageEdge struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Kind   string `json:"kind"` // next, route, flow, subscribe, replayed, resumed, compensating, compensated, compensation.failed, compensates, join
	Label  string `json:"label,omitempty"`
	Dashed bool   `json:"dashed,omitempty"`
}

// LineageGraph is the complete cross-flow execution DAG reconstructed from
// Parent and Joins links across queues, topics, splits, replays, resumes,
// rollbacks/compensations, and subscriptions.
type LineageGraph struct {
	Nodes []LineageNode `json:"nodes"`
	Edges []LineageEdge `json:"edges"`
}

const maxLineageExecs = 128

// Lineage builds the cross-flow execution DAG for transitions matching f.
// When f matches by MessageID, causally linked executions sharing the same
// CorrelationID (such as subscribe or split descendants) and any referenced
// parent/join ancestor executions are included automatically.
func (r *Reader) Lineage(ctx context.Context, f Filter) (LineageGraph, error) {
	r.sync()
	f.Changes = false
	seed, err := r.Timeline(ctx, f)
	if err != nil {
		return LineageGraph{}, err
	}
	if len(seed) == 0 {
		return LineageGraph{}, nil
	}

	byID := make(map[string]Transition, len(seed))
	execIncluded := make(map[string]bool)
	corrs := make(map[string]bool)
	addList := func(list []Transition) {
		for _, tr := range list {
			byID[tr.ID] = tr
			execIncluded[tr.Exec] = true
			if tr.CorrelationID != "" {
				corrs[tr.CorrelationID] = true
			}
		}
	}
	addList(seed)

	// When searching by MessageID (without explicit CorrelationID), pull in
	// causally linked correlated executions (e.g. subscribe, split children)
	// that connect via Parent or Joins to our graph.
	if f.MessageID != "" && f.CorrelationID == "" && len(corrs) > 0 {
		var corrTransitions []Transition
		for corr := range corrs {
			list, err := r.Timeline(ctx, Filter{CorrelationID: corr})
			if err != nil {
				return LineageGraph{}, err
			}
			corrTransitions = append(corrTransitions, list...)
		}
		byExec := map[string][]Transition{}
		for _, tr := range corrTransitions {
			byExec[tr.Exec] = append(byExec[tr.Exec], tr)
		}
		// Fixed-point expansion along Parent/Joins links in either direction.
		changed := true
		for changed && len(execIncluded) < maxLineageExecs {
			changed = false
			for execID, list := range byExec {
				if execIncluded[execID] {
					continue
				}
				linked := false
				for _, tr := range list {
					if tr.Parent != "" && byID[tr.Parent].ID != "" {
						linked = true
						break
					}
					for _, j := range tr.Joins {
						if byID[j].ID != "" {
							linked = true
							break
						}
					}
					if linked {
						break
					}
				}
				if !linked {
					// Also check if an already-included transition points into this exec.
					execStates := make(map[string]bool, len(list))
					for _, tr := range list {
						execStates[tr.ID] = true
					}
					for _, existing := range byID {
						if execStates[existing.Parent] {
							linked = true
							break
						}
						for _, j := range existing.Joins {
							if execStates[j] {
								linked = true
								break
							}
						}
						if linked {
							break
						}
					}
				}
				if linked {
					addList(list)
					changed = true
				}
			}
		}
	}

	// Pull in any external ancestor executions referenced by Parent or Joins.
	for len(execIncluded) < maxLineageExecs {
		var missing []string
		for _, tr := range byID {
			if tr.Parent != "" && byID[tr.Parent].ID == "" {
				missing = append(missing, tr.Parent)
			}
			for _, j := range tr.Joins {
				if j != "" && byID[j].ID == "" {
					missing = append(missing, j)
				}
			}
		}
		if len(missing) == 0 {
			break
		}
		added := false
		for _, id := range missing {
			if len(execIncluded) >= maxLineageExecs {
				break
			}
			anc, err := r.Get(id)
			if err != nil || execIncluded[anc.Exec] {
				continue
			}
			list, err := r.Timeline(ctx, Filter{Exec: anc.Exec})
			if err != nil || len(list) == 0 {
				continue
			}
			addList(list)
			added = true
		}
		if !added {
			break
		}
	}

	// Sort transitions in log order (by Position).
	ordered := make([]Transition, 0, len(byID))
	for _, tr := range byID {
		ordered = append(ordered, tr)
	}
	slices.SortFunc(ordered, func(a, b Transition) int {
		if a.Position.Segment != b.Position.Segment {
			if a.Position.Segment < b.Position.Segment {
				return -1
			}
			return 1
		}
		if a.Position.Offset < b.Position.Offset {
			return -1
		}
		if a.Position.Offset > b.Position.Offset {
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})

	graph := LineageGraph{
		Nodes: make([]LineageNode, 0, len(ordered)),
		Edges: make([]LineageEdge, 0, len(ordered)),
	}
	for _, tr := range ordered {
		graph.Nodes = append(graph.Nodes, LineageNode{
			ID: tr.ID, Exec: tr.Exec, Flow: tr.Flow, Step: tr.Step, Kind: tr.Kind, Scheme: tr.Scheme,
			Status: tr.Status, MessageID: tr.MessageID, CorrelationID: tr.CorrelationID,
			Time: tr.Time, Duration: tr.Duration, Error: tr.Error, Note: tr.Note,
		})
		if tr.Parent != "" {
			if parent, ok := byID[tr.Parent]; ok {
				edge := classifyParentEdge(parent, tr)
				graph.Edges = append(graph.Edges, edge)
			}
		}
		for _, joinID := range tr.Joins {
			if _, ok := byID[joinID]; !ok {
				continue
			}
			switch tr.Status {
			case StatusCompensating:
				graph.Edges = append(graph.Edges, LineageEdge{
					From: tr.ID, To: joinID, Kind: "compensates", Label: "compensates", Dashed: true,
				})
			case StatusCompensated, StatusCompensationFailed:
				// Avoid redundant edges when StatusCompensating already linked this compensation.
			default:
				graph.Edges = append(graph.Edges, LineageEdge{
					From: joinID, To: tr.ID, Kind: "join", Label: "join", Dashed: true,
				})
			}
		}
	}
	return graph, nil
}

func classifyParentEdge(parent, child Transition) LineageEdge {
	e := LineageEdge{From: parent.ID, To: child.ID, Kind: "next"}
	switch child.Status {
	case StatusReplayed:
		e.Kind, e.Label, e.Dashed = "replayed", "replayed", true
	case StatusResumed:
		e.Kind, e.Label, e.Dashed = "resumed", "resumed", true
	case StatusCompensating:
		e.Kind, e.Label, e.Dashed = "compensating", "compensating", true
	case StatusCompensated:
		e.Kind, e.Label, e.Dashed = "compensated", "compensated", true
	case StatusCompensationFailed:
		e.Kind, e.Label, e.Dashed = "compensation.failed", "compensation.failed", true
	case StatusReceived:
		if child.Scheme == "subscribe" {
			e.Kind, e.Label, e.Dashed = "subscribe", "subscribe", true
		} else if parent.Flow != child.Flow {
			e.Kind = "flow"
			if child.Scheme != "" {
				e.Label = child.Scheme
			}
		}
	case StatusRouted:
		e.Kind = "route"
		if child.Link >= 0 {
			e.Label = fmt.Sprintf("link %d", child.Link)
		}
	}
	return e
}

// FormatTree renders g as a human-readable indented tree.
func (g LineageGraph) FormatTree() string {
	if len(g.Nodes) == 0 {
		return ""
	}
	byID := make(map[string]LineageNode, len(g.Nodes))
	for _, n := range g.Nodes {
		byID[n.ID] = n
	}
	children := make(map[string][]LineageEdge)
	hasIncoming := make(map[string]bool)
	for _, e := range g.Edges {
		if e.Kind == "compensates" || e.Kind == "join" {
			continue
		}
		children[e.From] = append(children[e.From], e)
		hasIncoming[e.To] = true
	}

	var roots []string
	for _, n := range g.Nodes {
		if !hasIncoming[n.ID] {
			roots = append(roots, n.ID)
		}
	}
	if len(roots) == 0 {
		roots = []string{g.Nodes[0].ID}
	}

	var b strings.Builder
	visited := map[string]bool{}
	var walk func(id, prefix string, isRoot, isLast bool, edgeTag string)
	walk = func(id, prefix string, isRoot, isLast bool, edgeTag string) {
		n := byID[id]
		stepPart := n.Step
		if stepPart == "" {
			stepPart = "-"
		}
		connector := ""
		childPrefix := prefix
		if !isRoot {
			if isLast {
				connector = "└── "
				childPrefix = prefix + "    "
			} else {
				connector = "├── "
				childPrefix = prefix + "│   "
			}
		}
		line := fmt.Sprintf("%s%s%s%s: %s (%s) [%s]", prefix, connector, edgeTag, n.Flow, stepPart, n.Status, n.ID)
		if n.Error != "" {
			errLine, _, _ := strings.Cut(n.Error, "\n")
			line += " — " + errLine
		}
		b.WriteString(line + "\n")
		if visited[id] {
			return
		}
		visited[id] = true
		kids := children[id]
		for i, edge := range kids {
			tag := ""
			if edge.Label != "" {
				tag = "(" + edge.Label + ") "
			}
			walk(edge.To, childPrefix, false, i == len(kids)-1, tag)
		}
	}

	for i, root := range roots {
		if i > 0 {
			b.WriteByte('\n')
		}
		walk(root, "", true, true, "")
	}
	return strings.TrimRight(b.String(), "\n")
}

// FormatMermaid renders g as a Mermaid flowchart LR with safely quoted labels
// and dashed edges for replay, resume, subscribe, compensation, and joins.
func (g LineageGraph) FormatMermaid() string {
	var b strings.Builder
	b.WriteString("flowchart LR\n")
	if len(g.Nodes) == 0 {
		return b.String()
	}
	alias := make(map[string]string, len(g.Nodes))
	for i, n := range g.Nodes {
		id := fmt.Sprintf("s%d", i+1)
		alias[n.ID] = id
		label := n.Flow
		if n.Step != "" {
			label += ": " + n.Step
		}
		label += " (" + n.Status + ")"
		fmt.Fprintf(&b, "  %s[%q]\n", id, sanitizeMermaidLabel(label))
	}
	for _, e := range g.Edges {
		from, ok1 := alias[e.From]
		to, ok2 := alias[e.To]
		if !ok1 || !ok2 {
			continue
		}
		arrow := "-->"
		if e.Dashed {
			arrow = "-.->"
		}
		if e.Label != "" {
			fmt.Fprintf(&b, "  %s %s|%q| %s\n", from, arrow, sanitizeMermaidLabel(e.Label), to)
		} else {
			fmt.Fprintf(&b, "  %s %s %s\n", from, arrow, to)
		}
	}
	return b.String()
}

func sanitizeMermaidLabel(s string) string {
	r := strings.NewReplacer("\n", " ", "\r", " ", `"`, `'`, "[", "(", "]", ")")
	return r.Replace(s)
}
