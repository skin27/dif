package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"dif/engine"
	flowdef "dif/flows/definition"
	flowimpl "dif/flows/impl"
	"dif/internal/dilsyntax"
	"dif/internal/flowcheck"
	"dif/internal/mapping"
	"dif/internal/program"
	stepdef "dif/steps/definition"
)

// ProgramSource supplies either a local path or immutable bytes. Path is an
// explicit trusted origin for imports; leave it empty for HTTPS/anonymous input.
type ProgramSource = program.Source
type ProgramLimits = program.Limits
type ProgramDocumentInfo = program.DocumentInfo
type IntegrationInfo = flowimpl.IntegrationInfo
type ReferenceInfo = flowimpl.ReferenceInfo

type ProgramFlowInfo struct {
	Origin      string          `json:"origin"`
	Integration IntegrationInfo `json:"integration"`
	References  []ReferenceInfo `json:"references"`
	Flow        *FlowInfo       `json:"flow"`
}
type ProgramInfo struct {
	Documents []ProgramDocumentInfo `json:"documents"`
	Flows     []ProgramFlowInfo     `json:"flows"`
	// Diagnostics are those of all flows, in the order of the flows.
	Diagnostics []Diagnostic `json:"diagnostics,omitempty"`
	// Links are the links between the flows of the program, in the order of the
	// flows they come from.
	Links []FlowLinkInfo `json:"links,omitempty"`

	sources       map[string]*dilsyntax.SourceMap // by origin, to locate diagnostics added later
	subscriptions []programSubscription           // the subscribe sources, for CheckHistory
	views         []program.ViewEntry             // the declared views, for CheckHistory
}

// FlowLinkInfo is a link from one flow of a program to another: a flowlink
// step to the flow it calls, a service call to the flow that provides the
// service, an event source that listens to the events of one flow, a
// subscribe source that gets what leaves a step of one flow, or a step that
// writes to a queue or topic to a flow that reads from it. Step is the step
// of From that makes the link, if one does; for a subscription the step
// subscribed to. It names flows, steps and the service only, never a channel
// or an option value.
//
// Kind is flowlink, service, event or subscribe, or that of a channel: queue
// or topic; request, the queue a request step sends to, and reply, the queue
// the replies to its requests come back on; deadletter, the queue of a
// deadletter step. Status is, for a subscription, failed or any when it is
// not to the messages that left the step.
type FlowLinkInfo struct {
	From    string `json:"from"`
	Step    string `json:"step,omitempty"`
	To      string `json:"to"`
	Kind    string `json:"kind"`
	Service string `json:"service,omitempty"`
	Status  string `json:"status,omitempty"`
}

// foundLink is a link as the steps of a flow say it. For a service call, To is
// the id of the service; for a step that writes to a channel, channel is the
// key of the channel, and the link goes to every flow that reads from it.
type foundLink struct {
	FlowLinkInfo
	channel string
}

// channelLinkKind returns the kind of the link a step named step makes by
// writing to its i-th channel, with key: the kind of the channel, or what the
// step uses it for.
func channelLinkKind(step string, i int, key string) string {
	switch {
	case step == "request" && i == 0, step == "deadletter":
		return step
	case step == "request":
		return "reply"
	}
	kind, _, _ := strings.Cut(key, ":")
	return kind
}

const serviceBindingPrefix = "service\x00"

type serviceTarget struct {
	id, name string
}

// PreparedProgram owns snapshots and statically validated, immutable flow plans.
// It is reusable: each Load constructs independent graphs and message defaults.
type PreparedProgram struct {
	resolved         *program.Result
	infos            []*FlowInfo
	bindings         map[string]bool
	targets          map[string][]string
	serviceProviders map[string]string
	serviceNames     map[string]string
	serviceCalls     map[string][]serviceTarget
	links            []FlowLinkInfo
	subscriptions    []programSubscription // the subscribe sources of its flows
	viewDiags        []Diagnostic          // diagnostics for dil.core.views declarations
}

// PrepareProgram resolves and validates a group without constructing processors.
// Flowlink dependencies are checked separately so an interactive host can include
// compatible flows it already registered. Load and InspectProgram check them.
func PrepareProgram(ctx context.Context, sources []ProgramSource, limits ProgramLimits) (*PreparedProgram, error) {
	steps, err := stepRegistry()
	if err != nil {
		return nil, err
	}
	r, err := program.Resolve(ctx, sources, limits)
	if err != nil {
		return nil, err
	}
	if err := validateProcessorChecks(steps, r.ProcessorChecks); err != nil {
		return nil, err
	}
	p := &PreparedProgram{
		resolved:         r,
		bindings:         map[string]bool{},
		targets:          map[string][]string{},
		serviceProviders: map[string]string{},
		serviceNames:     map[string]string{},
		serviceCalls:     map[string][]serviceTarget{},
	}
	// Unknown steps and options that do not match their schemas are collected
	// over all steps of all flows; any other error stops validation. With
	// problems, the error is a *DiagnosticsError that reads as the first.
	var problems []Diagnostic
	var first error
	fail := func(err error) (*PreparedProgram, error) {
		if problems != nil {
			return nil, &DiagnosticsError{Diagnostics: problems, err: first}
		}
		return nil, err
	}
	validate := func(n *flowdef.Node) (stepdef.Processor, error) { return nil, validatePreparedNode(steps, n) }
	var calls []exchangeCall             // request-reply flowlinks, for exchange-mismatch
	oneWay := map[string]*flowdef.Node{} // the flows whose source is one-way, by id: their source
	byFlow := map[string]int{}           // the index of a flow's info in p.infos, by id
	origins := map[string]string{}       // the document of a flow, by id
	var links []foundLink                // the links of the flows, as found
	consumers := map[string][]string{}   // the flows that read from a channel, by its key
	for _, entry := range r.Flows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var found []Diagnostic
		f, err := entry.Plan.Build(loaderOptions(steps), func(n *flowdef.Node) (stepdef.Processor, error) {
			err := validatePreparedNode(steps, n)
			if template, _ := n.Bindings["dif.internal.actionTemplate"].(bool); !template {
				if ds := stepDiagnostics(entry.Plan.ID, n, err); ds != nil {
					found = append(found, ds...)
					return nil, nil
				}
			}
			return nil, err
		})
		if found != nil {
			if first == nil {
				// The error of the first problem, as a validation that stops there has it.
				_, plain := entry.Plan.Build(loaderOptions(steps), validate)
				if plain == nil {
					plain = errors.New(found[0].String())
				}
				first = fmt.Errorf("%s: integration %q: %w", entry.Origin, entry.Plan.Integration.ID, plain)
			}
			locate(found, entry.Origin, r.SourceMaps[entry.Origin])
			problems = append(problems, found...)
			if err != nil {
				return fail(err)
			}
			continue
		}
		if err != nil {
			err = fmt.Errorf("%s: integration %q: %w", entry.Origin, entry.Plan.Integration.ID, err)
			if d, ok := flowOptionDiagnostic(entry.Plan.ID, err); ok {
				// A flow option with a value it does not allow: reported with
				// the others, at the option (or the integration's field).
				if first == nil {
					first = err
				}
				ds := []Diagnostic{d}
				locate(ds, entry.Origin, r.SourceMaps[entry.Origin])
				problems = append(problems, ds...)
				continue
			}
			return fail(err)
		}
		info, err := inspectFlow(steps, f)
		if err != nil {
			return fail(fmt.Errorf("%s: flow %q: %w", entry.Origin, f.ID, err))
		}
		locate(info.Diagnostics, entry.Origin, r.SourceMaps[entry.Origin])
		byFlow[f.ID], origins[f.ID] = len(p.infos), entry.Origin
		if flowcheck.OneWay(steps.Endpoint(f.Source)) {
			oneWay[f.ID] = f.Source
		}
		p.infos = append(p.infos, info)
		p.bindings[f.ID] = f.Source.URI == "flowlink" || f.Source.URI == "flowlink-async"
		if p.bindings[f.ID] {
			if id, ok := f.Source.Options["flowId"].(string); ok && id != "" && id != f.ID {
				return fail(fmt.Errorf("flow %q: flowlink source flowId must match its flow id", f.ID))
			}
		}
		if f.Source.URI == "service" {
			if sb, ok := f.Source.Bindings[mapping.ServiceBindingKey].(*mapping.ServiceBinding); ok && sb != nil {
				if prev, exists := p.serviceProviders[sb.ID]; exists {
					return fail(fmt.Errorf("duplicate service provider for %q in flows %q and %q", sb.Name, prev, f.ID))
				}
				p.serviceProviders[sb.ID] = f.ID
				p.serviceNames[sb.ID] = sb.Name
				p.bindings[serviceBindingPrefix+sb.ID] = true
			}
		}
		if name, _, _ := strings.Cut(f.Source.URI, ":"); name == "event" {
			if id, _ := f.Source.Options["flowId"].(string); id != "" {
				links = append(links, foundLink{FlowLinkInfo: FlowLinkInfo{From: id, To: f.ID, Kind: "event"}})
			}
		} else if name == "subscribe" {
			ps, problem := subscriptionOf(steps, f.ID, f.Source)
			if problem != nil {
				ds := []Diagnostic{*problem}
				locate(ds, entry.Origin, r.SourceMaps[entry.Origin])
				info.Diagnostics = append(info.Diagnostics, ds...)
			} else {
				p.subscriptions = append(p.subscriptions, ps)
			}
		}
		var visit func(*flowdef.Node)
		visit = func(n *flowdef.Node) {
			if n == nil {
				return
			}
			if n.Kind != stepdef.Source && (n.URI == "flowlink" || n.URI == "flowlink-async") {
				if id, ok := n.Options["targetFlowId"].(string); ok {
					p.targets[f.ID] = append(p.targets[f.ID], id)
					links = append(links, foundLink{FlowLinkInfo: FlowLinkInfo{From: f.ID, Step: n.ID, To: id, Kind: "flowlink"}})
					if ep := steps.Endpoint(n); ep != nil && ep.Exchange == stepdef.RequestReply {
						calls = append(calls, exchangeCall{flow: f.ID, step: n.ID, target: id})
					}
				}
			}
			if n.Kind != stepdef.Source && n.URI == "service" {
				if sb, ok := n.Bindings[mapping.ServiceBindingKey].(*mapping.ServiceBinding); ok && sb != nil {
					p.serviceCalls[f.ID] = append(p.serviceCalls[f.ID], serviceTarget{id: sb.ID, name: sb.Name})
					links = append(links, foundLink{FlowLinkInfo: FlowLinkInfo{From: f.ID, Step: n.ID, To: sb.ID, Kind: "service", Service: sb.Name}})
				}
			}
			// The queues and topics the step reads from and writes to, as its
			// definition says without a processor: the key stays in here.
			in, outs := steps.Channels(n)
			if in != "" && n == f.Source {
				consumers[in] = append(consumers[in], f.ID)
			}
			step, _, _ := strings.Cut(n.URI, ":")
			for i, key := range outs {
				links = append(links, foundLink{FlowLinkInfo{From: f.ID, Step: n.ID, Kind: channelLinkKind(step, i, key)}, key})
			}
			for _, next := range n.Next {
				visit(next)
			}
			for _, after := range n.After {
				visit(after)
			}
			for _, onErr := range n.OnError {
				visit(onErr)
			}
		}
		visit(f.Source)
		for _, h := range f.ErrorHandlers() {
			visit(h.Route)
		}
	}
	if problems != nil {
		return fail(nil)
	}
	for _, call := range calls {
		src, ok := oneWay[call.target]
		if !ok {
			continue // not one-way, or not of this program (a flow of the host is not known here)
		}
		info := p.infos[byFlow[call.flow]]
		ds := []Diagnostic{{Flow: call.flow, Step: call.step, Severity: SeverityWarning, Code: flowcheck.CodeExchangeMismatch,
			Message: fmt.Sprintf("flowlink waits for the reply of flow %s, but its source %s is one-way: the step gets its own message back at once, not the outcome of that flow", call.target, src.ID),
			Hint:    fmt.Sprintf(`set exchange: "one-way" on this step, or make source %s of flow %s request-reply`, src.ID, call.target)}}
		locate(ds, origins[call.flow], r.SourceMaps[origins[call.flow]])
		info.Diagnostics = append(info.Diagnostics, ds...)
	}
	links = append(links, p.checkSubscriptions(byFlow, origins)...)
	p.viewDiags = p.checkViews(byFlow)
	p.links = programLinks(links, p.serviceProviders, consumers, byFlow)
	return p, nil
}

// programLinks returns the links between the flows of the program, by the
// index of a flow: those to or from a flow outside it are dropped, a service
// call gets the flow that provides its service, a step that writes to a
// channel a link to every flow that reads from it, and the links of a flow
// stay in the order of its steps.
func programLinks(found []foundLink, providers map[string]string, consumers map[string][]string, byFlow map[string]int) []FlowLinkInfo {
	var links []FlowLinkInfo
	for _, f := range found {
		targets := []string{f.To}
		switch {
		case f.channel != "":
			targets = consumers[f.channel]
		case f.Kind == "service":
			targets = []string{providers[f.To]}
		}
		for _, to := range targets {
			l := f.FlowLinkInfo
			l.To = to
			_, from := byFlow[l.From]
			_, known := byFlow[l.To]
			if from && known {
				links = append(links, l)
			}
		}
	}
	sort.SliceStable(links, func(i, j int) bool { return byFlow[links[i].From] < byFlow[links[j].From] })
	return links
}

// exchangeCall is a request-reply flowlink step of a flow to the flow target.
type exchangeCall struct {
	flow, step, target string
}

// CheckFlowLinks validates literal targets against this group and the host's
// existing flows (value true means a compatible flowlink source).
func (p *PreparedProgram) CheckFlowLinks(existing map[string]bool) error {
	for _, entry := range p.resolved.Flows {
		for _, target := range p.targets[entry.Plan.ID] {
			compatible, ok := p.bindings[target]
			if !ok {
				compatible, ok = existing[target]
			}
			if !ok {
				return fmt.Errorf("flow %q: missing flowlink target %q", entry.Plan.ID, target)
			}
			if !compatible {
				return fmt.Errorf("flow %q: target %q has no compatible flowlink source", entry.Plan.ID, target)
			}
		}
		for id, flowID := range p.serviceProviders {
			if flowID == entry.Plan.ID && existing[serviceBindingPrefix+id] {
				return fmt.Errorf("flow %q: duplicate service provider for %q", flowID, p.serviceNames[id])
			}
		}
		for _, target := range p.serviceCalls[entry.Plan.ID] {
			if p.bindings[serviceBindingPrefix+target.id] || existing[serviceBindingPrefix+target.id] {
				continue
			}
			return fmt.Errorf("flow %q: missing service provider for %q", entry.Plan.ID, target.name)
		}
	}
	return nil
}

// MissingFlowLinks returns the literal flowlink targets neither the program
// nor existing has, sorted and without duplicates: what CheckFlowLinks would
// refuse as a missing flowlink target. A host that installs flows one at a
// time can tolerate them by adding them to existing.
func (p *PreparedProgram) MissingFlowLinks(existing map[string]bool) []string {
	var missing []string
	for _, entry := range p.resolved.Flows {
		for _, target := range p.targets[entry.Plan.ID] {
			if _, ok := p.bindings[target]; ok {
				continue
			}
			if _, ok := existing[target]; ok {
				continue
			}
			missing = append(missing, target)
		}
	}
	sort.Strings(missing)
	return slices.Compact(missing)
}

// Info returns independent metadata without option, expression, or resource values.
func (p *PreparedProgram) Info() *ProgramInfo {
	info := &ProgramInfo{
		Documents:     []ProgramDocumentInfo{},
		Flows:         []ProgramFlowInfo{},
		Links:         append([]FlowLinkInfo(nil), p.links...),
		Diagnostics:   append([]Diagnostic(nil), p.viewDiags...),
		sources:       p.resolved.SourceMaps,
		subscriptions: p.subscriptions,
		views:         cloneViewEntries(p.resolved.Views),
	}
	for _, doc := range p.resolved.Documents {
		doc.Imports = append([]program.Dependency{}, doc.Imports...)
		doc.Integrations = append([]IntegrationInfo{}, doc.Integrations...)
		doc.Formats = append([]FormatInfo{}, doc.Formats...)
		doc.Maps = append([]MapInfo{}, doc.Maps...)
		doc.Services = append([]ServiceInfo{}, doc.Services...)
		for i := range doc.Services {
			doc.Services[i].InputHeaders = append([]HeaderInfo{}, doc.Services[i].InputHeaders...)
			doc.Services[i].OutputHeaders = append([]HeaderInfo{}, doc.Services[i].OutputHeaders...)
		}
		doc.Functions = append([]mapping.FunctionInfo{}, doc.Functions...)
		for i := range doc.Functions {
			doc.Functions[i].Parameters = append([]mapping.ParameterInfo{}, doc.Functions[i].Parameters...)
		}
		doc.Processors = append([]flowimpl.ProcessorInfo{}, doc.Processors...)
		for i := range doc.Processors {
			doc.Processors[i].Parameters = append([]mapping.ParameterInfo{}, doc.Processors[i].Parameters...)
			doc.Processors[i].Steps = append([]flowimpl.ProcessorStepInfo(nil), doc.Processors[i].Steps...)
		}
		doc.Connections = append([]flowimpl.ConnectionInfo{}, doc.Connections...)
		doc.Stores = append([]StoreInfo(nil), doc.Stores...)
		doc.Views = append([]ViewInfo(nil), doc.Views...)
		for i := range doc.Views {
			doc.Views[i].Fields = append([]ViewFieldInfo(nil), doc.Views[i].Fields...)
		}
		info.Documents = append(info.Documents, doc)
	}
	for i, e := range p.resolved.Flows {
		// Inspection contains only safe scalar metadata and slices.
		f := *p.infos[i]
		if f.Service != nil {
			f.Service = cloneServiceInfo(*f.Service)
		}
		f.Steps = append([]NodeInfo{}, f.Steps...)
		for j := range f.Steps {
			if f.Steps[j].Processor != nil {
				v := *f.Steps[j].Processor
				v.Parameters = append([]mapping.ParameterInfo{}, v.Parameters...)
				v.Steps = append([]flowimpl.ProcessorStepInfo(nil), v.Steps...)
				f.Steps[j].Processor = &v
			}
			if f.Steps[j].Mapping != nil {
				m := *f.Steps[j].Mapping
				f.Steps[j].Mapping = &m
			}
			if f.Steps[j].Service != nil {
				f.Steps[j].Service = cloneServiceInfo(*f.Steps[j].Service)
			}
			f.Steps[j].Links = append([]LinkInfo{}, f.Steps[j].Links...)
			f.Steps[j].Capabilities = append([]Capability(nil), f.Steps[j].Capabilities...)
		}
		f.Configuration = append([]ConfigurationInfo{}, f.Configuration...)
		if f.Error != nil {
			v := *f.Error
			v.Matches = append([]string{}, v.Matches...)
			f.Error = &v
		}
		f.ErrorHandlers = append([]ErrorInfo{}, f.ErrorHandlers...)
		for j := range f.ErrorHandlers {
			f.ErrorHandlers[j].Matches = append([]string{}, f.ErrorHandlers[j].Matches...)
		}
		f.Diagnostics = append([]Diagnostic(nil), f.Diagnostics...)
		info.Diagnostics = append(info.Diagnostics, f.Diagnostics...)
		info.Flows = append(info.Flows, ProgramFlowInfo{e.Origin, e.Plan.Integration, append([]ReferenceInfo{}, e.Plan.References...), &f})
	}
	return info
}

type Program struct {
	Flows   []*Flow
	Views   []ViewSpec
	Info    *ProgramInfo
	runtime *Runtime
}

// Load constructs the complete stopped group after checking all references.
// Existing bindings allow a host to link to already registered flows.
func (p *PreparedProgram) Load(ctx context.Context, runtime *Runtime, onResult func(string, *Result, error), existing map[string]bool) (*Program, error) {
	if err := p.CheckFlowLinks(existing); err != nil {
		return nil, err
	}
	if len(p.resolved.Flows) == 0 {
		return nil, fmt.Errorf("program contains no flows")
	}
	if runtime != nil {
		if err := runtime.channels.Check(); err != nil {
			return nil, err
		}
		if runtime.policy != nil {
			if ds := p.Info().CheckPolicy(runtime.policy); len(ds) > 0 {
				return nil, policyError(ds)
			}
		}
	}
	if ds := p.subscriptionErrors(runtime); len(ds) > 0 {
		return nil, &DiagnosticsError{Diagnostics: ds, err: errors.New(ds[0].String())}
	}
	if ds := p.viewErrors(runtime); len(ds) > 0 {
		return nil, &DiagnosticsError{Diagnostics: ds, err: errors.New(ds[0].String())}
	}
	steps, err := stepRegistry()
	if err != nil {
		return nil, err
	}
	// The runtime the flows are built in: the default one when none is given.
	target := runtime
	if target == nil {
		if target, err = defaults.defaultRuntime(); err != nil {
			return nil, err
		}
	}
	if err := p.declareStores(target); err != nil {
		return nil, err
	}
	loaded := &Program{Flows: []*Flow{}, Views: p.Views(), Info: p.Info(), runtime: runtime}
	for _, entry := range p.resolved.Flows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		f, err := entry.Plan.Build(loaderOptions(steps), func(n *flowdef.Node) (stepdef.Processor, error) {
			return target.processor(steps, n)
		})
		if err != nil {
			return nil, fmt.Errorf("%s: flow %q initialization failed: %w", entry.Origin, entry.Plan.ID, err)
		}
		var callback func(*Result, error)
		if onResult != nil {
			callback = func(res *Result, err error) { onResult(f.ID, res, err) }
		}
		if runtime != nil {
			if err := runtime.checkResume(f); err != nil {
				return nil, fmt.Errorf("%s: %w", entry.Origin, err)
			}
		}
		rec := runtime.recorderFor(f)
		if runtime != nil {
			runtime.flows.note(f.ID, rec != nil)
		}
		loaded.Flows = append(loaded.Flows, newFlow(f, callback, target.events, target.errors, rec, runtime.checkpointerFor(f)))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return loaded, nil
}

func preparePath(path string) (*PreparedProgram, error) {
	return PrepareProgram(context.Background(), []ProgramSource{{Name: path, Path: path}}, ProgramLimits{})
}
func LoadProgram(path string, onResult func(string, *Result, error)) (*Program, error) {
	p, err := preparePath(path)
	if err != nil {
		return nil, err
	}
	return p.Load(context.Background(), nil, onResult, nil)
}
func (r *Runtime) LoadProgram(path string, onResult func(string, *Result, error)) (*Program, error) {
	p, err := preparePath(path)
	if err != nil {
		return nil, err
	}
	return p.Load(context.Background(), r, onResult, nil)
}
func InspectProgram(path string) (*ProgramInfo, error) {
	p, err := preparePath(path)
	if err != nil {
		return nil, err
	}
	if err := p.CheckFlowLinks(nil); err != nil {
		return nil, err
	}
	return p.Info(), nil
}
func ValidateProgram(path string) error { _, err := InspectProgram(path); return err }

// FlowBindings reports compatible already-registered flowlink and service sources.
func FlowBindings(runners []*engine.Runner) map[string]bool {
	bindings := map[string]bool{}
	for _, r := range runners {
		in, _ := r.LocalChannels()
		bindings[r.ID()] = in == "queue:flowlink:"+r.ID()
		if id, ok := strings.CutPrefix(in, "queue:service:"); ok && id != "" {
			bindings[serviceBindingPrefix+id] = true
		}
	}
	return bindings
}
