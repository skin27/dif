package api

import (
	"fmt"

	flowdef "dif/flows/definition"
	stepdef "dif/steps/definition"
)

// Export binding keys attached by PreparedProgram.ExportFlows to carry
// non-secret metadata for transpilers without leaking raw DIL structures.
const (
	ExportResourceNameBindingKey    = "dif.export.resourceName"
	ExportExplicitOptionsBindingKey = "dif.export.explicitOptions"
)

// ExportFlows builds the validated, resolved flow graphs for read-only export
// (such as transpiling to Apache Camel). It verifies flow links and static
// flowcheck errors first, applies URI paths, typed connection fields, and
// schema defaults to each node's Options, and NEVER decrypts ENC(...) values,
// constructs live processors, reads keystores, opens sockets, or touches the
// filesystem.
func (p *PreparedProgram) ExportFlows() ([]*flowdef.Flow, error) {
	if p == nil || p.resolved == nil {
		return nil, fmt.Errorf("prepared program is nil")
	}
	if err := p.CheckFlowLinks(nil); err != nil {
		return nil, err
	}
	if len(p.resolved.Flows) == 0 {
		return nil, fmt.Errorf("program contains no flows")
	}
	info := p.Info()
	var errs []Diagnostic
	for _, d := range info.Diagnostics {
		if d.Severity == SeverityError {
			errs = append(errs, d)
		}
	}
	if len(errs) > 0 {
		return nil, &DiagnosticsError{
			Diagnostics: errs,
			err:         fmt.Errorf("static validation failed: %s", errs[0].String()),
		}
	}

	steps, err := stepRegistry()
	if err != nil {
		return nil, err
	}
	flows := make([]*flowdef.Flow, 0, len(p.resolved.Flows))
	for _, entry := range p.resolved.Flows {
		resByStep := map[string]string{}
		for _, ref := range entry.Plan.References {
			if ref.Kind == "resource" && ref.Step != "" && ref.Name != "" {
				resByStep[ref.Step] = ref.Name
			}
		}
		f, err := entry.Plan.Build(loaderOptions(steps), func(n *flowdef.Node) (stepdef.Processor, error) {
			explicit := make(map[string]bool, len(n.Options))
			for k := range n.Options {
				explicit[k] = true
			}
			params, err := steps.ResolvedOptions(n)
			if err != nil {
				return nil, err
			}
			delete(params, stepdef.Links)
			n.Options = params
			if n.Bindings == nil {
				n.Bindings = stepdef.Params{}
			}
			n.Bindings[ExportExplicitOptionsBindingKey] = explicit
			if name, ok := resByStep[n.ID]; ok {
				n.Bindings[ExportResourceNameBindingKey] = name
			}
			return nil, nil
		})
		if err != nil {
			return nil, fmt.Errorf("%s: flow %q: %w", entry.Origin, entry.Plan.ID, err)
		}
		flows = append(flows, f)
	}
	return flows, nil
}
