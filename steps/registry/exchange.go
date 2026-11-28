package registry

import (
	flowdef "dif/flows/definition"
	stepdef "dif/steps/definition"
)

// patternOption is the older spelling of the exchange of a step:
// exchangePattern, InOnly or InOut.
const patternOption = "exchangePattern"

// reconcileExchange makes the two spellings of the exchange of a step whose
// schema has both agree in its validated params: exchange (one-way or
// request-reply) and exchangePattern (InOnly or InOut). The one the options
// set wins over the default of the other; both set to different exchanges is
// a problem of option exchange. opts are the options as written.
func (s *schema) reconcileExchange(opts map[string]any, params stepdef.Params) *OptionProblem {
	if s.props[stepdef.ExchangeOption] == nil || s.props[patternOption] == nil {
		return nil
	}
	exchange, _ := params[stepdef.ExchangeOption].(string)
	pattern, _ := params[patternOption].(string)
	_, exchangeSet := opts[stepdef.ExchangeOption]
	_, patternSet := opts[patternOption]
	exchangeSet = exchangeSet && exchange != ""
	switch {
	case exchangeSet && patternSet && stepdef.ExchangeOf(pattern) != exchange:
		return &OptionProblem{Option: stepdef.ExchangeOption, Kind: OptionEnum,
			Message: "option exchange contradicts option exchangePattern; set only one of them"}
	case exchangeSet:
		params[patternOption] = stepdef.PatternOf(exchange)
	case pattern != "":
		params[stepdef.ExchangeOption] = stepdef.ExchangeOf(pattern)
	}
	return nil
}

// Endpoint returns what is known about the exchange of the step of node n: the
// exchanges its definition declares and the one its options choose. It returns
// nil when the step declares none, is not registered or its options are not
// valid. It constructs no processor.
func (r *Registry) Endpoint(n *flowdef.Node) *stepdef.Endpoint {
	e, params, err := r.parametersWithValues(n, false)
	if err != nil || len(e.def.Exchanges) == 0 {
		return nil
	}
	ep := &stepdef.Endpoint{
		Exchanges: append([]string(nil), e.def.Exchanges...),
		Exchange:  e.def.Exchanges[0],
		Choice:    e.schema.props[stepdef.ExchangeOption] != nil,
	}
	if v, _ := params[stepdef.ExchangeOption].(string); v != "" && ep.Choice {
		ep.Exchange = v
	}
	for _, o := range []string{stepdef.ExchangeOption, patternOption} {
		if v, set := n.Options[o]; set && v != nil {
			ep.Chosen = true
		}
	}
	return ep
}
