package registry

import (
	"strings"

	flowdef "dif/flows/definition"
	stepdef "dif/steps/definition"
)

// Capabilities returns the outside resources the step of node n can touch, as
// its definition's Capabilities says from the node's validated options (with
// the typed connection it refers to merged in). declared is false if the step
// declares none, is not registered or its options are not valid. It constructs
// no processor.
func (r *Registry) Capabilities(n *flowdef.Node) (caps []stepdef.Capability, declared bool) {
	e, params, err := r.parametersWithValues(n, false)
	if err != nil || e.def.Capabilities == nil {
		return nil, false
	}
	return e.def.Capabilities(params), true
}

// Channels returns the channels of the process the step of node n reads from
// and writes to, as its definition's Channels says from the node's validated
// options, defaults applied. It returns none if the step declares none, is not
// registered or its options are not valid. It constructs no processor.
func (r *Registry) Channels(n *flowdef.Node) (in string, outs []string) {
	name, _, _ := strings.Cut(n.URI, ":")
	if e, ok := r.lookup(name, n.Kind); !ok || e.def.Channels == nil {
		return "", nil // most steps: no need to validate their options again
	}
	e, params, err := r.parametersWithValues(n, false)
	if err != nil || e.def.Channels == nil {
		return "", nil
	}
	return e.def.Channels(params)
}
