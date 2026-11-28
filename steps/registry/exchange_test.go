package registry

import (
	"errors"
	"slices"
	"strings"
	"testing"

	flowdef "dif/flows/definition"
	stepdef "dif/steps/definition"
)

const exchangeSchema = `{"type": "object", "properties": {
	"exchange": {"type": "string", "enum": ["request-reply", "one-way"], "default": "request-reply"},
	"exchangePattern": {"type": "string", "enum": ["InOut", "InOnly"], "default": "InOut"}
}, "additionalProperties": false}`

func exchangeRegistry(t *testing.T) (*Registry, *stepdef.Params) {
	t.Helper()
	r := New()
	got := new(stepdef.Params)
	err := r.Register(stepdef.Definition{Name: "in", Kind: stepdef.Source, Schema: []byte(exchangeSchema),
		Exchanges: []string{stepdef.RequestReply, stepdef.OneWay},
		New:       func(_ string, p stepdef.Params) (stepdef.Processor, error) { *got = p; return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	return r, got
}

// TestExchangeOptions checks that exchange and exchangePattern mean the same:
// the registry gives a processor both, whichever was set, and refuses the two
// set to different exchanges, at option exchange, without showing a value.
func TestExchangeOptions(t *testing.T) {
	r, got := exchangeRegistry(t)
	for _, tc := range []struct {
		opts              map[string]any
		exchange, pattern string
		chosen            bool
	}{
		{nil, "request-reply", "InOut", false},
		{map[string]any{"exchange": "one-way"}, "one-way", "InOnly", true},
		{map[string]any{"exchange": "ONE-WAY"}, "one-way", "InOnly", true},
		{map[string]any{"exchangePattern": "InOnly"}, "one-way", "InOnly", true},
		{map[string]any{"exchangePattern": "inonly"}, "one-way", "InOnly", true},
		{map[string]any{"exchange": "request-reply"}, "request-reply", "InOut", true},
		{map[string]any{"exchange": "one-way", "exchangePattern": "InOnly"}, "one-way", "InOnly", true},
		{map[string]any{"exchange": "request-reply", "exchangePattern": "InOut"}, "request-reply", "InOut", true},
	} {
		n := &flowdef.Node{ID: "s", Kind: stepdef.Source, URI: "in", Options: tc.opts}
		*got = nil
		if _, err := r.Processor(n); *got == nil { // the processor is nil: only what New got counts
			t.Errorf("%v: %v", tc.opts, err)
			continue
		}
		if (*got)["exchange"] != tc.exchange || (*got)["exchangePattern"] != tc.pattern {
			t.Errorf("%v: params %v, want %s and %s", tc.opts, *got, tc.exchange, tc.pattern)
		}
		ep := r.Endpoint(n)
		if ep == nil || ep.Exchange != tc.exchange || !ep.Choice || ep.Chosen != tc.chosen || !slices.Equal(ep.Exchanges, []string{stepdef.RequestReply, stepdef.OneWay}) {
			t.Errorf("%v: endpoint %+v", tc.opts, ep)
		}
	}
	for _, opts := range []map[string]any{
		{"exchange": "one-way", "exchangePattern": "InOut"},
		{"exchange": "request-reply", "exchangePattern": "InOnly"},
	} {
		n := &flowdef.Node{ID: "s", Kind: stepdef.Source, URI: "in", Options: opts}
		err := r.Validate(n)
		var oe *OptionErrors
		if !errors.As(err, &oe) || len(oe.Problems) != 1 || oe.Problems[0].Option != "exchange" || oe.Problems[0].Kind != OptionEnum {
			t.Errorf("%v: %v, want an enum problem of option exchange", opts, err)
			continue
		}
		if strings.Contains(err.Error(), "InO") || strings.Contains(err.Error(), "-way") || strings.Contains(err.Error(), "request-") {
			t.Errorf("%v: the error shows a value: %v", opts, err)
		}
		if r.Endpoint(n) != nil {
			t.Errorf("%v: an endpoint for invalid options", opts)
		}
	}
	if info := r.Steps(); len(info) != 1 || !slices.Equal(info[0].Exchanges, []string{stepdef.RequestReply, stepdef.OneWay}) {
		t.Errorf("catalog: %+v", info)
	}
}

// TestExchangesDeclaration checks that only one-way and request-reply, once
// each, can be declared, and that a step without a declaration is unknown.
func TestExchangesDeclaration(t *testing.T) {
	r := New()
	newNil := func(string, stepdef.Params) (stepdef.Processor, error) { return nil, nil }
	for _, xs := range [][]string{{"InOnly"}, {stepdef.OneWay, stepdef.OneWay}} {
		if err := r.Register(stepdef.Definition{Name: "x", Kind: stepdef.Action, Schema: []byte(`{"type":"object"}`), Exchanges: xs, New: newNil}); err == nil {
			t.Errorf("%v registered", xs)
		}
	}
	if err := r.Register(stepdef.Definition{Name: "plain", Kind: stepdef.Action, Schema: []byte(`{"type":"object"}`), New: newNil}); err != nil {
		t.Fatal(err)
	}
	if ep := r.Endpoint(&flowdef.Node{ID: "p", Kind: stepdef.Action, URI: "plain"}); ep != nil {
		t.Errorf("undeclared step: %+v", ep)
	}
}
