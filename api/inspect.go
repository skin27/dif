package api

import (
	"fmt"
	"sort"
	"strings"

	flowdef "dif/flows/definition"
	flowimpl "dif/flows/impl"
	"dif/internal/mapping"
	stepdef "dif/steps/definition"
	"dif/steps/registry"
)

// FlowInfo describes a statically validated flow without exposing option values
// or URI paths, which may contain credentials; the capabilities of the steps
// name only hosts, ports, paths and variable names. Steps include the error route.
type FlowInfo struct {
	ID            string              `json:"id"`
	Name          string              `json:"name"`
	Integration   string              `json:"integration,omitempty"`
	Source        string              `json:"source"`
	Concurrency   int                 `json:"concurrency,omitempty"`
	Partitioned   bool                `json:"partitioned,omitempty"`
	History       *bool               `json:"history,omitempty"`  // the flow's history option; nil if it has none
	Resume        bool                `json:"resume,omitempty"`   // the flow's resume option
	Rollback      string              `json:"rollback,omitempty"` // the flow's rollback option ("auto", "manual", or "")
	Service       *ServiceInfo        `json:"service,omitempty"`
	Steps         []NodeInfo          `json:"steps"`
	Error         *ErrorInfo          `json:"error,omitempty"`
	ErrorHandlers []ErrorInfo         `json:"errorHandlers,omitempty"`
	Configuration []ConfigurationInfo `json:"configuration"`
	// Diagnostics are the findings of the static checks of the flow; see Diagnostic.
	Diagnostics []Diagnostic `json:"diagnostics,omitempty"`
}

type NodeInfo struct {
	Processor  *flowimpl.ProcessorInfo `json:"processor,omitempty"`
	Mapping    *MapInfo                `json:"mapping,omitempty"`
	Service    *ServiceInfo            `json:"service,omitempty"`
	ID         string                  `json:"id"`
	Kind       string                  `json:"kind"`
	Step       string                  `json:"step"`
	Links      []LinkInfo              `json:"links"`
	Compensate *CompensationInfo       `json:"compensate,omitempty"`
	// Interceptor is the step an interceptor added; empty for the flow's own steps.
	Interceptor bool `json:"interceptor,omitempty"`
	// Block is the id of the block the step is a step of: the call of a processor
	// with steps that the step was expanded from; empty for any other step.
	Block string `json:"block,omitempty"`
	// Capabilities are the outside resources the step can touch: its entry in
	// the program's manifest. Targets are addresses, paths and variable names,
	// never userinfo, queries or other option values. CapabilitiesUndeclared
	// is a step that declares none, such as a custom step without them.
	Capabilities           []Capability `json:"capabilities,omitempty"`
	CapabilitiesUndeclared bool         `json:"capabilitiesUndeclared,omitempty"`
}

type MapInfo = mapping.Info
type ServiceInfo = mapping.ServiceInfo
type HeaderInfo = mapping.HeaderInfo
type FormatInfo = flowimpl.FormatInfo
type MappingLimits = mapping.Limits

func cloneServiceInfo(s ServiceInfo) *ServiceInfo {
	s.InputHeaders = append([]HeaderInfo(nil), s.InputHeaders...)
	s.OutputHeaders = append([]HeaderInfo(nil), s.OutputHeaders...)
	return &s
}

type LinkInfo struct {
	Target   string `json:"target"`
	Rule     string `json:"rule,omitempty"`
	Language string `json:"language,omitempty"`
	Format   string `json:"format,omitempty"`
}

type CompensationInfo struct {
	ID           string `json:"id"`
	Redeliveries int    `json:"redeliveries"`
	DelayMillis  int64  `json:"delayMillis"`
	Target       string `json:"target"`
}

type ErrorInfo struct {
	ID              string   `json:"id"`
	Redeliveries    int      `json:"redeliveries"`
	DelayMillis     int64    `json:"delayMillis"`
	Target          string   `json:"target,omitempty"`
	Matches         []string `json:"matches,omitempty"`         // the options that restrict which errors it takes, never their values
	Unhandled       bool     `json:"unhandled,omitempty"`       // the message still fails after the error route
	FromIntegration bool     `json:"fromIntegration,omitempty"` // inherited from the enclosing integration
	// Step is the step whose failures the handler takes (a catch): set only when
	// its errorStep is exactly the id of one step, or of one block, of the tree
	// from the source, never a pattern and never a step of an error route.
	Step string `json:"step,omitempty"`
}

// ConfigurationInfo identifies required options and optional environment
// fallbacks. It never includes the configured value.
type ConfigurationInfo struct {
	StepID      string `json:"stepId"`
	Option      string `json:"option"`
	Required    bool   `json:"required"`
	Environment string `json:"environment,omitempty"`
}

// Validate checks DIL structure, graph, references and registered option schemas.
// Processor-specific semantics and external resources are checked only by Load.
func Validate(path string) error {
	_, err := Inspect(path)
	return err
}

// Inspect validates a flow without constructing processors or starting sources.
func Inspect(path string) (*FlowInfo, error) {
	data, err := readDocument(path)
	if err != nil {
		return nil, err
	}
	return InspectBytes(data)
}

// InspectBytes statically validates a previously resolved DIL document.
func InspectBytes(data []byte) (*FlowInfo, error) {
	steps, err := stepRegistry()
	if err != nil {
		return nil, err
	}
	f, err := parseFlow(steps, data, func(n *flowdef.Node) (stepdef.Processor, error) {
		return nil, steps.Validate(n)
	})
	if err != nil {
		return nil, err
	}
	return inspectFlow(steps, f)
}

func inspectFlow(steps *registry.Registry, f *flowdef.Flow) (*FlowInfo, error) {
	if f.ID == "" {
		return nil, fmt.Errorf("flow has no id")
	}
	info := &FlowInfo{
		ID:            f.ID,
		Name:          f.Name,
		Integration:   f.Integration,
		Source:        f.Source.ID,
		Partitioned:   f.PartitionExpr != "" || f.PartitionKey != nil,
		Steps:         []NodeInfo{},
		Configuration: []ConfigurationInfo{},
	}
	if f.Concurrency > 1 {
		info.Concurrency = f.Concurrency
	}
	if f.History != nil {
		on := *f.History
		info.History = &on
	}
	info.Resume = f.Resume
	info.Rollback = f.Rollback
	if sb, ok := f.Source.Bindings[flowimpl.FlowServiceBindingKey].(*mapping.ServiceBinding); ok && sb != nil {
		info.Service = cloneServiceInfo(sb.Plan.Info())
	}
	ids := map[string]bool{}
	tree := treeSteps(f.Source)
	for _, e := range f.ErrorHandlers() {
		if e.ID == "" || ids[e.ID] {
			return nil, fmt.Errorf("error step id %q is empty or duplicated", e.ID)
		}
		ids[e.ID] = true
		ei := ErrorInfo{ID: e.ID, Redeliveries: e.Redeliveries, DelayMillis: e.RedeliveryDelay.Milliseconds(),
			Matches: append([]string(nil), e.Matches...), Unhandled: e.Unhandled, FromIntegration: e.FromIntegration}
		if step := e.Patterns["errorStep"]; tree[step] && !strings.ContainsAny(step, "*?") {
			ei.Step = step
		}
		if e.Route != nil {
			ei.Target = e.Route.ID
		}
		if e == f.Error {
			info.Error = &ei
		} else {
			info.ErrorHandlers = append(info.ErrorHandlers, ei)
		}
	}
	var visit func(*flowdef.Node) error
	visit = func(n *flowdef.Node) error {
		if n.ID == "" || ids[n.ID] {
			return fmt.Errorf("step id %q is empty or duplicated", n.ID)
		}
		ids[n.ID] = true
		name, _, _ := strings.Cut(n.URI, ":")
		node := NodeInfo{ID: n.ID, Kind: n.Kind, Step: name, Links: []LinkInfo{}, Interceptor: strings.HasPrefix(n.ID, flowimpl.InterceptorPrefix), Block: n.Block}
		var declared bool
		node.Capabilities, declared = stepCapabilities(steps, n)
		node.CapabilitiesUndeclared = !declared
		if info, ok := n.Bindings["dif.internal.processorInfo"].(flowimpl.ProcessorInfo); ok {
			node.Processor = &info
		}
		if p, ok := n.Bindings[mapping.BindingKey].(*mapping.Plan); ok {
			info := p.Info()
			node.Mapping = &info
		}
		if sb, ok := n.Bindings[mapping.ServiceBindingKey].(*mapping.ServiceBinding); ok && sb != nil {
			node.Service = cloneServiceInfo(sb.Plan.Info())
		}
		for i, target := range n.Next {
			link := LinkInfo{Target: target.ID}
			if i < len(n.Links) {
				link.Rule, link.Language, link.Format = n.Links[i].Rule, n.Links[i].Language, n.Links[i].Format
			}
			node.Links = append(node.Links, link)
		}
		for _, target := range n.After {
			node.Links = append(node.Links, LinkInfo{Target: target.ID, Rule: "after"})
		}
		for _, target := range n.OnError {
			node.Links = append(node.Links, LinkInfo{Target: target.ID, Rule: "onError"})
		}
		if n.Compensate != nil && n.Compensate.Route != nil {
			if n.Compensate.ID == "" || ids[n.Compensate.ID] {
				return fmt.Errorf("compensate id %q is empty or duplicated", n.Compensate.ID)
			}
			ids[n.Compensate.ID] = true
			node.Compensate = &CompensationInfo{
				ID:           n.Compensate.ID,
				Redeliveries: n.Compensate.Redeliveries,
				DelayMillis:  n.Compensate.RedeliveryDelay.Milliseconds(),
				Target:       n.Compensate.Route.ID,
			}
		}
		info.Steps = append(info.Steps, node)
		entry := stepsForInspection(n)
		for _, option := range entry.Options {
			env := ""
			for _, word := range strings.Fields(option.Description) {
				if strings.HasPrefix(word, "DIF_") {
					env = strings.TrimRight(word, ".,;)")
				}
			}
			if option.Required || env != "" {
				info.Configuration = append(info.Configuration, ConfigurationInfo{StepID: n.ID, Option: option.Name, Required: option.Required, Environment: env})
			}
		}
		for _, next := range n.Next {
			if err := visit(next); err != nil {
				return err
			}
		}
		for _, after := range n.After {
			if err := visit(after); err != nil {
				return err
			}
		}
		for _, onErr := range n.OnError {
			if err := visit(onErr); err != nil {
				return err
			}
		}
		if n.Compensate != nil && n.Compensate.Route != nil {
			if err := visit(n.Compensate.Route); err != nil {
				return err
			}
		}
		return nil
	}
	if err := visit(f.Source); err != nil {
		return nil, err
	}
	for _, e := range f.ErrorHandlers() {
		if e.Route == nil {
			continue
		}
		if err := visit(e.Route); err != nil {
			return nil, err
		}
	}
	sort.Slice(info.Configuration, func(i, j int) bool {
		a, b := info.Configuration[i], info.Configuration[j]
		if a.StepID == b.StepID {
			return a.Option < b.Option
		}
		return a.StepID < b.StepID
	})
	info.Diagnostics = checkFlow(steps, f)
	return info, nil
}

// treeSteps returns the ids of the steps of the tree from source along its
// links, and those of their blocks: the steps a catch can belong to. The steps
// of error routes and of observer chains are not among them.
func treeSteps(source *flowdef.Node) map[string]bool {
	ids := map[string]bool{}
	seen := map[*flowdef.Node]bool{}
	var walk func(*flowdef.Node)
	walk = func(n *flowdef.Node) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		ids[n.ID] = true
		if n.Block != "" {
			ids[n.Block] = true
		}
		for _, next := range n.Next {
			walk(next)
		}
	}
	walk(source)
	delete(ids, "")
	return ids
}

// Use the registry's same kind fallback order when describing options.
func stepsForInspection(n *flowdef.Node) StepInfo {
	name, _, _ := strings.Cut(n.URI, ":")
	kinds := []string{n.Kind}
	if n.Kind == stepdef.Action {
		kinds = append(kinds, stepdef.Router, stepdef.Sink)
	}
	if n.Kind == stepdef.Sink {
		kinds = append(kinds, stepdef.Action)
	}
	for _, kind := range kinds {
		for _, s := range StepCatalog() {
			if s.Name == name && s.Kind == kind {
				return s
			}
		}
	}
	return StepInfo{}
}
