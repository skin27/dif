package flowcheck

import (
	"strings"
	"testing"

	flowdef "dif/flows/definition"
	stepdef "dif/steps/definition"
)

var (
	setOneWay       = &Effect{KeepBody: true, Headers: stepdef.HeadersKeep, Reply: true, Exchange: stepdef.OneWay}
	setRequestReply = &Effect{KeepBody: true, Headers: stepdef.HeadersKeep, Exchange: stepdef.RequestReply}
	returns         = &Effect{KeepBody: true, Headers: stepdef.HeadersKeep, Reply: true, Returns: true}

	timerEndpoint   = &stepdef.Endpoint{Exchanges: []string{stepdef.OneWay}, Exchange: stepdef.OneWay}
	restEndpoint    = &stepdef.Endpoint{Exchanges: []string{stepdef.RequestReply, stepdef.OneWay}, Exchange: stepdef.RequestReply, Choice: true}
	restOneWay      = &stepdef.Endpoint{Exchanges: []string{stepdef.RequestReply, stepdef.OneWay}, Exchange: stepdef.OneWay, Choice: true, Chosen: true}
	queueEndpoint   = &stepdef.Endpoint{Exchanges: []string{stepdef.RequestReply, stepdef.OneWay}, Exchange: stepdef.RequestReply}
	as2Endpoint     = &stepdef.Endpoint{Exchanges: []string{stepdef.RequestReply}, Exchange: stepdef.RequestReply}
	unknownEndpoint *stepdef.Endpoint
)

// checkExchanges checks the flow of g, whose source has endpoint ep, and
// returns its exchange diagnostics.
func (g *graph) checkExchanges(ep *stepdef.Endpoint) []Diagnostic {
	f := &flowdef.Flow{ID: "f", Source: g.nodes["in"]}
	var out []Diagnostic
	for _, d := range CheckSteps(f, Steps{
		Effect: func(n *flowdef.Node) *Effect { return g.effects[n.ID] },
		Endpoint: func(n *flowdef.Node) *stepdef.Endpoint {
			if n == f.Source {
				return ep
			}
			return nil
		},
	}) {
		if d.Code == CodeExchangeStep || d.Code == CodeReplyUnused {
			out = append(out, d)
		}
	}
	return out
}

// TestExchangeStep checks that setoneway and setrequestreply are reported as
// info, with a hint that depends on the source.
func TestExchangeStep(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source string
		ep     *stepdef.Endpoint
		first  bool // the step comes right after the source
		set    *Effect
		hint   string
	}{
		{"timer", "timer:tick", timerEndpoint, true, setOneWay, "a timer source is always one-way; remove this step"},
		{"timer, request-reply", "timer:tick", timerEndpoint, false, setRequestReply, "a timer source is always one-way; remove this step"},
		{"rest, first", "rest", restEndpoint, true, setOneWay, `set exchange: "one-way" on source in and remove this step`},
		{"rest, later", "rest", restEndpoint, false, setOneWay, "reply here with return(detach: true), or set exchange"},
		{"rest, request-reply", "rest", restEndpoint, false, setRequestReply, "request-reply is the default of source in; remove this step"},
		{"rest set one-way", "rest", restOneWay, true, setOneWay, "source in is set to one-way"},
		{"queue", "queue:q", queueEndpoint, true, setOneWay, "reply here with return(detach: true)"},
		{"queue, request-reply", "queue:q", queueEndpoint, true, setRequestReply, "the sender to a queue source decides"},
		{"as2", "as2", as2Endpoint, true, setOneWay, "use return(detach: true)"},
		{"unknown", "custom", unknownEndpoint, true, setOneWay, `set exchange: "one-way" on the source if it has the choice`},
		{"unknown, request-reply", "custom", unknownEndpoint, true, setRequestReply, "request-reply is the default; remove this step"},
	} {
		g := newGraph()
		g.step("in", tc.source, closedSource)
		g.step("x", "setoneway", tc.set)
		g.step("log", "log", keep)
		if tc.first {
			g.chain("in", "x", "log")
		} else {
			g.chain("in", "log", "x")
		}
		ds := g.checkExchanges(tc.ep)
		if len(ds) != 1 {
			t.Errorf("%s: %v, want one exchange-step", tc.name, ds)
			continue
		}
		d := ds[0]
		if d.Code != CodeExchangeStep || d.Severity != Info || d.Step != "x" || d.Message != "the exchange is set in the middle of the flow" || !strings.Contains(d.Hint, tc.hint) {
			t.Errorf("%s: %+v, want hint %q", tc.name, d, tc.hint)
		}
	}
}

// TestReplyUnused checks reply-unused: a return in a flow whose source is
// always one-way or set to one-way, and nothing where a sender may wait.
func TestReplyUnused(t *testing.T) {
	for _, tc := range []struct {
		name    string
		source  string
		ep      *stepdef.Endpoint
		message string // "": no diagnostic
	}{
		{"timer", "timer:nightly", timerEndpoint, "the timer source is one-way, so nothing receives this reply"},
		{"rest set one-way", "rest", restOneWay, "source in is set to one-way, so nothing receives this reply"},
		{"rest", "rest", restEndpoint, ""},
		{"queue, the sender's choice", "queue:q", queueEndpoint, ""},
		{"message, sent by hand", "message", queueEndpoint, ""},
		{"as2", "as2", as2Endpoint, ""},
		{"unknown source", "custom", unknownEndpoint, ""},
	} {
		g := newGraph()
		g.step("in", tc.source, closedSource)
		g.step("ret", "return", returns)
		g.chain("in", "ret")
		ds := g.checkExchanges(tc.ep)
		if tc.message == "" {
			if len(ds) != 0 {
				t.Errorf("%s: %v, want none", tc.name, ds)
			}
			continue
		}
		if len(ds) != 1 || ds[0].Code != CodeReplyUnused || ds[0].Severity != Warning || ds[0].Step != "ret" || ds[0].Message != tc.message || ds[0].Hint == "" {
			t.Errorf("%s: %+v, want reply-unused %q", tc.name, ds, tc.message)
		}
	}
}

// TestReplyUnusedOnErrorRoute checks that a return on an error route of a
// one-way flow is reported too, and that a router's Reply is not a return.
func TestReplyUnusedOnErrorRoute(t *testing.T) {
	g := newGraph()
	g.step("in", "timer:tick", closedSource)
	g.step("route", "content", &Effect{KeepBody: true, Headers: stepdef.HeadersKeep, Reply: true})
	g.step("a", "log", keep)
	g.step("err", "failedexchange", nil)
	g.step("ret", "return", returns)
	g.chain("in", "route", "a")
	g.chain("err", "ret")
	f := &flowdef.Flow{ID: "f", Source: g.nodes["in"], Error: &flowdef.ErrorHandler{ID: "err", Route: g.nodes["ret"]}}
	ds := CheckSteps(f, Steps{
		Effect:   func(n *flowdef.Node) *Effect { return g.effects[n.ID] },
		Endpoint: func(n *flowdef.Node) *stepdef.Endpoint { return timerEndpoint },
	})
	if got := show(ds); got != "warning reply-unused ret" {
		t.Errorf("got %q", got)
	}
	// Without an Endpoint function nothing is known about the exchange.
	if got := show(Check(f, func(n *flowdef.Node) *Effect { return g.effects[n.ID] })); got != "" {
		t.Errorf("without endpoints: %q", got)
	}
}
