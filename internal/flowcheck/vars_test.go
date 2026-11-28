package flowcheck

import (
	"strings"
	"testing"

	flowdef "dif/flows/definition"
	stepdef "dif/steps/definition"
)

func TestFlowcheckVarNotSetAndSuggestions(t *testing.T) {
	// Source with nil effect (like queue/source) still starts with VarsClosed=true.
	src := &flowdef.Node{ID: "in", Kind: flowdef.Source, URI: "queue:orders"}
	set := &flowdef.Node{ID: "save", Kind: flowdef.Action, URI: "setvar"}
	okStep := &flowdef.Node{ID: "good", Kind: flowdef.Action, URI: "setbody"}
	typoStep := &flowdef.Node{ID: "typo", Kind: flowdef.Action, URI: "https://crm.example"}
	src.Next = []*flowdef.Node{set}
	set.Next = []*flowdef.Node{okStep}
	okStep.Next = []*flowdef.Node{typoStep}

	f := &flowdef.Flow{ID: "orders", Source: src}
	effects := map[*flowdef.Node]*Effect{
		set:      {KeepBody: true, Headers: stepdef.HeadersKeep, SetsVars: []string{"customerId"}},
		okStep:   {Headers: stepdef.HeadersKeep, ReadsVars: [][]string{{"CUSTOMERID"}}}, // case-insensitive match
		typoStep: {Headers: stepdef.HeadersKeep, ReadsVars: [][]string{{"customrId"}}},
	}

	ds := Check(f, func(n *flowdef.Node) *Effect { return effects[n] })
	if len(ds) != 1 {
		t.Fatalf("diagnostics = %v, want 1 var-not-set", ds)
	}
	d := ds[0]
	if d.Code != CodeVarNotSet || d.Severity != Warning || d.Step != "typo" {
		t.Fatalf("unexpected diagnostic: %+v", d)
	}
	if !strings.Contains(d.Message, `"customrId"`) || d.Hint != "did you mean customerId?" {
		t.Fatalf("diagnostic message=%q hint=%q", d.Message, d.Hint)
	}
}

func TestFlowcheckVarsSurviveExistingStepsAndRemoveVar(t *testing.T) {
	src := &flowdef.Node{ID: "in", Kind: flowdef.Source, URI: "rest:orders"}
	set := &flowdef.Node{ID: "save", Kind: flowdef.Action, URI: "setvar"}
	mid := &flowdef.Node{ID: "mid", Kind: flowdef.Action, URI: "setbody"}
	rm := &flowdef.Node{ID: "rm", Kind: flowdef.Action, URI: "removevar"}
	use := &flowdef.Node{ID: "use", Kind: flowdef.Action, URI: "setheader"}
	src.Next = []*flowdef.Node{set}
	set.Next = []*flowdef.Node{mid}
	mid.Next = []*flowdef.Node{rm}
	rm.Next = []*flowdef.Node{use}

	f := &flowdef.Flow{ID: "f", Source: src}
	effects := map[*flowdef.Node]*Effect{
		src: {Headers: stepdef.HeadersAdd},
		set: {KeepBody: true, Headers: stepdef.HeadersKeep, SetsVars: []string{"orderId"}},
		// mid has zero Vars field (default VarsKeep) and must preserve orderId!
		mid: {Headers: stepdef.HeadersKeep},
		// removevar uses VarsRemove, downgrading existing vars to Maybe (no false positive).
		rm:  {KeepBody: true, Headers: stepdef.HeadersKeep, Vars: stepdef.VarsRemove},
		use: {KeepBody: true, Headers: stepdef.HeadersKeep, ReadsVars: [][]string{{"orderId"}}},
	}

	if ds := Check(f, func(n *flowdef.Node) *Effect { return effects[n] }); len(ds) != 0 {
		t.Fatalf("expected zero diagnostics, got %v", ds)
	}
}
