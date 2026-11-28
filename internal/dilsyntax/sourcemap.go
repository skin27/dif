package dilsyntax

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// Span is a stretch of DIL text on one line: where it starts and how many
// characters it has.
type Span struct{ Line, Col, Len int }

type linkKey struct {
	flow  string
	step  string
	index int
}

// SourceMap tells where in DIL text the lowering found what it wrote to DIL
// JSON: flows by id, steps (and error handlers) by flow id and step id, their
// options by name, link formats by step and outbound link index, and
// declarations by kind and name. Generated step ids are mapped as well. A nil
// *SourceMap maps nothing, as for DIL JSON.
type SourceMap struct {
	flows       map[string]Span
	steps       map[[2]string]Span
	options     map[[3]string]Span
	linkFormats map[linkKey]Span
	decls       map[[2]string]Span
}

func newSourceMap() *SourceMap {
	return &SourceMap{
		flows:       map[string]Span{},
		steps:       map[[2]string]Span{},
		options:     map[[3]string]Span{},
		linkFormats: map[linkKey]Span{},
		decls:       map[[2]string]Span{},
	}
}

// Flow returns the span of the flow with id flow: its keyword flow.
func (m *SourceMap) Flow(flow string) (Span, bool) {
	if m == nil {
		return Span{}, false
	}
	s, ok := m.flows[flow]
	return s, ok
}

// Step returns the span of a step of a flow: the name of the step, as the
// scheme of its URI (htps in htps:/charge); for an error handler, its keyword on.
func (m *SourceMap) Step(flow, step string) (Span, bool) {
	if m == nil {
		return Span{}, false
	}
	s, ok := m.steps[[2]string{flow, step}]
	return s, ok
}

// Option returns the span of the name of an option of a step; step "" is the
// flow's own options.
func (m *SourceMap) Option(flow, step, option string) (Span, bool) {
	if m == nil {
		return Span{}, false
	}
	s, ok := m.options[[3]string{flow, step, option}]
	return s, ok
}

// LinkFormat returns the span of the format annotation on outbound link index
// (from 0) of step in flow.
func (m *SourceMap) LinkFormat(flow, step string, index int) (Span, bool) {
	if m == nil {
		return Span{}, false
	}
	s, ok := m.linkFormats[linkKey{flow, step, index}]
	return s, ok
}

// Declaration returns the span of a dil.core declaration of kind (function,
// map, connection, ...) by its name (for a connection, its id): its keyword.
func (m *SourceMap) Declaration(kind, name string) (Span, bool) {
	if m == nil {
		return Span{}, false
	}
	s, ok := m.decls[[2]string{kind, name}]
	return s, ok
}

func span(p Pos, text string) Span { return Span{p.Line, p.Col, utf8.RuneCountInString(text)} }

func (m *SourceMap) addFlow(f *Flow, id string) {
	if m != nil {
		m.flows[id] = span(f.Pos, "flow")
	}
}

func (m *SourceMap) addStep(flow, id string, at Pos, name string, options object) {
	if m == nil {
		return
	}
	m.steps[[2]string{flow, id}] = span(at, name)
	m.addOptions(flow, id, options)
}

func (m *SourceMap) addLinkFormat(flow, step string, index int, at Pos, format string) {
	if m == nil || at.Line <= 0 {
		return
	}
	m.linkFormats[linkKey{flow, step, index}] = span(at, format)
}

func (m *SourceMap) addOptions(flow, id string, options object) {
	if m == nil {
		return
	}
	for _, o := range options {
		if o.at.Line > 0 {
			m.options[[3]string{flow, id, o.key}] = span(o.at, o.key)
		}
	}
}

// addInherited maps the fields of an integration that its flow does not set
// as options of its own as options of the flow, for the defaults an
// integration gives its flows.
func (m *SourceMap) addInherited(flow string, fields object) {
	if m == nil {
		return
	}
	for _, o := range fields {
		key := [3]string{flow, "", o.key}
		if _, own := m.options[key]; !own && o.at.Line > 0 && inheritedFields[o.key] {
			m.options[key] = span(o.at, o.key)
		}
	}
}

// addInheritedSteps maps integration-level error handlers and their error-route
// steps into flow's namespace, matching flows/impl collision disambiguation.
func (m *SourceMap) addInheritedSteps(flow string, src *SourceMap) {
	if m == nil || src == nil {
		return
	}
	ids := make([]string, 0, len(src.steps))
	for k := range src.steps {
		ids = append(ids, k[1])
	}
	slices.Sort(ids)
	for _, id := range ids {
		dst := id
		if _, exists := m.steps[[2]string{flow, dst}]; exists {
			dst = "integration:" + id
			for n := 2; ; n++ {
				if _, dup := m.steps[[2]string{flow, dst}]; !dup {
					break
				}
				dst = fmt.Sprintf("integration:%s-%d", id, n)
			}
		}
		m.steps[[2]string{flow, dst}] = src.steps[[2]string{"", id}]
		for ok, osp := range src.options {
			if ok[0] == "" && ok[1] == id {
				m.options[[3]string{flow, dst, ok[2]}] = osp
			}
		}
		for lk, lsp := range src.linkFormats {
			if lk.flow == "" && lk.step == id {
				m.linkFormats[linkKey{flow, dst, lk.index}] = lsp
			}
		}
	}
}

// inheritedFields are the integration fields that are defaults of the flow
// options of the same name.
var inheritedFields = map[string]bool{
	"headers":     true,
	"concurrency": true,
	"tenant":      true,
	"environment": true,
}

func (m *SourceMap) addDeclaration(d *Declaration) {
	if m == nil {
		return
	}
	name := d.Name
	if !d.HasName {
		key := "name"
		if d.Kind == "connection" {
			key = "id"
		}
		name, _ = d.Fields.str(key)
	}
	m.decls[[2]string{d.Kind, name}] = span(d.Pos, d.Kind)
}

// uriScheme is the name of the step of a URI: its scheme.
func uriScheme(uri string) string {
	name, _, _ := strings.Cut(uri, ":")
	return name
}

// CompileWithMap compiles DIL text as Compile does, and also returns where in
// the text each flow, step, option and declaration is.
func CompileWithMap(name string, src []byte) ([]byte, *SourceMap, error) {
	f, err := Parse(name, src)
	if err != nil {
		return nil, nil, err
	}
	return LowerWithMap(name, f)
}

// DocumentWithMap returns what Document returns and, for DIL text, its source
// map; for DIL JSON the map is nil.
func DocumentWithMap(name, path string, data []byte) ([]byte, *SourceMap, error) {
	if IsTextPath(path) || IsText(data) {
		return CompileWithMap(name, data)
	}
	return data, nil, nil
}
