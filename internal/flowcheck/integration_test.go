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
