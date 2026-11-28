package flowcheck

import (
	"testing"

	flowdef "dif/flows/definition"
)

func TestCheckHandlersIntegrationOverride(t *testing.T) {
	src := &flowdef.Node{ID: "in", Kind: flowdef.Source, URI: "message"}
	sink := &flowdef.Node{ID: "done", Kind: flowdef.Sink, URI: "log"}
	src.Next = []*flowdef.Node{sink}

	// Flow handler overrides integration handler with the same pattern:
	// no handler-shadowed warning, and integration errorUri matching no step
	// in this flow does not emit handler-matches-nothing.
	f := &flowdef.Flow{
		ID:          "intake",
		Integration: "orders",
		Source:      src,
		Handlers: []*flowdef.ErrorHandler{
			{ID: "flow-net", Patterns: map[string]string{"errorClass": "*net.OpError"}, FromIntegration: false},
			{ID: "int-net", Patterns: map[string]string{"errorClass": "*net.OpError"}, FromIntegration: true},
			{ID: "int-http", Patterns: map[string]string{"errorUri": "https"}, FromIntegration: true},
		},
	}
	if ds := Check(f, nil); len(ds) != 0 {
		t.Fatalf("unexpected diagnostics for integration override: %+v", ds)
	}

	// Duplicate handlers BOTH from the integration still warn handler-shadowed.
	fDupInt := &flowdef.Flow{
		ID:          "intake",
		Integration: "orders",
		Source:      src,
		Handlers: []*flowdef.ErrorHandler{
			{ID: "int-a", Patterns: map[string]string{"errorClass": "*net.OpError"}, FromIntegration: true},
			{ID: "int-b", Patterns: map[string]string{"errorClass": "*net.OpError"}, FromIntegration: true},
		},
	}
	ds := Check(fDupInt, nil)
	if len(ds) != 1 || ds[0].Code != CodeHandlerShadowed || ds[0].Step != "int-b" {
		t.Fatalf("expected handler-shadowed on duplicate integration handlers, got %+v", ds)
	}
}

// An errorStep that names a block takes the failures of the steps of the
// block, so it is not reported as matching no step.
func TestCheckHandlersKnowBlocks(t *testing.T) {
	src := &flowdef.Node{ID: "in", Kind: flowdef.Source, URI: "message"}
	first := &flowdef.Node{ID: "intake/check", Kind: flowdef.Action, URI: "log", Block: "intake"}
	last := &flowdef.Node{ID: "intake/shape", Kind: flowdef.Action, URI: "log", Block: "intake"}
	sink := &flowdef.Node{ID: "done", Kind: flowdef.Sink, URI: "log"}
	src.Next, first.Next, last.Next = []*flowdef.Node{first}, []*flowdef.Node{last}, []*flowdef.Node{sink}

	f := &flowdef.Flow{ID: "orders", Source: src, Handlers: []*flowdef.ErrorHandler{
		{ID: "block", Patterns: map[string]string{"errorStep": "intake"}},
		{ID: "inner", Patterns: map[string]string{"errorStep": "intake/shape"}},
	}}
	if ds := Check(f, nil); len(ds) != 0 {
		t.Fatalf("diagnostics = %+v, want none: both handlers take a step", ds)
	}

	f.Handlers = []*flowdef.ErrorHandler{{ID: "other", Patterns: map[string]string{"errorStep": "outtake"}}}
	if ds := Check(f, nil); len(ds) != 1 || ds[0].Code != CodeHandlerMatchesNone || ds[0].Step != "other" {
		t.Fatalf("diagnostics = %+v, want handler-matches-nothing for a block that is not there", ds)
	}
}
