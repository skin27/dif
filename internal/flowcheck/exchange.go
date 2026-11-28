package flowcheck

import (
	"fmt"

	flowdef "dif/flows/definition"
	stepdef "dif/steps/definition"
)

// The exchange belongs to the endpoint: a source that has a choice says
// whether its sender waits for the reply (option exchange), and nothing in the
// middle of the flow should change that.

// sourceEndpoint is the exchange of the flow's source; nil if it is unknown.
func (c *checker) sourceEndpoint() *stepdef.Endpoint {
	if c.endpoint == nil {
		return nil
	}
	return c.endpoint(c.flow.Source)
}

// OneWay reports whether the exchange of endpoint ep is one-way: it supports
// nothing else, or its options choose it.
func OneWay(ep *stepdef.Endpoint) bool {
	return ep.Only(stepdef.OneWay) || (ep != nil && ep.Choice && ep.Exchange == stepdef.OneWay)
}

// checkExchange reports the steps that set the exchange in the middle of the
// flow (exchange-step), and the return steps of a flow whose source is
// one-way, whose reply nobody receives (reply-unused).
func (c *checker) checkExchange() {
	ep := c.sourceEndpoint()
	src := c.flow.Source
	for _, n := range c.nodes {
		e := c.effect(n)
		if e == nil || n == src {
			continue
		}
		if e.Exchange != "" {
			c.diags = append(c.diags, Diagnostic{Flow: c.flow.ID, Step: n.ID, Severity: Info, Code: CodeExchangeStep,
				Message: "the exchange is set in the middle of the flow", Hint: c.exchangeHint(n, e.Exchange, ep)})
		}
		if e.Returns && OneWay(ep) {
			msg := fmt.Sprintf("the %s source is one-way, so nothing receives this reply", stepName(src))
			hint := fmt.Sprintf("remove this step: nobody waits for the reply of a %s source", stepName(src))
			if !ep.Only(stepdef.OneWay) {
				msg = fmt.Sprintf("source %s is set to one-way, so nothing receives this reply", src.ID)
				hint = fmt.Sprintf(`remove this step, or set exchange: "request-reply" on source %s so that its sender waits for the reply`, src.ID)
			}
			c.diags = append(c.diags, Diagnostic{Flow: c.flow.ID, Step: n.ID, Severity: Warning, Code: CodeReplyUnused, Message: msg, Hint: hint})
		}
	}
}

// exchangeHint says what to do instead of step n, which sets exchange x in
// the middle of a flow whose source has endpoint ep.
func (c *checker) exchangeHint(n *flowdef.Node, x string, ep *stepdef.Endpoint) string {
	src := c.flow.Source
	oneWay := x == stepdef.OneWay
	switch {
	case ep.Only(stepdef.OneWay):
		return fmt.Sprintf("a %s source is always one-way; remove this step", stepName(src))
	case ep.Only(stepdef.RequestReply):
		if oneWay {
			return fmt.Sprintf("a %s source always waits for the flow; to reply early, use return(detach: true) here", stepName(src))
		}
		return fmt.Sprintf("a %s source is always request-reply; remove this step", stepName(src))
	case OneWay(ep):
		return fmt.Sprintf("source %s is set to one-way, so its sender has its reply already; remove this step", src.ID)
	case ep != nil && ep.Choice:
		switch {
		case !oneWay:
			return fmt.Sprintf("request-reply is the default of source %s; remove this step", src.ID)
		case len(src.Next) == 1 && src.Next[0] == n && len(src.After) == 0:
			return fmt.Sprintf(`set exchange: "one-way" on source %s and remove this step`, src.ID)
		}
		return fmt.Sprintf(`reply here with return(detach: true), or set exchange: "one-way" on source %s if its sender need not wait for the steps before this one`, src.ID)
	case ep != nil:
		if oneWay {
			return "reply here with return(detach: true)"
		}
		return fmt.Sprintf("the sender to a %s source decides whether it waits for the reply; remove this step", stepName(src))
	case oneWay:
		return `reply here with return(detach: true), or set exchange: "one-way" on the source if it has the choice`
	}
	return "request-reply is the default; remove this step"
}
