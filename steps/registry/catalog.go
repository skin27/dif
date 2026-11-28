package registry

import (
	"slices"
	"strings"

	stepdef "dif/steps/definition"
)

// Tiers of the catalog: the core is the small set of steps a beginner learns
// first; every other step is extended. A schema says its step's tier with the
// key tier.
const (
	TierCore     = "core"
	TierExtended = "extended"
)

// StepInfo describes a registered step for a catalog, from its definition and
// schema. Its JSON form is what dif catalog --output json writes.
type StepInfo struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`              // source, action, router or sink
	Pattern     string `json:"pattern,omitempty"` // Enterprise Integration Pattern; "" for none
	Title       string `json:"title,omitempty"`   // the title of the schema
	Description string `json:"description"`
	Tier        string `json:"tier"` // TierCore or TierExtended

	// AliasOf is the name of the step this one is another name of; Aliases
	// are the other names of this step (of the same kind).
	AliasOf string   `json:"aliasOf,omitempty"`
	Aliases []string `json:"aliases,omitempty"`

	Options []OptionInfo `json:"options"` // sorted by name

	// Exchanges are the exchanges the step supports as an endpoint, its
	// default first (see stepdef.Definition.Exchanges); nil when not declared.
	// The step has a choice when it has the option exchange.
	Exchanges []string `json:"exchanges,omitempty"`

	// Capabilities are the kinds of outside resources (net.connect,
	// net.listen, fs.read, fs.write, env) the step touches when the flow sets
	// none of its options, sorted: the step's declaration evaluated with the
	// defaults of its schema. Options can add some (a key file, a trust store)
	// or take some away; dif describe lists those of a flow. Empty: the step
	// touches nothing outside the process; nil: it declares nothing.
	Capabilities []string `json:"capabilities"`

	// Connections are the kinds of typed connection (dil.core.connections)
	// the step takes with its option connection.
	Connections []string `json:"connections,omitempty"`

	// Effect is what the step is known to do to a message when the flow sets
	// none of its options, for the static checks; nil when the step declares
	// nothing or its declaration needs the options of a flow.
	Effect *EffectInfo `json:"effect,omitempty"`

	Examples []stepdef.Example `json:"examples,omitempty"`
}

// OptionInfo describes one option of a step, from its schema.
type OptionInfo struct {
	Name        string   `json:"name"`
	Type        string   `json:"type"` // string, integer, number or boolean
	Title       string   `json:"title,omitempty"`
	Description string   `json:"description,omitempty"`
	Default     any      `json:"default,omitempty"` // nil for none
	Required    bool     `json:"required,omitempty"`
	Enum        []any    `json:"enum,omitempty"`    // the values it may have; nil for any
	Minimum     *float64 `json:"minimum,omitempty"` // for a number; nil for none
}

// EffectInfo is the part of a step's stepdef.Effect a reader can act on.
type EffectInfo struct {
	Needs     string `json:"needs,omitempty"`     // the body family the step needs (json, xml, csv, text, binary)
	Tolerant  bool   `json:"tolerant,omitempty"`  // another body gives a useless result instead of a failure
	KeepsBody bool   `json:"keepsBody,omitempty"` // the body stays as it is
	Makes     string `json:"makes,omitempty"`     // the body family it makes; "" when not known
	Media     string `json:"media,omitempty"`     // the Content-Type it sets with that body
	Headers   string `json:"headers,omitempty"`   // keep, add or remove: what happens to the other headers
	Reply     bool   `json:"reply,omitempty"`     // it may choose the reply or end the message early
	Stops     bool   `json:"stops,omitempty"`     // the message never goes on after it
}

// Steps returns the registered steps, sorted by name and kind.
func (r *Registry) Steps() []StepInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	steps := make([]StepInfo, 0, len(r.defs))
	for _, e := range r.defs {
		info := StepInfo{Name: e.def.Name, Kind: e.def.Kind, Pattern: e.def.Pattern, Title: e.schema.title,
			Description: e.schema.description, Tier: e.schema.tier, AliasOf: e.def.AliasOf,
			Exchanges: slices.Clone(e.def.Exchanges), Examples: slices.Clone(e.def.Examples)}
		for _, name := range e.schema.names {
			p := e.schema.props[name]
			info.Options = append(info.Options, OptionInfo{
				Name: name, Type: p.typ, Title: p.title, Description: p.description, Default: p.def,
				Required: slices.Contains(e.schema.required, name), Enum: slices.Clone(p.enum), Minimum: p.minimum,
			})
		}
		for _, other := range r.defs {
			if other.def.AliasOf == e.def.Name && other.def.Kind == e.def.Kind {
				info.Aliases = append(info.Aliases, other.def.Name)
			}
		}
		slices.Sort(info.Aliases)
		if c := e.def.Connection; c != nil {
			info.Connections = slices.Clone(c.Kinds)
		}
		info.Capabilities = capabilityKinds(e)
		info.Effect = effectInfo(e)
		steps = append(steps, info)
	}
	slices.SortFunc(steps, func(a, b StepInfo) int {
		return strings.Compare(a.Name+"/"+a.Kind, b.Name+"/"+b.Kind)
	})
	return steps
}

// capabilityKinds evaluates a step's declared capabilities with the defaults
// of its schema and returns their kinds; nil when it declares none, or when
// the declaration fails without the options of a flow.
func capabilityKinds(e entry) (kinds []string) {
	if e.def.Capabilities == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			kinds = nil
		}
	}()
	kinds = []string{}
	for _, c := range e.def.Capabilities(e.schema.defaults()) {
		if !slices.Contains(kinds, c.Kind) {
			kinds = append(kinds, c.Kind)
		}
	}
	slices.Sort(kinds)
	return kinds
}

// effectInfo evaluates a step's declared effect with the defaults of its
// schema; nil when it declares none, cannot tell, or fails without the options
// of a flow.
func effectInfo(e entry) (info *EffectInfo) {
	if e.def.Effect == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			info = nil
		}
	}()
	x := e.def.Effect(e.schema.defaults())
	if x == nil {
		return nil
	}
	info = &EffectInfo{Needs: x.Requires.Family, Tolerant: x.Tolerant && x.Requires.Family != "", KeepsBody: x.KeepBody,
		Headers: x.Headers, Reply: x.Reply || x.Returns, Stops: x.Stops}
	if !x.KeepBody {
		info.Makes, info.Media = x.Body.Family, x.Body.Media
	}
	return info
}
