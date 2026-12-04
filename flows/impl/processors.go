package impl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"

	flowdef "dif/flows/definition"
	"dif/internal/mapping"
	stepdef "dif/steps/definition"
)

// maxProcessorSteps is the most steps a processor's steps (a block) can have.
const maxProcessorSteps = 32

// dilProcessor is dil.core.processors.processor: a reusable step with
// parameters. It has either one action, or steps: a chain of actions that a
// call of the processor expands into (a block).
type dilProcessor struct {
	Name       string              `json:"name"`
	Parameters []mapping.Parameter `json:"parameters"`
	Action     *processorAction    `json:"action,omitempty"`
	Steps      []processorStep     `json:"steps,omitempty"`
}
type processorAction struct {
	URI     string         `json:"uri"`
	Options map[string]any `json:"options"`
}

// processorStep is one action of a processor's steps. Its id is optional: a
// step without one is known by its position, from 1.
type processorStep struct {
	ID      string         `json:"id,omitempty"`
	URI     string         `json:"uri"`
	Options map[string]any `json:"options,omitempty"`
}

func (p *dilProcessor) UnmarshalJSON(data []byte) error {
	type plain dilProcessor
	return strictDeclaration(data, (*plain)(p), "processor")
}
func (p *processorAction) UnmarshalJSON(data []byte) error {
	type plain processorAction
	return strictDeclaration(data, (*plain)(p), "processor action")
}
func (p *processorStep) UnmarshalJSON(data []byte) error {
	type plain processorStep
	return strictDeclaration(data, (*plain)(p), "processor step")
}

// isBlock reports whether the processor is written with steps.
func (p *dilProcessor) isBlock() bool { return p.Steps != nil }

// body returns the steps a call of the processor becomes: its steps, or its
// one action as a step without an id.
func (p *dilProcessor) body() []processorStep {
	if p.isBlock() || p.Action == nil {
		return p.Steps
	}
	return []processorStep{{URI: p.Action.URI, Options: p.Action.Options}}
}

// innerID returns the id of step k (from 0) of a block: its own, or its position.
func (s processorStep) innerID(k int) string {
	if s.ID != "" {
		return s.ID
	}
	return strconv.Itoa(k + 1)
}

// stepIDs returns the ids of the steps that the call with id call becomes: the
// call's own id for one action, <call>/<inner id> for the steps of a block.
func (p *dilProcessor) stepIDs(call string) []string {
	if !p.isBlock() {
		return []string{call}
	}
	ids := make([]string, len(p.Steps))
	for k, s := range p.Steps {
		ids[k] = call + "/" + s.innerID(k)
	}
	return ids
}

// label names the processor, and step k of a block, in an error.
func (p *dilProcessor) label(k int) string {
	if !p.isBlock() {
		return fmt.Sprintf("processor %q", p.Name)
	}
	return fmt.Sprintf("processor %q step %q", p.Name, p.Steps[k].innerID(k))
}

type ProcessorInfo struct {
	Name       string                  `json:"name"`
	Origin     string                  `json:"origin,omitempty"`
	Parameters []mapping.ParameterInfo `json:"parameters"`
	// Steps are the steps of a block, in order; none for a processor of one action.
	Steps []ProcessorStepInfo `json:"steps,omitempty"`

	connection *stepdef.Connection      // of the expanded action, resolved in the defining document
	stores     map[string]stepdef.Store // the stores the defining document may refer to
	views      map[string]stepdef.View  // the views the defining document may refer to
	call       string                   // of a step a block call expanded into: the id of the call
}

// ProcessorStepInfo is a step of a block: its id (or position) and the name of
// its step, the scheme of its URI; never a path or an option value.
type ProcessorStepInfo struct {
	ID   string `json:"id"`
	Step string `json:"step"`
}
type ProcessorCheck struct {
	Node         *flowdef.Node
	Dynamic      map[string]string
	Origin, Name string
	Step         string // the id (or position) of the step of a block; "" for a processor of one action
}

func (d *Document) ProcessorInfo() []ProcessorInfo {
	out := []ProcessorInfo{}
	for _, p := range d.doc.DIL.Core.Processors.Processor {
		i := ProcessorInfo{Name: p.Name, Origin: d.origin, Parameters: []mapping.ParameterInfo{}}
		for _, v := range p.Parameters {
			i.Parameters = append(i.Parameters, mapping.ParameterInfo{Name: v.Name, Type: v.Type, Optional: len(v.Default) > 0})
		}
		for k, s := range p.Steps {
			scheme, _, _ := strings.Cut(s.URI, ":")
			i.Steps = append(i.Steps, ProcessorStepInfo{ID: s.innerID(k), Step: scheme})
		}
		out = append(out, i)
	}
	return out
}
func (d *Document) processorOwner(name string) (*Document, *dilProcessor) {
	for i := range d.doc.DIL.Core.Processors.Processor {
		p := &d.doc.DIL.Core.Processors.Processor[i]
		if p.Name == name {
			return d, p
		}
	}
	alias, key, ok := strings.Cut(name, ":")
	if ok && d.imports[alias] != nil {
		other := d.imports[alias]
		for i := range other.doc.DIL.Core.Processors.Processor {
			p := &other.doc.DIL.Core.Processors.Processor[i]
			if p.Name == key {
				return other, p
			}
		}
	}
	return nil, nil
}
func walkOptions(v any, params map[string]any, depth int) (any, error) {
	if depth > 128 {
		return nil, fmt.Errorf("processor option depth exceeded")
	}
	switch x := v.(type) {
	case map[string]any:
		if literal, ok := x["$literal"]; ok && len(x) == 1 {
			return literal, nil
		}
		if ref, ok := x["$param"]; ok && len(x) == 1 {
			name, ok := ref.(string)
			if !ok {
				return nil, fmt.Errorf("invalid parameter reference")
			}
			value, found := params[name]
			if !found {
				return nil, fmt.Errorf("unknown parameter %q", name)
			}
			return value, nil
		}
		out := map[string]any{}
		for k, v := range x {
			a, e := walkOptions(v, params, depth+1)
			if e != nil {
				return nil, e
			}
			out[k] = a
		}
		return out, nil
	case []any:
		out := []any{}
		for _, v := range x {
			a, e := walkOptions(v, params, depth+1)
			if e != nil {
				return nil, e
			}
			out = append(out, a)
		}
		return out, nil
	default:
		return v, nil
	}
}
func (d *Document) prepareProcessors(l mapping.Limits) error {
	for i := range d.doc.DIL.Core.Processors.Processor {
		p := &d.doc.DIL.Core.Processors.Processor[i]
		if p.Name == "" || (p.Action != nil) == p.isBlock() {
			return fmt.Errorf("processor %q requires a name and exactly one of action and steps", p.Name)
		}
		body := p.body()
		if len(body) == 0 || len(body) > maxProcessorSteps {
			return fmt.Errorf("processor %q: steps must have 1 to %d steps", p.Name, maxProcessorSteps)
		}
		ids := map[string]bool{}
		for _, s := range body {
			if s.URI == "" || strings.HasPrefix(s.URI, "processor:") || s.URI == "processor" {
				if !p.isBlock() {
					return fmt.Errorf("processor requires a name and a non-nested action URI")
				}
				return fmt.Errorf("processor %q: every step requires a non-nested action URI", p.Name)
			}
			if s.ID == "" {
				continue
			}
			if !namespacePattern.MatchString(s.ID) {
				return fmt.Errorf("processor %q: a step id must match [A-Za-z_][A-Za-z0-9_-]*", p.Name)
			}
			if ids[s.ID] {
				return fmt.Errorf("processor %q: duplicate step id %q", p.Name, s.ID)
			}
			ids[s.ID] = true
		}
		if _, e := mapping.ValidateParameters(p.Parameters, l); e != nil {
			return fmt.Errorf("processor %q: %w", p.Name, e)
		}
		params := map[string]any{}
		for _, v := range p.Parameters {
			params[v.Name] = nil
		}
		for k, s := range body {
			if _, e := walkOptions(s.Options, params, 0); e != nil {
				return fmt.Errorf("%s: %w", p.label(k), e)
			}
		}
	}
	return nil
}
func (d *Document) visibleCore() coreRefs {
	core := refsOf(d.doc)
	for _, i := range d.Imports() {
		other := d.imports[i.Namespace]
		if other == nil {
			continue
		}
		for k, v := range refsOf(other.doc).resources {
			name := i.Namespace + ":" + k
			if _, ok := core.resources[name]; !ok {
				core.resources[name] = v
			}
		}
		for k, v := range refsOf(other.doc).messages {
			name := i.Namespace + ":" + k
			if _, ok := core.messages[name]; !ok {
				core.messages[name] = v
			}
		}
		for k, v := range refsOf(other.doc).connections {
			name := i.Namespace + ":" + k
			if _, ok := core.connections[name]; !ok {
				core.connections[name] = v
			}
		}
	}
	return core
}
func (d *Document) ProcessorChecks() ([]ProcessorCheck, error) {
	out := []ProcessorCheck{}
	for i := range d.doc.DIL.Core.Processors.Processor {
		p := &d.doc.DIL.Core.Processors.Processor[i]
		for k := range p.body() {
			c, e := d.processorCheck(p, k)
			if e != nil {
				return nil, e
			}
			out = append(out, c)
		}
	}
	return out, nil
}

// processorCheck returns what checks step k of the body of p, used or not,
// before the arguments of a call are known.
func (d *Document) processorCheck(p *dilProcessor, k int) (ProcessorCheck, error) {
	step, label, id, inner := p.body()[k], p.label(k), p.Name, ""
	if p.isBlock() {
		inner = step.innerID(k)
		id = p.Name + "/" + inner
	}
	dynamic := map[string]string{}
	opts := maps.Clone(step.Options)
	for k, v := range opts {
		if marker, ok := v.(map[string]any); ok && len(marker) == 1 {
			if name, ok := marker["$param"].(string); ok {
				for _, param := range p.Parameters {
					if param.Name == name {
						dynamic[k] = param.Type
					}
				}
				delete(opts, k)
			} else if literal, ok := marker["$literal"]; ok {
				opts[k] = literal
			}
		}
	}
	if dynamic["connection"] != "" {
		return ProcessorCheck{}, fmt.Errorf("%s: option connection cannot be a parameter", label)
	}
	s := dilStep{ID: id, Type: flowdef.Action, URI: step.URI, Options: opts}
	opts, uri, e := resolveRefs(s, d.visibleCore())
	if e != nil {
		return ProcessorCheck{}, e
	}
	bindings := map[string]any{mapping.FunctionsBindingKey: d.functionBindings()}
	// dataSource may itself be a configuration parameter; resolve it at use.
	if dynamic["dataSource"] == "" {
		var conn *stepdef.Connection
		opts, conn, e = resolveConnection(flowdef.Action, uri, opts, d.visibleCore())
		if e != nil {
			return ProcessorCheck{}, fmt.Errorf("%s: %w", label, e)
		}
		if conn != nil {
			bindings[stepdef.ConnectionBinding] = conn
		}
	}
	if name, ok := strings.CutPrefix(uri, "mapper:"); ok {
		if d.mappingBindings()[name] == nil {
			return ProcessorCheck{}, fmt.Errorf("%s: map %q not found", label, name)
		}
		uri = "mapper"
	} else if name, ok := strings.CutPrefix(uri, "service:"); ok {
		sb := d.serviceBindings()[name]
		if sb == nil {
			return ProcessorCheck{}, fmt.Errorf("%s: service %q not found", label, name)
		}
		if err := checkServiceCallerStep(flowdef.Action, opts, dynamic, sb); err != nil {
			return ProcessorCheck{}, fmt.Errorf("%s: %w", label, err)
		}
		uri = "service"
		bindings[mapping.ServiceBindingKey] = sb
	}
	return ProcessorCheck{Node: &flowdef.Node{ID: id, Kind: flowdef.Action, URI: uri, Options: opts, Bindings: bindings}, Dynamic: dynamic, Name: p.Name, Origin: d.origin, Step: inner}, nil
}

type expandedFlow struct {
	flow        dilFlow
	scopes      map[string]*mapping.Functions
	templates   map[string]ProcessorInfo
	plans       map[string]*mapping.Plan
	services    map[string]*mapping.ServiceBinding
	stepConns   map[string]*stepdef.Connection
	stepStores  map[string]map[string]stepdef.Store
	stepViews   map[string]map[string]stepdef.View
	preResolved map[string]bool
}

// expandProcessors weaves the interceptors into df and replaces every call of
// a processor (processor:<name>) by what it stands for: its one action, under
// the id of the call, or the steps of a block, as <call>/<inner id>, linked in
// a chain that takes the place of the call.
func (d *Document) expandProcessors(df dilFlow, extra []ProgramInterceptor) (expandedFlow, error) {
	df, owners, err := d.weaveInterceptors(df, extra)
	if err != nil {
		return expandedFlow{flow: df}, err
	}
	scopes := map[string]*mapping.Functions{}
	templates := map[string]ProcessorInfo{}
	plans := d.mappingBindings()
	services := d.serviceBindings()
	stepConns := map[string]*stepdef.Connection{}
	stepStores := map[string]map[string]stepdef.Store{}
	stepViews := map[string]map[string]stepdef.View{}
	preResolved := map[string]bool{}
	defaultScope := d.functionBindings()
	usedSteps, usedLinks := map[string]bool{}, map[string]bool{}
	for _, s := range df.Steps.Step {
		usedSteps[s.ID] = true
		for _, l := range s.Links.Link {
			usedLinks[l.ID] = true
		}
		for _, id := range s.AfterLinks {
			usedLinks[id] = true
		}
		for _, id := range s.ErrorLinks {
			usedLinks[id] = true
		}
		if s.Compensate != nil && s.Compensate.Link != "" {
			usedLinks[s.Compensate.Link] = true
		}
	}
	out := make(oneOrMany[dilStep], 0, len(df.Steps.Step))
	for _, s := range df.Steps.Step {
		stepDoc := d
		if own := owners[s.ID]; own != nil {
			stepDoc = own
		}
		if stepDoc == d {
			scopes[s.ID] = defaultScope
		} else {
			scopes[s.ID] = stepDoc.functionBindings()
		}
		name, ok := strings.CutPrefix(s.URI, "processor:")
		if !ok {
			if stepDoc == d {
				out = append(out, s)
				continue
			}
			// A program-scoped interceptor from another document resolves its
			// own refs, connections, maps, services, and stores against stepDoc.
			var e error
			s.Options, s.URI, e = resolveRefs(s, stepDoc.visibleCore())
			if e != nil {
				return expandedFlow{flow: df}, fmt.Errorf("step %q (%s): %w", s.ID, stepDoc.origin, e)
			}
			var conn *stepdef.Connection
			s.Options, conn, e = resolveConnection(s.Type, s.URI, s.Options, stepDoc.visibleCore())
			if e != nil {
				return expandedFlow{flow: df}, fmt.Errorf("step %q (%s): %w", s.ID, stepDoc.origin, e)
			}
			if strings.HasPrefix(s.URI, "sql2") && s.Options["connection"] != nil {
				s.Options = maps.Clone(s.Options)
				delete(s.Options, "dataSource")
			}
			if mapName, ok := strings.CutPrefix(s.URI, "mapper:"); ok {
				plan := stepDoc.mappingBindings()[mapName]
				if plan == nil {
					return expandedFlow{flow: df}, fmt.Errorf("step %q (%s): map %q not found", s.ID, stepDoc.origin, mapName)
				}
				key := "@interceptor/" + s.ID
				for plans[key] != nil {
					key += "_"
				}
				plans[key] = plan
				s.URI = "mapper:" + key
			} else if svcName, ok := strings.CutPrefix(s.URI, "service:"); ok {
				sb := stepDoc.serviceBindings()[svcName]
				if sb == nil {
					return expandedFlow{flow: df}, fmt.Errorf("step %q (%s): service %q not found", s.ID, stepDoc.origin, svcName)
				}
				key := "@interceptor/" + s.ID
				for services[key] != nil {
					key += "_"
				}
				services[key] = sb
				s.URI = "service:" + key
			}
			if conn != nil {
				stepConns[s.ID] = conn
			}
			stepStores[s.ID] = stepDoc.storeBindings()
			stepViews[s.ID] = stepDoc.viewBindings()
			preResolved[s.ID] = true
			out = append(out, s)
			continue
		}
		if s.Type != flowdef.Action && !(s.Type == flowdef.Sink && strings.HasPrefix(s.ID, InterceptorPrefix)) {
			return expandedFlow{flow: df}, fmt.Errorf("processor %q must be an action", name)
		}
		owner, p := stepDoc.processorOwner(name)
		if p == nil {
			return expandedFlow{flow: df}, fmt.Errorf("processor %q not found", name)
		}
		fail := func(e error) (expandedFlow, error) {
			return expandedFlow{flow: df}, fmt.Errorf("step %q processor %q (%s): %w", s.ID, name, owner.origin, e)
		}
		for k := range s.Options {
			if k != "arguments" {
				return fail(fmt.Errorf("unknown processor option %q", k))
			}
		}
		args := map[string]any{}
		if raw, ok := s.Options["arguments"]; ok {
			var valid bool
			args, valid = raw.(map[string]any)
			if !valid {
				return fail(fmt.Errorf("arguments must be an object"))
			}
		}
		values := map[string]any{}
		for _, param := range p.Parameters {
			v, found := args[param.Name]
			if !found {
				if len(param.Default) == 0 {
					return fail(fmt.Errorf("missing parameter %q", param.Name))
				}
				decoder := json.NewDecoder(bytes.NewReader(param.Default))
				decoder.UseNumber()
				if e := decoder.Decode(&v); e != nil {
					return fail(e)
				}
			}
			if e := mapping.CheckNativeType(param.Type, v, owner.functionLimits); e != nil {
				return fail(fmt.Errorf("parameter %q: %w", param.Name, e))
			}
			values[param.Name] = v
		}
		for k := range args {
			if _, ok := values[k]; !ok {
				return fail(fmt.Errorf("unknown parameter %q", k))
			}
		}
		body, ids := p.body(), p.stepIDs(s.ID)
		if len(body) == 0 {
			return fail(fmt.Errorf("processor has no action"))
		}
		call := ""
		if p.isBlock() {
			// The steps of the block take the place of the call.
			call = s.ID
			delete(scopes, s.ID)
			for _, id := range ids {
				if usedSteps[id] {
					return fail(fmt.Errorf("step id %q is already used", id))
				}
				usedSteps[id] = true
			}
		}
		var ins, outs oneOrMany[dilLink]
		for _, l := range s.Links.Link {
			if l.Bound == "in" {
				ins = append(ins, l)
			} else {
				outs = append(outs, l)
			}
		}
		for k, b := range body {
			inner := s
			inner.ID = ids[k]
			v, e := walkOptions(b.Options, values, 0)
			if e != nil {
				return fail(e)
			}
			inner.Options, _ = v.(map[string]any)
			inner.URI = b.URI
			var conn *stepdef.Connection
			if inner, conn, e = owner.resolveProcessorStep(inner, plans, services); e != nil {
				return fail(e)
			}
			if p.isBlock() {
				// The first step takes what enters the call, the last what leaves
				// it and what follows it; a link of the block joins each to the next.
				first, last := k == 0, k == len(body)-1
				inner.Links.Link, inner.ErrorLinks = nil, nil
				if k < len(s.BlockErrorLinks) {
					inner.ErrorLinks = s.BlockErrorLinks[k]
				}
				if first {
					inner.Links.Link = append(inner.Links.Link, ins...)
				} else {
					inner.Links.Link = append(inner.Links.Link, dilLink{ID: ins[0].ID, Bound: "in"})
				}
				if last {
					inner.Links.Link = append(inner.Links.Link, outs...)
					inner.ErrorLinks = append(append([]string(nil), inner.ErrorLinks...), s.ErrorLinks...)
				} else {
					link := "@processor/" + s.ID + "/" + strconv.Itoa(k+1)
					for usedLinks[link] {
						link += "_"
					}
					usedLinks[link] = true
					inner.Links.Link = append(inner.Links.Link, dilLink{ID: link, Bound: "out"})
					ins = oneOrMany[dilLink]{{ID: link}}
					inner.Type, inner.Measure, inner.AfterLinks, inner.WovenOut, inner.Compensate = flowdef.Action, false, nil, false, nil
				}
				inner.BlockErrorLinks = nil
			}
			scopes[inner.ID] = owner.functionBindings()
			templates[inner.ID] = ProcessorInfo{Name: p.Name, Origin: owner.origin, connection: conn, stores: owner.storeBindings(), views: owner.viewBindings(), call: call}
			out = append(out, inner)
		}
	}
	df.Steps.Step = out
	return expandedFlow{
		flow:        df,
		scopes:      scopes,
		templates:   templates,
		plans:       plans,
		services:    services,
		stepConns:   stepConns,
		stepStores:  stepStores,
		stepViews:   stepViews,
		preResolved: preResolved,
	}, nil
}

// resolveProcessorStep resolves what s, a step that a call of a processor of d
// became, refers to, in d: resources and messages, its connection, and its map
// or service, which it gets under a key of its own in plans or services.
func (d *Document) resolveProcessorStep(s dilStep, plans map[string]*mapping.Plan, services map[string]*mapping.ServiceBinding) (dilStep, *stepdef.Connection, error) {
	var e error
	s.Options, s.URI, e = resolveRefs(s, d.visibleCore())
	if e != nil {
		return s, nil, e
	}
	var conn *stepdef.Connection
	s.Options, conn, e = resolveConnection(s.Type, s.URI, s.Options, d.visibleCore())
	if e != nil {
		return s, nil, e
	}
	// Resolved SQL connection is now self-contained; do not look it up in the caller.
	if strings.HasPrefix(s.URI, "sql2") && s.Options["connection"] != nil {
		s.Options = maps.Clone(s.Options)
		delete(s.Options, "dataSource")
	}
	if mapName, ok := strings.CutPrefix(s.URI, "mapper:"); ok {
		plan := d.mappingBindings()[mapName]
		if plan == nil {
			return s, nil, fmt.Errorf("map %q not found", mapName)
		}
		key := "@processor/" + s.ID
		for plans[key] != nil {
			key += "_"
		}
		plans[key] = plan
		s.URI = "mapper:" + key
	} else if svcName, ok := strings.CutPrefix(s.URI, "service:"); ok {
		sb := d.serviceBindings()[svcName]
		if sb == nil {
			return s, nil, fmt.Errorf("service %q not found", svcName)
		}
		key := "@processor/" + s.ID
		for services[key] != nil {
			key += "_"
		}
		services[key] = sb
		s.URI = "service:" + key
	}
	return s, conn, nil
}
