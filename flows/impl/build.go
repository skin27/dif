package impl

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	flowdef "dif/flows/definition"
	"dif/internal/mapping"
	"dif/message"
	stepdef "dif/steps/definition"
)

// PartitionKeyCompiler compiles a flow's partitionBy expression into a key
// extractor function. The caller supplies it (Options.PartitionKey) so
// flows/impl remains independent of step implementations.
type PartitionKeyCompiler func(*flowdef.Flow, string) (func(context.Context, message.Message) (string, error), error)

// Options are the collaborators the loader takes from its caller, so that
// flows/impl depends neither on the step implementations nor on the registry.
// The zero value compiles no partitionBy expression and treats every step as
// known.
type Options struct {
	// PartitionKey compiles flow.options.partitionBy into Flow.PartitionKey.
	// Without it the flow keeps only the expression (Flow.PartitionExpr) and
	// runs unpartitioned.
	PartitionKey PartitionKeyCompiler

	// StepKnown tells whether a step name has a processor for a step type. A
	// step whose name has none has its references (connection, ref:,
	// message:) left unresolved, so that the error of the step is that it is
	// unknown rather than what it refers to.
	StepKnown func(name, kind string) bool
}

func (o Options) isUnknownStep(uri, kind string) bool {
	name, _, _ := strings.Cut(uri, ":")
	return o.StepKnown != nil && !o.StepKnown(name, kind)
}

// Parse converts a DIL JSON document holding exactly one flow into the flow model.
// newProcessor creates the processor for each node.
func Parse(data []byte, loader Options, newProcessor func(*flowdef.Node) (stepdef.Processor, error)) (*flowdef.Flow, error) {
	return parse(data, loader, newProcessor, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
}

func parse(data []byte, loader Options, newProcessor func(*flowdef.Node) (stepdef.Processor, error), plans map[string]*mapping.Plan, services map[string]*mapping.ServiceBinding, scopes map[string]*mapping.Functions, templates map[string]ProcessorInfo, stores map[string]stepdef.Store, views map[string]stepdef.View, stepConns map[string]*stepdef.Connection, stepStores map[string]map[string]stepdef.Store, stepViews map[string]map[string]stepdef.View, preResolved map[string]bool, linkFormats map[string]*linkFormatSpec) (*flowdef.Flow, error) {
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

	f, err := buildResolved(df, group, core, loader, processor, templates, stepConns, preResolved, linkFormats)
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

// coreRefs are what steps can refer to in dil.core: messages and resources, by
// name, and connections, by id.
type coreRefs struct {
	messages    map[string]dilMessage
	resources   map[string]string
	connections map[string]dilConnection
}

func build(df dilFlow, core coreRefs, newProcessor func(*flowdef.Node) (stepdef.Processor, error)) (*flowdef.Flow, error) {
	return buildResolved(df, "", core, Options{}, newProcessor, nil, nil, nil, nil)
}
func buildResolved(df dilFlow, integration string, core coreRefs, loader Options, newProcessor func(*flowdef.Node) (stepdef.Processor, error), resolved map[string]ProcessorInfo, stepConns map[string]*stepdef.Connection, preResolved map[string]bool, linkFormats map[string]*linkFormatSpec) (*flowdef.Flow, error) {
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
		if compile := loader.PartitionKey; compile != nil {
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
			if err != nil && loader.isUnknownStep(knownURI(s), stepKind) {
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
