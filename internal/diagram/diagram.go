// Package diagram draws a DIL program as a Mermaid flowchart: the steps of a
// flow with their links and error routes, or the flows of a program with the
// links between them. It reads the inspected model that describe shows, so a
// chart names steps, flows, integrations, processors, maps and services only:
// never an option value, an expression, a URI path, a channel name or a file
// path.
package diagram

import (
	"fmt"
	"strings"
	"unicode"

	"dif/api"
)

// Levels of a diagram, and the formats it is written in.
const (
	LevelStep = "step" // the steps of a flow
	LevelFlow = "flow" // the flows of a program

	FormatMermaid  = "mermaid"
	FormatMarkdown = "markdown"
)

// The sizes above which Mermaid does not draw a chart by default (its
// maxEdges and maxTextSize), and the longest line of a label.
const (
	maxEdges = 500
	maxChars = 50000
	maxLabel = 80
)

// Options select what is drawn.
type Options struct {
	Level string // LevelStep (the default) or LevelFlow
	Flow  string // at the step level: only the flow with this id
}

// Result is a diagram as text, with \n line endings, and what to know about
// it, such as a chart that is too large for Mermaid's defaults.
type Result struct {
	Text     string
	Warnings []string
}

// Render draws info in format: FormatMermaid (the default) or FormatMarkdown.
func Render(info *api.ProgramInfo, format string, o Options) (Result, error) {
	switch format {
	case "", FormatMermaid:
		return Mermaid(info, o)
	case FormatMarkdown:
		return Markdown(info, o)
	}
	return Result{}, fmt.Errorf("format must be %s or %s", FormatMermaid, FormatMarkdown)
}

// Mermaid draws info as one Mermaid flowchart. At the step level a program of
// several flows is one chart with a subgraph per flow, and a dashed link from
// a step to the source of every flow that subscribes to it.
func Mermaid(info *api.ProgramInfo, o Options) (Result, error) {
	level, flows, err := selection(info, o)
	if err != nil {
		return Result{}, err
	}
	var c *chart
	switch {
	case level == LevelFlow:
		c = flowChart(info)
	case len(flows) == 1:
		c = stepChartWithViews(flows[0], programViews(info))
	default:
		c = newChart("flowchart TB")
		nodes := map[string]map[string]string{} // the node of a step, by flow and step
		for i, f := range flows {
			c.line(1, "subgraph "+c.id("f_", f.ID)+"["+quote(f.ID)+"]")
			c.line(2, "direction LR")
			nodes[f.ID] = c.steps(f, 2, fmt.Sprintf("f%d_", i+1))
			c.line(1, "end")
		}
		// A subscription: from the step it listens to, to the source that listens.
		for _, l := range info.Links {
			if l.Kind != kindSubscribe {
				continue
			}
			from, to := nodes[l.From][l.Step], ""
			for _, f := range flows {
				if f.ID == l.To {
					to = nodes[l.To][f.Source]
				}
			}
			if from != "" && to != "" {
				c.line(1, from+" -.->|"+quote(subscribeLabel(l, false))+"| "+to)
				c.edges++
			}
		}
		// Materialized views: cylinder nodes linked from their source step.
		for _, v := range programViews(info) {
			from := nodes[v.Flow][v.Step]
			if from == "" {
				continue
			}
			vid := c.id("v_", v.Name)
			c.line(1, vid+"[("+quote(v.Name, "view")+")]")
			c.line(1, from+" -.->|"+quote(viewLabel(v))+"| "+vid)
			c.edges++
		}
		c.classes()
	}
	return Result{Text: c.b.String(), Warnings: c.warnings("")}, nil
}

// Markdown draws info as Markdown with Mermaid code blocks: at the step level
// a heading and a chart per flow, at the flow level one chart.
func Markdown(info *api.ProgramInfo, o Options) (Result, error) {
	level, flows, err := selection(info, o)
	if err != nil {
		return Result{}, err
	}
	var r Result
	var b strings.Builder
	block := func(c *chart, of string) {
		b.WriteString("```mermaid\n" + c.b.String() + "```\n")
		r.Warnings = append(r.Warnings, c.warnings(of)...)
	}
	if level == LevelFlow {
		block(flowChart(info), "")
	} else {
		for i, f := range flows {
			if i > 0 {
				b.WriteString("\n")
			}
			b.WriteString("## " + heading(f.ID) + "\n\n")
			block(stepChart(f), "flow "+clip(f.ID)+": ")
		}
	}
	r.Text = b.String()
	return r, nil
}

// selection returns the level of o and, at the step level, the flows to draw.
func selection(info *api.ProgramInfo, o Options) (string, []*api.FlowInfo, error) {
	level := o.Level
	if level == "" {
		level = LevelStep
	}
	if level != LevelStep && level != LevelFlow {
		return "", nil, fmt.Errorf("level must be %s or %s", LevelStep, LevelFlow)
	}
	if level == LevelFlow && o.Flow != "" {
		return "", nil, fmt.Errorf("a flow cannot be selected at the flow level, which shows every flow")
	}
	if info == nil || len(info.Flows) == 0 {
		return "", nil, fmt.Errorf("the program has no flows")
	}
	var flows []*api.FlowInfo
	var known []string
	for _, f := range info.Flows {
		known = append(known, f.Flow.ID)
		if o.Flow == "" || f.Flow.ID == o.Flow {
			flows = append(flows, f.Flow)
		}
	}
	if len(flows) == 0 {
		return "", nil, fmt.Errorf("flow %q not found; the flows are: %s", o.Flow, strings.Join(known, ", "))
	}
	return level, flows, nil
}

// chart is a Mermaid flowchart being written.
type chart struct {
	b            strings.Builder
	used         map[string]bool // the node ids given out
	edges        int
	interceptors []string // the nodes of the steps that interceptors added
}

func newChart(header string) *chart {
	c := &chart{used: map[string]bool{}}
	c.line(0, header)
	return c
}

func (c *chart) line(indent int, s string) {
	c.b.WriteString(strings.Repeat("  ", indent) + s + "\n")
}

// id returns a new node id for the thing named raw: prefix and raw with every
// character that is not an ASCII letter or digit replaced by _, numbered when
// an earlier id is the same. The prefix keeps an id from being a word of
// Mermaid, such as end.
func (c *chart) id(prefix, raw string) string {
	base := prefix + strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, raw)
	id := base
	for n := 2; c.used[id]; n++ {
		id = fmt.Sprintf("%s_%d", base, n)
	}
	c.used[id] = true
	return id
}

// warnings says that the chart is larger than what Mermaid draws by default.
// A chart is never cut.
func (c *chart) warnings(of string) []string {
	const advice = "; draw less with --flow, --level flow or --format markdown"
	var out []string
	if c.edges > maxEdges {
		out = append(out, fmt.Sprintf("%sthe chart has %d links, and Mermaid draws at most %d by default%s", of, c.edges, maxEdges, advice))
	}
	if n := c.b.Len(); n > maxChars {
		out = append(out, fmt.Sprintf("%sthe chart has %d characters, and Mermaid reads at most %d by default%s", of, n, maxChars, advice))
	}
	return out
}

// classes writes the style of the steps that interceptors added: a dashed
// border, and no colour, so that it reads in a dark theme too.
func (c *chart) classes() {
	if len(c.interceptors) == 0 {
		return
	}
	c.line(1, "classDef interceptor stroke-dasharray:4 3")
	c.line(1, "class "+strings.Join(c.interceptors, ",")+" interceptor")
}

// stepChart draws one flow at the step level.
func stepChart(f *api.FlowInfo) *chart {
	return stepChartWithViews(f, nil)
}

func stepChartWithViews(f *api.FlowInfo, views []api.ViewInfo) *chart {
	c := newChart("flowchart LR")
	nodes := c.steps(f, 1, "")
	for _, v := range views {
		if v.Flow != f.ID {
			continue
		}
		from := nodes[v.Step]
		if from == "" {
			continue
		}
		vid := c.id("v_", v.Name)
		c.line(1, vid+"[("+quote(v.Name, "view")+")]")
		c.line(1, from+" -.->|"+quote(viewLabel(v))+"| "+vid)
		c.edges++
	}
	c.classes()
	return c
}

func programViews(info *api.ProgramInfo) []api.ViewInfo {
	if info == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []api.ViewInfo
	for _, doc := range info.Documents {
		for _, v := range doc.Views {
			if v.Name == "" || seen[v.Name] {
				continue
			}
			seen[v.Name] = true
			out = append(out, v)
		}
	}
	return out
}

func viewLabel(v api.ViewInfo) string {
	if v.Durable {
		return "view (durable)"
	}
	return "view"
}

// steps writes the steps of f, its error handlers, and then its links. prefix
// keeps the node ids of the flows of one chart apart. It returns the node of
// every step, by its id.
func (c *chart) steps(f *api.FlowInfo, indent int, prefix string) map[string]string {
	nodes := map[string]string{}  // the node of a step, by its id
	blocks := map[string]string{} // the subgraph of a block, by its id
	for i, s := range f.Steps {
		if nodes[s.ID] != "" {
			continue // a step of a block that is written
		}
		if s.Block == "" {
			nodes[s.ID] = c.step(s, indent, prefix)
			continue
		}
		label := []string{s.Block}
		if s.Processor != nil {
			label = append(label, "processor "+s.Processor.Name)
		}
		blocks[s.Block] = c.id(prefix+"b_", s.Block)
		c.line(indent, "subgraph "+blocks[s.Block]+"["+quote(label...)+"]")
		for _, t := range f.Steps[i:] {
			if t.Block == s.Block {
				nodes[t.ID] = c.step(t, indent+1, prefix)
			}
		}
		c.line(indent, "end")
	}

	// A catch is a dashed link from its step (or block) to its error route; any
	// other handler is a node of its own, as it belongs to the whole flow.
	var dashed []string
	handlers := append([]api.ErrorInfo(nil), f.ErrorHandlers...)
	if f.Error != nil {
		handlers = append(handlers, *f.Error)
	}
	for _, h := range handlers {
		from, route := nodes[h.Step], nodes[h.Target]
		if from == "" {
			from = blocks[h.Step]
		}
		if h.Step == "" || from == "" {
			node := c.id(prefix+"e_", h.ID)
			c.line(indent, node+"{{"+quote("on error", h.ID)+"}}")
			if route != "" {
				dashed = append(dashed, node+" -.-> "+route)
			}
			continue
		}
		if route == "" {
			route = c.id(prefix+"e_", h.ID)
			c.line(indent, route+"{{"+quote("catch", h.ID)+"}}")
		}
		dashed = append(dashed, from+" -.->|"+quote(catchLabel(h))+"| "+route)
	}
	for _, s := range f.Steps {
		if s.Compensate == nil {
			continue
		}
		from, route := nodes[s.ID], nodes[s.Compensate.Target]
		if from == "" || route == "" {
			continue
		}
		dashed = append(dashed, from+" -.->|"+quote(compensateLabel(s.Compensate))+"| "+route)
	}

	for _, s := range f.Steps {
		for _, l := range s.Links {
			to := nodes[l.Target]
			if to == "" {
				continue
			}
			arrow := " --> "
			if label := linkLabel(l); label != "" {
				arrow = " -->|" + quote(label) + "| "
			}
			c.line(indent, nodes[s.ID]+arrow+to)
			c.edges++
		}
	}
	for _, d := range dashed {
		c.line(indent, d)
		c.edges++
	}
	return nodes
}

// kindSubscribe is the kind of the link of a subscription.
const kindSubscribe = "subscribe"

// subscribeLabel is the label of the link of a subscription: with the step
// subscribed to where the link starts at its flow, and with what it is
// subscribed to when that is not the messages that left the step.
func subscribeLabel(l api.FlowLinkInfo, step bool) string {
	label := kindSubscribe
	if step && l.Step != "" {
		label += " " + l.Step
	}
	if l.Status != "" {
		label += " (" + l.Status + ")"
	}
	return label
}

// step writes the node of a step and returns its id. The shape tells the kind
// of the step; the label is its id and its step, or what the step refers to:
// a processor, a map or a service, by name.
func (c *chart) step(s api.NodeInfo, indent int, prefix string) string {
	what := s.Step
	switch {
	case s.Processor != nil && s.Block == "": // the block names the processor of its steps
		what = "processor " + s.Processor.Name + " (" + s.Step + ")"
	case s.Mapping != nil:
		what = "mapper " + s.Mapping.Name
	case s.Service != nil:
		what = "service " + s.Service.Name
	}
	open, shut := "[", "]"
	switch s.Kind {
	case "source":
		open, shut = "([", "])"
	case "router":
		open, shut = "{", "}"
	case "sink":
		open, shut = "[[", "]]"
	}
	id := c.id(prefix+"s_", s.ID)
	c.line(indent, id+open+quote(s.ID, what)+shut)
	if s.Interceptor {
		c.interceptors = append(c.interceptors, id)
	}
	return id
}

// linkLabel formats a step link's label from its rule, language, and optional
// format name (never expressions or values).
func linkLabel(l api.LinkInfo) string {
	base := strings.TrimSpace(strings.TrimSpace(l.Rule) + " " + strings.TrimSpace(l.Language))
	fmtName := strings.TrimSpace(l.Format)
	switch {
	case base != "" && fmtName != "":
		return base + " · " + fmtName
	case fmtName != "":
		return fmtName
	default:
		return base
	}
}

// catchLabel says how often the step of a catch is tried again and, by name
// only, what else restricts the errors the catch takes.
func catchLabel(h api.ErrorInfo) string {
	label := "catch"
	switch {
	case h.Redeliveries == 1:
		label += ": 1 redelivery"
	case h.Redeliveries > 1:
		label += fmt.Sprintf(": %d redeliveries", h.Redeliveries)
	}
	var others []string
	for _, m := range h.Matches {
		if m != "errorStep" {
			others = append(others, m)
		}
	}
	if len(others) > 0 {
		label += " (" + strings.Join(others, ", ") + ")"
	}
	return label
}

func compensateLabel(c *api.CompensationInfo) string {
	label := "compensate"
	switch {
	case c.Redeliveries == 1:
		label += ": 1 redelivery"
	case c.Redeliveries > 1:
		label += fmt.Sprintf(": %d redeliveries", c.Redeliveries)
	}
	return label
}

// flowChart draws the flows of a program: a subgraph per integration, a node
// per flow and a link per kind of link between two flows. The link of a
// subscription is dashed: the flow it comes from does not know of it.
func flowChart(info *api.ProgramInfo) *chart {
	c := newChart("flowchart LR")
	type key struct{ from, to, kind, service string }
	seen := map[key]bool{}
	in, out := map[string]bool{}, map[string]bool{}
	var links []api.FlowLinkInfo
	for _, l := range info.Links {
		k := key{l.From, l.To, l.Kind, l.Service}
		if l.Kind == kindSubscribe {
			k.service = l.Step + " " + l.Status // one link per step subscribed to
		}
		if seen[k] {
			continue
		}
		seen[k] = true
		out[l.From], in[l.To] = true, true
		links = append(links, l)
	}

	nodes := map[string]string{}
	flow := func(f *api.FlowInfo, indent int) {
		label := []string{f.ID}
		if f.Name != "" && f.Name != f.ID {
			label = append(label, f.Name)
		}
		// The type of a flow, as its links say: it starts a chain of flows, is in
		// the middle of one, or ends one. A flow without links has none.
		open, shut := "[", "]"
		switch {
		case out[f.ID] && in[f.ID]:
			label = append(label, "mediation")
		case out[f.ID]:
			label = append(label, "inbound")
			open, shut = "([", "])"
		case in[f.ID]:
			label = append(label, "outbound")
			open, shut = "[[", "]]"
		}
		nodes[f.ID] = c.id("f_", f.ID)
		c.line(indent, nodes[f.ID]+open+quote(label...)+shut)
	}
	groups := map[string]bool{}
	for i, f := range info.Flows {
		group := f.Flow.Integration
		if group == "" {
			flow(f.Flow, 1)
			continue
		}
		if groups[group] {
			continue
		}
		groups[group] = true
		c.line(1, "subgraph "+c.id("g_", group)+"["+quote(group)+"]")
		for _, g := range info.Flows[i:] {
			if g.Flow.Integration == group {
				flow(g.Flow, 2)
			}
		}
		c.line(1, "end")
	}
	for _, l := range links {
		from, to := nodes[l.From], nodes[l.To]
		if from == "" || to == "" {
			continue
		}
		label, arrow := l.Kind, " -->|"
		switch {
		case l.Kind == "service" && l.Service != "":
			label += " " + l.Service
		case l.Kind == kindSubscribe:
			label, arrow = subscribeLabel(l, true), " -.->|"
		}
		c.line(1, from+arrow+quote(label)+"| "+to)
		c.edges++
	}
	// Render declared materialized views as cylinder nodes linked from their source flows.
	viewNodes := map[string]string{}
	for _, v := range programViews(info) {
		vid := c.id("v_", v.Name)
		viewNodes[v.Name] = vid
		c.line(1, vid+"[("+quote(v.Name, "view")+")]")
		if from := nodes[v.Flow]; from != "" {
			label := "view"
			if v.Step != "" {
				label += " " + v.Step
			}
			c.line(1, from+" -.->|"+quote(label)+"| "+vid)
			c.edges++
		}
	}
	// Link views to flows that query them via view:<name>.
	seenRead := map[[2]string]bool{}
	for _, f := range info.Flows {
		if f.Flow == nil {
			continue
		}
		to := nodes[f.Flow.ID]
		if to == "" {
			continue
		}
		for _, ref := range f.References {
			if ref.Kind != "view" {
				continue
			}
			name := ref.Name
			if _, after, ok := strings.Cut(name, ":"); ok {
				name = after
			}
			vid := viewNodes[name]
			if vid == "" || seenRead[[2]string{vid, to}] {
				continue
			}
			seenRead[[2]string{vid, to}] = true
			c.line(1, vid+" -.->|"+quote("query")+"| "+to)
			c.edges++
		}
	}
	return c
}

// escapes are the characters that end or change a quoted Mermaid label, as
// the entities Mermaid reads; in one pass, so that the # of an entity is not
// escaped again.
var escapes = strings.NewReplacer(`"`, "#quot;", "#", "#35;", "&", "#amp;", "<", "#lt;", ">", "#gt;", "|", "#124;", "%", "#37;", "`", "#96;")

// quote returns a label of the lines, quoted.
func quote(lines ...string) string {
	escaped := make([]string, len(lines))
	for i, l := range lines {
		escaped[i] = escapes.Replace(clip(l))
	}
	return `"` + strings.Join(escaped, "<br/>") + `"`
}

// clip returns s on one line of at most maxLabel characters.
func clip(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return ' '
		}
		return r
	}, s)
	if r := []rune(s); len(r) > maxLabel {
		s = string(r[:maxLabel])
	}
	return s
}

// markdown are the characters that mean something in a Markdown heading.
var markdown = strings.NewReplacer(`\`, `\\`, "`", "\\`", "*", `\*`, "<", `\<`, ">", `\>`, "[", `\[`, "]", `\]`, "&", `\&`)

// heading returns s as the text of a Markdown heading.
func heading(s string) string { return markdown.Replace(clip(s)) }
