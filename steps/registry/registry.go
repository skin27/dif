// Package registry maps DIL step URIs to step processors. It validates a
// step's options against the processor's JSON Schema before creating it, so
// a flow with an invalid step can never be installed.
package registry

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	flowdef "dif/flows/definition"
	"dif/internal/secret"
	stepdef "dif/steps/definition"
)

// Registry holds step definitions by name and kind. It is safe for concurrent use.
type Registry struct {
	mu   sync.RWMutex
	defs map[string]entry // name + "/" + kind
}

type entry struct {
	def    stepdef.Definition
	schema *schema
}

// New returns an empty registry.
func New() *Registry {
	return &Registry{defs: map[string]entry{}}
}

// Register adds a step definition. Its schema must compile, and its name and
// kind must not be registered yet.
func (r *Registry) Register(d stepdef.Definition) error {
	switch {
	case d.Name == "" || strings.Contains(d.Name, ":"):
		return fmt.Errorf("register step %q: invalid name", d.Name)
	case d.Kind != stepdef.Source && d.Kind != stepdef.Action && d.Kind != stepdef.Router && d.Kind != stepdef.Sink:
		return fmt.Errorf("register step %s: invalid kind %q", d.Name, d.Kind)
	case d.New == nil:
		return fmt.Errorf("register step %s (%s): New is nil", d.Name, d.Kind)
	}
	for i, x := range d.Exchanges {
		if (x != stepdef.OneWay && x != stepdef.RequestReply) || slices.Contains(d.Exchanges[:i], x) {
			return fmt.Errorf("register step %s (%s): invalid exchanges %v", d.Name, d.Kind, d.Exchanges)
		}
	}
	s, err := compile(d.Schema)
	if err != nil {
		return fmt.Errorf("register step %s (%s): %w", d.Name, d.Kind, err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	key := d.Name + "/" + d.Kind
	if _, dup := r.defs[key]; dup {
		return fmt.Errorf("register step %s (%s): already registered", d.Name, d.Kind)
	}
	r.defs[key] = entry{d, s}
	return nil
}

// Processor creates the processor for a flow node. The scheme of the node's
// URI names the step ("file" for "file:/data/in"); the rest of the URI is
// passed as the "path" option unless the options set it. The options are
// validated against the step's schema.
//
// An action node may use a sink processor (the message passes on unchanged
// after it is consumed) or a router processor (one that passes the message on
// or stops it, such as a filter), in that order of preference; a sink node may
// use an action processor.
// A router processor gets the node's outbound links as Params[stepdef.Links].
func (r *Registry) Processor(n *flowdef.Node) (stepdef.Processor, error) {
	return r.ProcessorWithParams(n, nil)
}

// ProcessorWithParams injects trusted runtime bindings after option validation.
//
// Encrypted values, ENC(salt|iv|cipher) as the Java EncryptionUtil writes them,
// are replaced by their plain text in the options the processor gets. The
// password is DIF_ENCRYPTION_PASSWORD (or the file DIF_ENCRYPTION_PASSWORD_FILE
// names). Validate and the flow model never hold the plain text.
func (r *Registry) ProcessorWithParams(n *flowdef.Node, bindings stepdef.Params) (stepdef.Processor, error) {
	e, params, err := r.parameters(n)
	if err != nil {
		return nil, err
	}
	name, _, _ := strings.Cut(n.URI, ":")
	if err := decryptParams(params); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	for _, key := range e.def.RuntimeBindings {
		if value, ok := n.Bindings[key]; ok {
			params[key] = value
		}
		if value, ok := bindings[key]; ok {
			params[key] = value
		}
	}
	p, err := e.def.New(n.ID, params)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if !implements(p, e.def.Kind) {
		return nil, fmt.Errorf("%s: processor %T is not a %s processor", name, p, e.def.Kind)
	}
	return p, nil
}

// Validate checks the registered step and its option schema without constructing
// a processor. It does not check expressions or external resources.
func (r *Registry) Validate(n *flowdef.Node) error {
	_, _, err := r.parameters(n)
	return err
}

// ValidateRedacted checks the same schema as Validate, omitting supplied option
// values from diagnostics. This is useful when validating document groups.
func (r *Registry) ValidateRedacted(n *flowdef.Node) error {
	_, _, err := r.parametersWithValues(n, false)
	return err
}

func (r *Registry) parameters(n *flowdef.Node) (entry, stepdef.Params, error) {
	return r.parametersWithValues(n, true)
}

func (r *Registry) parametersWithValues(n *flowdef.Node, values bool) (entry, stepdef.Params, error) {
	name, path, _ := strings.Cut(n.URI, ":")
	if marked, _ := n.Bindings["dif.internal.actionTemplate"].(bool); marked {
		if err := r.ValidateActionTemplate(n, nil); err != nil {
			return entry{}, nil, err
		}
	}
	e, ok := r.lookup(name, n.Kind)
	if !ok {
		return entry{}, nil, r.unknownStep(name, n.Kind)
	}

	opts := make(map[string]any, len(n.Options)+1)
	maps.Copy(opts, n.Options)
	if _, set := opts["path"]; path != "" && !set {
		opts["path"] = path
	}
	if err := applyConnection(e.def, n, opts); err != nil {
		return entry{}, nil, fmt.Errorf("%s: %w", name, err)
	}
	params, err := e.schema.validateOptions(opts, values)
	if err != nil {
		return entry{}, nil, fmt.Errorf("%s: %w", name, err)
	}
	if p := e.schema.reconcileExchange(opts, params); p != nil {
		return entry{}, nil, fmt.Errorf("%s: %w", name, &OptionErrors{Problems: []OptionProblem{*p}})
	}

	if e.def.Kind == stepdef.Router {
		links := n.Links
		if len(links) != len(n.Next) { // a flow built without link attributes
			links = make([]stepdef.Link, len(n.Next))
		}
		params[stepdef.Links] = links
	}

	return e, params, nil
}

// StepInfo describes a registered step for a catalog, from its definition and schema.
type StepInfo struct {
	Name        string
	Kind        string // Source, Action, Router or Sink
	Pattern     string // Enterprise Integration Pattern; "" for none
	Description string
	Options     []OptionInfo // sorted by name
	// Exchanges are the exchanges the step supports as an endpoint, its
	// default first (see stepdef.Definition.Exchanges); nil when not declared.
	// The step has a choice when it has the option exchange.
	Exchanges []string `json:"Exchanges,omitempty"`
}

// OptionInfo describes one option of a step, from its schema.
type OptionInfo struct {
	Name        string
	Type        string // string, integer, number or boolean
	Description string
	Default     any // nil for none
	Required    bool
}

// Steps returns the registered steps, sorted by name and kind.
func (r *Registry) Steps() []StepInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	steps := make([]StepInfo, 0, len(r.defs))
	for _, e := range r.defs {
		info := StepInfo{Name: e.def.Name, Kind: e.def.Kind, Pattern: e.def.Pattern, Description: e.schema.description,
			Exchanges: append([]string(nil), e.def.Exchanges...)}
		for _, name := range e.schema.names {
			p := e.schema.props[name]
			info.Options = append(info.Options, OptionInfo{
				Name: name, Type: p.typ, Description: p.description, Default: p.def,
				Required: slices.Contains(e.schema.required, name),
			})
		}
		steps = append(steps, info)
	}
	slices.SortFunc(steps, func(a, b StepInfo) int {
		return strings.Compare(a.Name+"/"+a.Kind, b.Name+"/"+b.Kind)
	})
	return steps
}

// Has reports whether a node of kind can use a step named name.
func (r *Registry) Has(name, kind string) bool {
	_, ok := r.lookup(name, kind)
	return ok
}

// usableKinds are the kinds of processors a node of kind may use, in order of
// preference.
func usableKinds(kind string) []string {
	kinds := []string{kind}
	switch kind {
	case stepdef.Action:
		kinds = append(kinds, stepdef.Router, stepdef.Sink) // a wastebin router stops the message, its sink would not
	case stepdef.Sink:
		kinds = append(kinds, stepdef.Action)
	}
	return kinds
}

func (r *Registry) lookup(name, kind string) (entry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, k := range usableKinds(kind) {
		if e, ok := r.defs[name+"/"+k]; ok {
			return e, true
		}
	}
	return entry{}, false
}

// unknownStep is the error of a node of kind whose step name has no processor
// it can use. It suggests the steps the name probably meant: those of the
// node's own kind first, then those it can also use, then any.
func (r *Registry) unknownStep(name, kind string) *UnknownStepError {
	e := &UnknownStepError{Name: name, Kind: kind}
	r.mu.RLock()
	defer r.mu.RUnlock()
	byKind := map[string][]string{}
	var all []string
	for _, d := range r.defs {
		byKind[d.def.Kind] = append(byKind[d.def.Kind], d.def.Name)
		all = append(all, d.def.Name)
		if d.def.Name == name {
			e.Kinds = append(e.Kinds, d.def.Kind)
		}
	}
	slices.Sort(e.Kinds)
	if len(e.Kinds) > 0 {
		return e
	}
	usable := usableKinds(kind)
	for i := range usable {
		var names []string
		for _, k := range usable[:i+1] {
			names = append(names, byKind[k]...)
		}
		if e.Suggestions = closest(name, names); e.Suggestions != nil {
			return e
		}
	}
	e.Suggestions = closest(name, all)
	return e
}

func implements(p stepdef.Processor, kind string) bool {
	switch kind {
	case stepdef.Source:
		_, ok := p.(stepdef.SourceProcessor)
		return ok
	case stepdef.Action:
		_, ok := p.(stepdef.ActionProcessor)
		return ok
	case stepdef.Router:
		_, ok := p.(stepdef.RouterProcessor)
		_, loops := p.(stepdef.Looper)
		return ok || loops
	case stepdef.Sink:
		_, ok := p.(stepdef.SinkProcessor)
		return ok
	}
	return false
}

// decryptParams replaces the encrypted values in the string options by their
// plain text. The errors name the option and say what to do, and never show a value.
func decryptParams(params stepdef.Params) error {
	for _, key := range slices.Sorted(maps.Keys(params)) {
		s, ok := params[key].(string)
		if !ok || !strings.Contains(s, "ENC(") {
			continue
		}
		plain, err := secret.Resolve(s, secret.Password)
		switch {
		case errors.Is(err, secret.ErrNoPassword):
			return fmt.Errorf("option %s holds an encrypted value (ENC(...)): %w", key, err)
		case err != nil:
			return fmt.Errorf("option %s: %w", key, err)
		}
		params[key] = plain
	}
	return nil
}

// ValidateActionTemplate checks a single-action declaration before its arguments
// are supplied. Dynamic options are checked for type compatibility here and
// against the complete schema after binding at each use.
func (r *Registry) ValidateActionTemplate(n *flowdef.Node, dynamic map[string]string) error {
	name, path, _ := strings.Cut(n.URI, ":")
	r.mu.RLock()
	e, ok := r.defs[name+"/"+stepdef.Action]
	r.mu.RUnlock()
	if !ok {
		return fmt.Errorf("reusable processor requires a registered action %q", name)
	}
	opts := maps.Clone(n.Options)
	if opts == nil {
		opts = map[string]any{}
	}
	if path != "" && opts["path"] == nil {
		opts["path"] = path
	}
	if err := applyConnection(e.def, n, opts); err != nil {
		return err
	}
	for key, typ := range dynamic {
		p := e.schema.props[key]
		if p == nil {
			if !e.schema.additional {
				return fmt.Errorf("unknown option %s", key)
			}
			continue
		}
		base := strings.TrimSuffix(typ, "?")
		if base != "any" && base != p.typ && !(base == "number" && p.typ == "integer") {
			return fmt.Errorf("option %s: incompatible parameter type", key)
		}
		// An admissible representative avoids treating an unbound required value as
		// absent. Real enum/minimum constraints are checked for every bound use.
		var value any
		switch p.typ {
		case "string":
			value = ""
		case "boolean":
			value = false
		default:
			value = float64(0)
			if p.minimum != nil {
				value = *p.minimum
			}
		}
		if len(p.enum) > 0 {
			value = p.enum[0]
		}
		opts[key] = value
	}
	_, err := e.schema.validateOptions(opts, false)
	return err
}
