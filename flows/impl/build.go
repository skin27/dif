package impl

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	flowdef "dif/flows/definition"
	"dif/internal/mapping"
	"dif/message"
	stepdef "dif/steps/definition"
)

// PartitionKeyCompiler compiles a flow's partitionBy expression into a key
// extractor function. Registered by api/steps so flows/impl remains independent
// of step implementations.
type PartitionKeyCompiler func(*flowdef.Flow, string) (func(context.Context, message.Message) (string, error), error)

var (
	partitionCompilerMu sync.RWMutex
	partitionCompiler   PartitionKeyCompiler
)

// SetPartitionKeyCompiler registers the compiler used to compile
// flow.options.partitionBy into Flow.PartitionKey.
func SetPartitionKeyCompiler(fn PartitionKeyCompiler) {
	partitionCompilerMu.Lock()
	partitionCompiler = fn
	partitionCompilerMu.Unlock()
}

var (
	stepKnownMu sync.RWMutex
	stepKnown   func(name, kind string) bool
)

// SetStepKnown registers what tells whether a step name has a processor for a
// step type. A step whose name has none has its references (connection,
// ref:, message:) left unresolved, so that the error of the step is that it is
// unknown rather than what it refers to. Registered by api so flows/impl stays
// independent of the registry.
func SetStepKnown(fn func(name, kind string) bool) {
	stepKnownMu.Lock()
	stepKnown = fn
	stepKnownMu.Unlock()
}

func isUnknownStep(uri, kind string) bool {
	stepKnownMu.RLock()
	fn := stepKnown
	stepKnownMu.RUnlock()
	name, _, _ := strings.Cut(uri, ":")
	return fn != nil && !fn(name, kind)
}

func getPartitionKeyCompiler() PartitionKeyCompiler {
	partitionCompilerMu.RLock()
	fn := partitionCompiler
	partitionCompilerMu.RUnlock()
	return fn
}

// Parse converts a DIL JSON document holding exactly one flow into the flow model.
// newProcessor creates the processor for each node.
func Parse(data []byte, newProcessor func(*flowdef.Node) (stepdef.Processor, error)) (*flowdef.Flow, error) {
	return parse(data, newProcessor, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
}

func parse(data []byte, newProcessor func(*flowdef.Node) (stepdef.Processor, error), plans map[string]*mapping.Plan, services map[string]*mapping.ServiceBinding, scopes map[string]*mapping.Functions, templates map[string]ProcessorInfo, stores map[string]stepdef.Store, views map[string]stepdef.View, stepConns map[string]*stepdef.Connection, stepStores map[string]map[string]stepdef.Store, stepViews map[string]map[string]stepdef.View, preResolved map[string]bool, linkFormats map[string]*linkFormatSpec) (*flowdef.Flow, error) {
	var doc dilDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse dil: %w", err)
	}
	if len(doc.DIL.Imports.Import) != 0 {
		return nil, fmt.Errorf("DIL imports require a program loader")
	}

	type flowEntry struct {
		flow  dilFlow
		group string
	}
	var flows []flowEntry
	for _, in := range doc.DIL.Integrations.Integration {
		if err := validateIntegrationSteps(in); err != nil {
			return nil, err
		}
		for _, f := range in.Flows.Flow {
			inheritIntegration(&f, in)
			wireImplicitLinks(&f)
			mergeIntegrationSteps(&f, in)
			flows = append(flows, flowEntry{flow: f, group: integrationGroup(in)})
		}
	}
	if len(flows) != 1 {
		return nil, fmt.Errorf("expected exactly one flow, found %d", len(flows))
	}
	df := flows[0].flow
	group := flows[0].group
	if plans == nil {
		d, err := DecodeDocument(data)
		if err != nil {
			return nil, err
		}
		if err = d.PrepareFunctions(context.Background(), mapping.Limits{}); err != nil {
			return nil, err
		}
		if err := d.PrepareMappings(context.Background(), mapping.Limits{}); err != nil {
			return nil, err
		}
		if err := d.PrepareServices(context.Background(), mapping.Limits{}); err != nil {
			return nil, err
		}
		exp, errExpand := d.expandProcessors(df, nil)
		if errExpand != nil {
			return nil, errExpand
		}
		df, scopes, templates, plans, services = exp.flow, exp.scopes, exp.templates, exp.plans, exp.services
		stepConns, stepStores, stepViews, preResolved = exp.stepConns, exp.stepStores, exp.stepViews, exp.preResolved
		stores = d.storeBindings()
		views = d.viewBindings()
		var errLF error
		if linkFormats, _, errLF = d.resolveFlowLinkFormats(df); errLF != nil {
			return nil, fmt.Errorf("flow %s: %w", df.ID, errLF)
		}
	}
	processor := func(n *flowdef.Node) (stepdef.Processor, error) {
		conn := n.Bindings[stepdef.ConnectionBinding]
		nodeStores := stores
		if st, ok := stepStores[n.ID]; ok {
			nodeStores = st
		}
		nodeViews := views
		if vw, ok := stepViews[n.ID]; ok {
			nodeViews = vw
		}
		n.Bindings = stepdef.Params{mapping.FunctionsBindingKey: scopes[n.ID], "dif.internal.flow": n.Flow, stepdef.StoresBinding: nodeStores, stepdef.ViewsBinding: nodeViews}
		if conn != nil {
			n.Bindings[stepdef.ConnectionBinding] = conn
		}
		if info, ok := templates[n.ID]; ok {
			n.Bindings["dif.internal.actionTemplate"] = true
			n.Bindings["dif.internal.processorInfo"] = info
			if info.stores != nil {
				n.Bindings[stepdef.StoresBinding] = info.stores // a reusable processor refers to the stores of its document
			}
			if info.views != nil {
				n.Bindings[stepdef.ViewsBinding] = info.views // a reusable processor refers to the views of its document
			}
		}
		if name, ok := strings.CutPrefix(n.URI, "store:"); ok && n.Kind != stepdef.Source {
			if _, declared := n.Bindings[stepdef.StoresBinding].(map[string]stepdef.Store)[name]; !declared {
				return nil, fmt.Errorf("store %q not found in dil.core.stores", name)
			}
		}
		if name, ok := strings.CutPrefix(n.URI, "view:"); ok && n.Kind != stepdef.Source {
			if _, declared := n.Bindings[stepdef.ViewsBinding].(map[string]stepdef.View)[name]; !declared {
				return nil, fmt.Errorf("view %q not found in dil.core.views", name)
			}
		}
		if name, ok := strings.CutPrefix(n.URI, "mapper:"); ok {
			plan := plans[name]
			if plan == nil {
				return nil, fmt.Errorf("map %q not found", name)
			}
			if n.Kind != stepdef.Action {
				return nil, fmt.Errorf("mapper must be an action")
			}
			n.URI = "mapper"
			n.Bindings[mapping.BindingKey] = plan
		} else if n.URI == "mapper" {
			return nil, fmt.Errorf("mapper requires a named core map")
		} else if name, ok := strings.CutPrefix(n.URI, "service:"); ok {
			sb := services[name]
			if sb == nil {
				return nil, fmt.Errorf("service %q not found", name)
			}
			if n.Kind == stepdef.Source {
				n.Flow.Contract = newFlowContract(sb)
				n.Bindings[FlowServiceBindingKey] = sb
			} else if err := checkServiceCallerStep(n.Kind, n.Options, nil, sb); err != nil {
				return nil, err
			}
			n.URI = "service"
			n.Bindings[mapping.ServiceBindingKey] = sb
		} else if n.URI == "service" {
			return nil, fmt.Errorf("service requires a named core service")
		}
		if n.Kind == stepdef.Source && df.Options.Service != "" {
			optSB := services[df.Options.Service]
			if optSB == nil {
				return nil, fmt.Errorf("options.service: service %q not found", df.Options.Service)
			}
			if n.URI == "service" {
				existingSB := n.Bindings[mapping.ServiceBindingKey].(*mapping.ServiceBinding)
				if existingSB.ID != optSB.ID {
					return nil, fmt.Errorf("options.service %q conflicts with service source %q", df.Options.Service, existingSB.Name)
				}
			} else {
				if err := checkSourceServiceMEP(n, optSB.Plan.ExchangePattern()); err != nil {
					return nil, fmt.Errorf("options.service %q: %w", df.Options.Service, err)
				}
				n.Flow.Contract = newFlowContract(optSB)
				n.Bindings[FlowServiceBindingKey] = optSB
			}
		}
		p, err := newProcessor(n)
		if info, ok := templates[n.ID]; ok && err != nil {
			return nil, fmt.Errorf("processor %q (%s): %w", info.Name, info.Origin, err)
		}
		return p, err
	}

	core := coreRefs{messages: map[string]dilMessage{}, resources: map[string]string{}, connections: map[string]dilConnection{}}
	for _, m := range doc.DIL.Core.Messages.Message {
		core.messages[m.Name] = m
	}
	for _, r := range doc.DIL.Core.Resources.Resource {
		core.resources[r.Name] = r.Content
	}
	for _, c := range doc.DIL.Core.Connections.Connection {
		core.connections[c.ID] = c
	}

	f, err := buildResolved(df, group, core, processor, templates, stepConns, preResolved, linkFormats)
	if err != nil {
		return nil, fmt.Errorf("flow %s: %w", df.ID, err)
	}

	input, err := selectInput(df, doc, core)
	if err != nil {
		return nil, err
	}
	f.Input = input
	return f, nil
}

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

// coreRefs are what steps can refer to in dil.core: messages and resources, by
// name, and connections, by id.
type coreRefs struct {
	messages    map[string]dilMessage
	resources   map[string]string
	connections map[string]dilConnection
}

func build(df dilFlow, core coreRefs, newProcessor func(*flowdef.Node) (stepdef.Processor, error)) (*flowdef.Flow, error) {
	return buildResolved(df, "", core, newProcessor, nil, nil, nil, nil)
}
func buildResolved(df dilFlow, integration string, core coreRefs, newProcessor func(*flowdef.Node) (stepdef.Processor, error), resolved map[string]ProcessorInfo, stepConns map[string]*stepdef.Connection, preResolved map[string]bool, linkFormats map[string]*linkFormatSpec) (*flowdef.Flow, error) {
	var (
		source     *flowdef.Node
		nodes      []*flowdef.Node
		byInLink   = map[string]*flowdef.Node{}         // inbound link id -> node
		inFormat   = map[string]string{}                // inbound link id -> declared format on inbound link
		outLinks   = map[*flowdef.Node][]dilLink{}      // node -> outbound links
		afterLinks = map[*flowdef.Node][]string{}       // node -> detached after observer inbound link ids
		errorLinks = map[*flowdef.Node][]string{}       // node -> detached onError observer inbound link ids
		compLinks  = map[*flowdef.Node]string{}         // node -> compensate route inbound link id
		errh       *flowdef.ErrorHandler                // the error step that takes every error
		matched    []*flowdef.ErrorHandler              // the error steps that take particular errors
		blocks     = map[string]string{}                // step of a block -> the id of its block, the call it was expanded from
		errLinks   = map[*flowdef.ErrorHandler]string{} // outbound link of an error step: the start of its error route
		flow       = &flowdef.Flow{ID: df.ID, Name: df.Name, Integration: integration, Version: versionText(df.Options.Version),
			Tenant: df.Options.Tenant, Environment: df.Options.Environment}
	)

	conc, err := parseConcurrency(df.Options.Concurrency)
	if err != nil {
		return nil, err
	}
	flow.Concurrency = conc
	if flow.ScopedHeaders, err = headerMode(df.Options.Headers); err != nil {
		return nil, err
	}
	if flow.History, err = historyOption(df.Options.History); err != nil {
		return nil, err
	}
	if flow.Resume, err = resumeOption(df.Options.Resume); err != nil {
		return nil, err
	}
	if flow.Rollback, err = rollbackMode(df.Options.Rollback); err != nil {
		return nil, err
	}
	if df.Options.PartitionBy != "" {
		if strings.TrimSpace(df.Options.PartitionBy) == "" {
			return nil, fmt.Errorf("options.partitionBy: expression must not be empty")
		}
		flow.PartitionExpr = df.Options.PartitionBy
		if compile := getPartitionKeyCompiler(); compile != nil {
			keyFn, err := compile(flow, df.Options.PartitionBy)
			if err != nil {
				return nil, fmt.Errorf("options.partitionBy: %w", err)
			}
			flow.PartitionKey = keyFn
		}
	}

	usedIDs := map[string]bool{}
	for _, s := range df.Steps.Step {
		if s.ID != "" {
			usedIDs[s.ID] = true
		}
		if s.Compensate != nil && s.Compensate.ID != "" {
			usedIDs[s.Compensate.ID] = true
		}
	}

	for _, s := range df.Steps.Step {
		switch s.Type {
		case flowdef.Source, flowdef.Action, flowdef.Router, flowdef.Sink:
		case "error":
			h, link, err := errorHandler(s, blocks)
			if err != nil {
				return nil, fmt.Errorf("step %s: %w", s.ID, err)
			}
			h.FromIntegration = s.FromIntegration
			switch {
			case h.Match != nil:
				matched = append(matched, h)
			case errh != nil:
				return nil, fmt.Errorf("step %s: flow has more than one error step that takes every error", s.ID)
			default:
				errh = h
			}
			errLinks[h] = link
			continue
		default:
			return nil, fmt.Errorf("step %s: unknown step type %q", s.ID, s.Type)
		}

		// Custom steps (flow components) export their first action step (setbody
		// or setheaders) with type "source". Lower it to an action preceded by
		// an implicit callable message source so the engine runs it on Send and
		// Request while preserving its step ID, schema validation, capabilities,
		// and static effects.
		entryActionSource := s.Type == flowdef.Source && isCustomEntrySource(knownURI(s))
		stepKind := s.Type
		if entryActionSource {
			stepKind = flowdef.Action
		}

		opts, uri := s.Options, s.URI
		var conn *stepdef.Connection
		var err error
		if info, prepared := resolved[s.ID]; prepared {
			conn = info.connection
		} else if preResolved[s.ID] {
			conn = stepConns[s.ID]
		} else {
			opts, uri, err = resolveRefs(s, core)
			if err == nil {
				opts, conn, err = resolveConnection(stepKind, uri, opts, core)
			}
			if err != nil && isUnknownStep(knownURI(s), stepKind) {
				// The processor reports the unknown step; what it refers to is moot.
				opts, uri, conn, err = s.Options, knownURI(s), nil, nil
			}
		}
		if err != nil {
			return nil, fmt.Errorf("step %s: %w", s.ID, err)
		}
		if opts == nil {
			opts = map[string]any{}
		}
		opts = textLists(opts)
		n := &flowdef.Node{ID: s.ID, Kind: stepKind, URI: uri, Options: opts, Measure: s.Measure, Flow: flow}
		if call := resolved[s.ID].call; call != "" {
			n.Block, blocks[s.ID] = call, call
		}
		if conn != nil {
			n.Bindings = stepdef.Params{stepdef.ConnectionBinding: conn}
		}
		if n.Kind == flowdef.Source && (n.URI == "flowlink" || n.URI == "flowlink-async") && opts["flowId"] == nil {
			// A flow link source listens for its own flow, which DIL leaves out.
			n.Options = maps.Clone(opts)
			n.Options["flowId"] = df.ID
		}
		if n.Kind == flowdef.Source && s.URI == "queue" && opts["path"] == nil {
			// A queue source with no queue name listens on the queue named
			// after its flow, as queue actions address it.
			n.Options = maps.Clone(opts)
			n.Options["path"] = df.ID
		}

		var ins []dilLink
		var outs []dilLink
		for _, l := range s.Links.Link {
			switch l.Bound {
			case "in":
				ins = append(ins, l)
			case "out":
				outs = append(outs, l)
			default:
				return nil, fmt.Errorf("step %s: link %s has invalid bound %q", s.ID, l.ID, l.Bound)
			}
		}

		wantIn, wantOut := 1, 1
		switch s.Type {
		case flowdef.Source:
			wantIn = 0
		case flowdef.Sink:
			wantOut = 0
			if s.WovenOut {
				wantOut = 1
			}
		case flowdef.Router:
			if len(outs) > 0 {
				wantOut = len(outs) // a router has one or more outbound links
			}
		}
		if len(ins) != wantIn || len(outs) != wantOut {
			return nil, fmt.Errorf("step %s: %s step needs %d inbound and %d outbound links, has %d and %d",
				s.ID, s.Type, wantIn, wantOut, len(ins), len(outs))
		}

		if s.Type == flowdef.Source {
			if source != nil {
				return nil, fmt.Errorf("step %s: flow has more than one source", s.ID)
			}
			if entryActionSource {
				base := "source:message"
				if s.ID != "" {
					base = "source:" + s.ID
				}
				srcNode := &flowdef.Node{
					ID:      uniqueStepID(base, usedIDs),
					Kind:    flowdef.Source,
					URI:     "message",
					Options: map[string]any{},
					Flow:    flow,
					Next:    []*flowdef.Node{n},
					Links:   []stepdef.Link{{}},
				}
				source = srcNode
				nodes = append(nodes, srcNode)
			} else {
				source = n
			}
		}
		for _, l := range ins {
			if _, dup := byInLink[l.ID]; dup {
				return nil, fmt.Errorf("step %s: inbound link %s is used by more than one step", s.ID, l.ID)
			}
			byInLink[l.ID] = n
			if l.Format != "" {
				inFormat[l.ID] = l.Format
			}
		}
		nodes = append(nodes, n)
		outLinks[n] = outs
		if len(s.AfterLinks) > 0 {
			afterLinks[n] = s.AfterLinks
		}
		if len(s.ErrorLinks) > 0 {
			errorLinks[n] = s.ErrorLinks
		}
		if s.Compensate != nil {
			comp, link, err := compensation(s.ID, s.Compensate)
			if err != nil {
				return nil, fmt.Errorf("step %s: %w", s.ID, err)
			}
			n.Compensate = comp
			compLinks[n] = link
		}
	}

	if source == nil {
		return nil, fmt.Errorf("flow has no source step")
	}

	lookupLinkFormat := func(raw string) (*linkFormatSpec, error) {
		if raw == "" {
			return nil, nil
		}
		if spec := linkFormats[raw]; spec != nil {
			return spec, nil
		}
		if fam := builtinLinkFamily(raw); fam != "" {
			return builtinLinkFormatSpec(fam), nil
		}
		return nil, fmt.Errorf("unknown link format (want json, xml, csv, yaml, text, binary or a declared format)")
	}

	for _, n := range nodes {
		outs := outLinks[n]
		for i, l := range outs {
			target, ok := byInLink[l.ID]
			if !ok {
				return nil, fmt.Errorf("step %s: outbound link %s has no target", n.ID, l.ID)
			}
			outSpec, err := lookupLinkFormat(l.Format)
			if err != nil {
				return nil, fmt.Errorf("step %s: link %s: %w", n.ID, l.ID, err)
			}
			inSpec, err := lookupLinkFormat(inFormat[l.ID])
			if err != nil {
				return nil, fmt.Errorf("step %s: link %s: %w", target.ID, l.ID, err)
			}
			if outSpec != nil && inSpec != nil && outSpec.name != inSpec.name {
				return nil, fmt.Errorf("step %s: link %s: inbound and outbound link formats disagree", n.ID, l.ID)
			}
			spec := outSpec
			if spec == nil {
				spec = inSpec
			}
			link := stepdef.Link{Rule: l.Rule, Language: l.Language, Expression: l.Expression}
			if spec != nil {
				link.Format = spec.name
				link.FormatFamily = spec.family
				link.FormatIdentity = spec.identity
				if n.LinkValidators == nil {
					n.LinkValidators = make([]func(context.Context, message.Message) error, len(outs))
				}
				n.LinkValidators[i] = spec.validate
			}
			n.Next = append(n.Next, target)
			n.Links = append(n.Links, link)
		}
		for _, id := range afterLinks[n] {
			target, ok := byInLink[id]
			if !ok {
				return nil, fmt.Errorf("step %s: after link %s has no target", n.ID, id)
			}
			n.After = append(n.After, target)
		}
		for _, id := range errorLinks[n] {
			target, ok := byInLink[id]
			if !ok {
				return nil, fmt.Errorf("step %s: onError link %s has no target", n.ID, id)
			}
			n.OnError = append(n.OnError, target)
		}
		if link := compLinks[n]; link != "" {
			target, ok := byInLink[link]
			if !ok {
				return nil, fmt.Errorf("step %s: compensate link %s has no target", n.ID, link)
			}
			n.Compensate.Route = target
		}
	}

	type walkItem struct {
		node         *flowdef.Node
		noCompensate bool
	}
	starts := []walkItem{{node: source}}
	for _, h := range append(append([]*flowdef.ErrorHandler(nil), matched...), errh) {
		if h == nil || errLinks[h] == "" {
			continue
		}
		route, ok := byInLink[errLinks[h]]
		if !ok {
			return nil, fmt.Errorf("step %s: outbound link %s has no target", h.ID, errLinks[h])
		}
		h.Route = route
		starts = append(starts, walkItem{node: route, noCompensate: true})
	}

	// Walk every path from the source, error steps and compensation routes so
	// the engine never sees a cycle or a dangling step. Every step has one
	// inbound link, so the paths form trees.
	seen := map[*flowdef.Node]bool{}
	for todo := starts; len(todo) > 0; {
		item := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		n := item.node
		if seen[n] {
			return nil, fmt.Errorf("step %s: flow contains a cycle", n.ID)
		}
		seen[n] = true
		if item.noCompensate && n.Compensate != nil {
			return nil, fmt.Errorf("step %s: a step in an error or compensate route cannot have a compensate", n.ID)
		}
		for _, next := range n.Next {
			todo = append(todo, walkItem{node: next, noCompensate: item.noCompensate})
		}
		for _, after := range n.After {
			todo = append(todo, walkItem{node: after, noCompensate: item.noCompensate})
		}
		for _, onErr := range n.OnError {
			todo = append(todo, walkItem{node: onErr, noCompensate: item.noCompensate})
		}
		if n.Compensate != nil && n.Compensate.Route != nil {
			todo = append(todo, walkItem{node: n.Compensate.Route, noCompensate: true})
		}
	}
	if len(seen) != len(nodes) {
		return nil, fmt.Errorf("flow has %d steps not reachable from the source", len(nodes)-len(seen))
	}

	for _, n := range nodes {
		p, err := newProcessor(n)
		if err != nil {
			return nil, fmt.Errorf("step %s: %w", n.ID, err)
		}
		n.Processor = p
	}

	flow.Source, flow.Error, flow.Handlers = source, errh, matched
	return flow, nil
}

// OptionError is a flow option (or the integration field that gives its
// default) with a value that is not one of those the flow allows. Its text
// never shows the value, which may be anything.
type OptionError struct {
	Option  string   // such as headers
	Allowed []string // the values allowed
}

func (e *OptionError) Error() string {
	quoted := make([]string, len(e.Allowed))
	for i, a := range e.Allowed {
		quoted[i] = strconv.Quote(a)
	}
	return "options." + e.Option + ": want " + strings.Join(quoted, " or ")
}

// headerMode reads flow.options.headers: "open" (the default, also for none)
// or "scoped", in any case; it reports whether the headers are scoped.
func headerMode(v any) (scoped bool, err error) {
	if v == nil {
		return false, nil
	}
	s, _ := v.(string)
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "open":
		return false, nil
	case "scoped":
		return true, nil
	}
	return false, &OptionError{Option: "headers", Allowed: []string{"open", "scoped"}}
}

// historyOption reads flow.options.history: true or false, also as text (DIL
// converted from XML has only text); nil when the flow does not say.
func historyOption(v any) (*bool, error) { return flowBoolOption("history", v) }

// resumeOption reads flow.options.resume: true or false, as history is read;
// false when the flow does not say.
func resumeOption(v any) (bool, error) {
	on, err := flowBoolOption("resume", v)
	return on != nil && *on, err
}

// rollbackMode reads flow.options.rollback: "auto" or "manual" (case-insensitive);
// "" when the flow does not say (which defaults to auto when any step compensates).
func rollbackMode(v any) (string, error) {
	if v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", &OptionError{Option: "rollback", Allowed: []string{"auto", "manual"}}
	}
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return "", nil
	case "auto":
		return "auto", nil
	case "manual":
		return "manual", nil
	}
	return "", &OptionError{Option: "rollback", Allowed: []string{"auto", "manual"}}
}

// flowBoolOption reads a flow option that is true or false, also as text (DIL
// converted from XML has only text); nil when the flow does not have it.
func flowBoolOption(name string, v any) (*bool, error) {
	var on bool
	switch x := v.(type) {
	case nil:
		return nil, nil
	case bool:
		on = x
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "true":
			on = true
		case "false":
		default:
			return nil, &OptionError{Option: name, Allowed: []string{"true", "false"}}
		}
	default:
		return nil, &OptionError{Option: name, Allowed: []string{"true", "false"}}
	}
	return &on, nil
}

// listOptions are the step options that DIL may write as a list of names; the
// steps' schemas only have scalar options, so they get the list as
// comma-separated text.
var listOptions = []string{"forwardHeaders"}

// textLists returns opts with the options of listOptions that are lists of
// strings as comma-separated text. Anything else stays as it is, for the
// step's schema to check.
func textLists(opts map[string]any) map[string]any {
	out, cloned := opts, false
	for _, name := range listOptions {
		list, ok := opts[name].([]any)
		if !ok {
			continue
		}
		parts := make([]string, 0, len(list))
		for _, v := range list {
			s, isText := v.(string)
			if !isText {
				parts = nil
				break
			}
			parts = append(parts, s)
		}
		if parts == nil && len(list) > 0 {
			continue
		}
		if !cloned {
			out, cloned = maps.Clone(opts), true
		}
		out[name] = strings.Join(parts, ",")
	}
	return out
}

// maxFlowConcurrency is the upper bound on flow.options.concurrency.
const maxFlowConcurrency = 1024

// parseConcurrency parses flow.options.concurrency: nil (default 0 -> 1), or
// an integer (or numeric string, as DIL converted from XML uses) in 1..1024.
func parseConcurrency(v any) (int, error) {
	if v == nil {
		return 0, nil
	}
	var n int
	switch x := v.(type) {
	case float64:
		if x != float64(int(x)) || x < 1 || x > maxFlowConcurrency {
			return 0, fmt.Errorf("options.concurrency: want an integer between 1 and %d", maxFlowConcurrency)
		}
		n = int(x)
	case int:
		if x < 1 || x > maxFlowConcurrency {
			return 0, fmt.Errorf("options.concurrency: want an integer between 1 and %d", maxFlowConcurrency)
		}
		n = x
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(x))
		if err != nil || parsed < 1 || parsed > maxFlowConcurrency {
			return 0, fmt.Errorf("options.concurrency: want an integer between 1 and %d", maxFlowConcurrency)
		}
		n = parsed
	default:
		return 0, fmt.Errorf("options.concurrency: want an integer between 1 and %d", maxFlowConcurrency)
	}
	return n, nil
}

// versionText is the version of a flow as text: DIL writes it as a number.
func versionText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case string:
		return x
	}
	return fmt.Sprint(v)
}

// unknownSteps names the steps that DIL exports with the URI "unknown", by
// what only that step has in its type and options.
var unknownSteps = []struct {
	uri   string
	match func(dilStep) bool
}{
	{"deadletter", hasOption("", "deadLetterQueue")},
	{"flowlink", hasOption("", "targetFlowId")},
	{"flowlink", hasOption(flowdef.Source, "transport")},
	{"flv", hasRule("subcollection")},
	{"exceltoxml", hasRule("worksheet")},
	// formtoxml has no options at all, so any other option-less action is taken for it.
	{"formtoxml", func(s dilStep) bool { return s.Type == flowdef.Action && len(s.Options) == 0 }},
}

// hasOption matches a step of the type (any if empty) with the option.
func hasOption(kind, option string) func(dilStep) bool {
	return func(s dilStep) bool {
		_, ok := s.Options[option]
		return ok && (kind == "" || kind == s.Type)
	}
}

// hasRule matches a step whose option rules is a list with a rule that has the key.
func hasRule(key string) func(dilStep) bool {
	return func(s dilStep) bool {
		rules, _ := s.Options["rules"].([]any)
		for _, r := range rules {
			if rule, _ := r.(map[string]any); rule[key] != nil {
				return true
			}
		}
		return false
	}
}

// isCustomEntrySource reports whether uri names a Fluxygen custom step / flow
// component entry action that DIL exports with type "source".
func isCustomEntrySource(uri string) bool {
	name, _, _ := strings.Cut(uri, ":")
	return name == "setbody" || name == "setheaders"
}

// uniqueStepID returns base if unused, otherwise base-2, base-3, ... and
// marks the chosen id in used.
func uniqueStepID(base string, used map[string]bool) string {
	if !used[base] {
		used[base] = true
		return base
	}
	for n := 2; ; n++ {
		cand := fmt.Sprintf("%s-%d", base, n)
		if !used[cand] {
			used[cand] = true
			return cand
		}
	}
}

// knownURI returns the step's URI; for "unknown", the URI of the step its
// type and options identify, if any.
func knownURI(s dilStep) string {
	if s.URI == "unknown" {
		for _, u := range unknownSteps {
			if u.match(s) {
				return u.uri
			}
		}
	}
	return s.URI
}

// jsonOptionSteps are the steps whose option rules is a list of objects. The
// steps' schemas only have scalar options, so they get the list as JSON text.
var jsonOptionSteps = map[string]bool{"flv": true, "exceltoxml": true}

// stepOptions returns the options and URI of a step that refers to nothing in
// dil.core.
func stepOptions(s dilStep) (map[string]any, string, error) {
	uri := knownURI(s)
	scheme, _, _ := strings.Cut(uri, ":")
	if scheme == "settenantvariable" {
		return decodedValue(s.Options), uri, nil
	}
	if scheme == "https" {
		if cs, ok := s.Options["certificateStore"]; ok && cs != nil {
			if _, isText := cs.(string); !isText {
				data, err := json.Marshal(cs)
				if err != nil {
					return nil, "", err
				}
				opts := maps.Clone(s.Options)
				opts["certificateStore"] = string(data)
				return opts, uri, nil
			}
		}
	}
	if !jsonOptionSteps[scheme] {
		return s.Options, uri, nil
	}
	rules, ok := s.Options["rules"]
	if _, isText := rules.(string); !ok || isText {
		return s.Options, uri, nil
	}
	data, err := json.Marshal(rules)
	if err != nil {
		return nil, "", err
	}
	opts := maps.Clone(s.Options)
	opts["rules"] = string(data)
	return opts, uri, nil
}

// decodedValue returns the options of a settenantvariable step with its value
// as text. DIL carries that value in base64, such as dGVzdA== for test. A value
// that is no base64, or does not decode to text, is already the text itself.
func decodedValue(opts map[string]any) map[string]any {
	v, ok := opts["value"].(string)
	if !ok || v == "" {
		return opts
	}
	raw, err := base64.StdEncoding.DecodeString(v)
	if err != nil || !utf8.Valid(raw) {
		return opts
	}
	for _, r := range string(raw) {
		if r < ' ' && r != '\n' && r != '\r' && r != '\t' {
			return opts
		}
	}
	out := maps.Clone(opts)
	out["value"] = string(raw)
	return out
}

// nonNegativeInt returns v, a JSON number or (as DIL converted from XML has
// it) a string, as an int of 0 or more.
func nonNegativeInt(v any) (int, error) {
	var n float64
	switch x := v.(type) {
	case float64:
		n = x
	case string:
		var err error
		if n, err = strconv.ParseFloat(x, 64); err != nil {
			return 0, fmt.Errorf("want an integer, got %q", x)
		}
	default:
		return 0, fmt.Errorf("want an integer, got %v", v)
	}
	if n < 0 || n != float64(int(n)) {
		return 0, fmt.Errorf("want an integer of 0 or more, got %v", v)
	}
	return int(n), nil
}

// resolveRefs returns the step's options and URI, resolving what the URI or
// options refer to in dil.core, so the processor needs no knowledge of DIL:
//
//   - <scheme>:message:<name> (such as setheaders) adds the option "headers":
//     that message's headers as a JSON array of {name, value, language}
//   - <scheme>:ref:<name> (such as jsonvalidator) adds the option "resource":
//     that resource's content; the URI becomes <scheme>
//   - option privateKeyUri or keyFileName "ref:<name>" is replaced by that resource's content
func resolveRefs(s dilStep, core coreRefs) (map[string]any, string, error) {
	opts, uri, err := resolveStepURI(s, core)
	if err != nil {
		return nil, "", err
	}
	for _, opt := range []string{"privateKeyUri", "keyFileName"} {
		if ref, ok := opts[opt].(string); ok {
			if name, isRef := strings.CutPrefix(ref, "ref:"); isRef {
				content, found := core.resources[name]
				if !found {
					return nil, "", fmt.Errorf("resource %q not found in dil.core.resources", name)
				}
				out := make(map[string]any, len(opts))
				maps.Copy(out, opts)
				out[opt] = content
				opts = out
			}
		}
	}
	return opts, uri, nil
}

func resolveStepURI(s dilStep, core coreRefs) (map[string]any, string, error) {
	scheme, rest, _ := strings.Cut(s.URI, ":")
	// Mapper and service steps own their full name suffix, including imported
	// namespaces named "ref" or "message". Those are not legacy resource/message URIs.
	if scheme == "mapper" || scheme == "service" || scheme == "store" {
		return s.Options, s.URI, nil
	}
	if name, ok := strings.CutPrefix(rest, "ref:"); ok {
		content, ok := core.resources[name]
		if !ok {
			return nil, "", fmt.Errorf("resource %q not found in dil.core.resources", name)
		}
		opts := make(map[string]any, len(s.Options)+1)
		maps.Copy(opts, s.Options)
		opts["resource"] = content
		return opts, scheme, nil
	}
	name, ok := strings.CutPrefix(rest, "message:")
	if !ok {
		return stepOptions(s)
	}
	m, ok := core.messages[name]
	if !ok {
		return nil, "", fmt.Errorf("message %q not found in dil.core.messages", name)
	}

	headers := make([]map[string]string, 0, len(m.Headers.Header))
	for _, h := range m.Headers.Header {
		headers = append(headers, map[string]string{"name": h.Name, "value": h.Value, "language": h.Language})
	}
	data, err := json.Marshal(headers)
	if err != nil {
		return nil, "", err
	}
	opts := make(map[string]any, len(s.Options)+1)
	maps.Copy(opts, s.Options)
	opts["headers"] = string(data)
	return opts, s.URI, nil
}
