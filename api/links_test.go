package api

import (
	"context"
	"reflect"
	"testing"
)

// handlerSteps returns the step of every error handler of the flow, by id.
func handlerSteps(f *FlowInfo) map[string]string {
	steps := map[string]string{}
	for _, h := range f.ErrorHandlers {
		steps[h.ID] = h.Step
	}
	if f.Error != nil {
		steps[f.Error.ID] = f.Error.Step
	}
	return steps
}

func inspectText(t *testing.T, name, src string) *ProgramInfo {
	t.Helper()
	p, err := PrepareProgram(context.Background(), []ProgramSource{{Name: name, Data: []byte(src)}}, ProgramLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.CheckFlowLinks(nil); err != nil {
		t.Fatal(err)
	}
	return p.Info()
}

// A handler names its step only when errorStep is exactly one step of the
// tree from the source: a pattern, an id of no step and a step of an error
// route belong to the whole flow.
func TestErrorInfoStep(t *testing.T) {
	info := inspectText(t, "handlers.dil", `flow orders {
  message as in
    -> passthrough as work
    -> passthrough as out

  on error(errorStep: "wor*") as pattern { passthrough as p }
  on error(errorStep: "nowhere") as unknown { passthrough as u }
  on error(errorStep: "p") as route { passthrough as r }
  on error(errorStep: "work") as exact { passthrough as e }
  on error as fallback
}
`)
	want := map[string]string{"pattern": "", "unknown": "", "route": "", "exact": "work", "fallback": ""}
	if got := handlerSteps(info.Flows[0].Flow); !reflect.DeepEqual(got, want) {
		t.Fatalf("steps of the handlers: %v, want %v", got, want)
	}
}

func TestErrorInfoStepOfCatch(t *testing.T) {
	info, err := InspectProgram("../testdata/examples/orders-catch.dil")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"catch-1": "charge", "fallback": ""}
	if got := handlerSteps(info.Flows[0].Flow); !reflect.DeepEqual(got, want) {
		t.Fatalf("steps of the handlers: %v, want %v", got, want)
	}
}

// The catch of a block names the block: the call, not one of its steps.
func TestErrorInfoStepOfBlock(t *testing.T) {
	info, err := InspectProgram("testdata/blocks/orders.dil")
	if err != nil {
		t.Fatal(err)
	}
	f := info.Flows[0].Flow
	if got := handlerSteps(f); !reflect.DeepEqual(got, map[string]string{"catch-1": "intake"}) {
		t.Fatalf("steps of the handlers: %v", got)
	}
	for _, s := range f.Steps {
		if s.ID == "intake" {
			t.Fatal("the block is a step of its own")
		}
	}
}

func TestProgramLinks(t *testing.T) {
	info := inspectText(t, "links.dil", `flow caller {
  message as in
    -> flowlink(targetFlowId: "callee") as call
    -> passthrough as out
}

flow callee {
  flowlink as in
    -> passthrough as done
}

flow watcher {
  event:exchange.failed(flowId: "callee") as failed
    -> passthrough as seen
}

flow elsewhere {
  event:exchange.failed(flowId: "not-of-this-program") as failed
    -> passthrough as seen
}

flow everything {
  event:exchange.failed as failed
    -> passthrough as seen
}
`)
	want := []FlowLinkInfo{
		{From: "caller", Step: "call", To: "callee", Kind: "flowlink"},
		{From: "callee", To: "watcher", Kind: "event"},
	}
	if !reflect.DeepEqual(info.Links, want) {
		t.Fatalf("links: %+v, want %+v", info.Links, want)
	}
}

func TestProgramServiceLinks(t *testing.T) {
	p, err := preparePath("testdata/dil/orders.dil")
	if err != nil {
		t.Fatal(err)
	}
	info := p.Info()
	want := []FlowLinkInfo{
		{From: "submit-order", Step: "place-order", To: "place-order-provider", Kind: "service", Service: "PlaceOrder"},
		{From: "submit-out-of-stock", Step: "place-order", To: "place-order-provider", Kind: "service", Service: "PlaceOrder"},
		{From: "place-order-provider", Step: "send-audit", To: "record-audit-provider", Kind: "service", Service: "RecordAudit"},
	}
	if !reflect.DeepEqual(info.Links, want) {
		t.Fatalf("links: %+v, want %+v", info.Links, want)
	}
	// Info returns a copy: a caller that changes it does not change the next.
	info.Links[0].To = "changed"
	if again := p.Info(); again.Links[0].To != "place-order-provider" {
		t.Fatalf("links: %+v", again.Links)
	}
}
