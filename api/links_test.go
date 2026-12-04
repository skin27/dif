package api

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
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

// directorySources returns the flow files of a directory as one program.
func directorySources(t *testing.T, dir string) []ProgramSource {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("%s: %v (%d files)", dir, err, len(paths))
	}
	var sources []ProgramSource
	for _, path := range paths {
		sources = append(sources, ProgramSource{Name: path, Path: path, Discovered: true})
	}
	return sources
}

// A step that writes to a queue or topic links its flow to the flows that
// read from it. The link says the kind of the channel, never its name.
func TestProgramChannelLinks(t *testing.T) {
	for _, tc := range []struct {
		dir  string
		want []FlowLinkInfo
	}{
		{"../testdata/examples/channels", []FlowLinkInfo{
			{From: "queue-producer", Step: "send", To: "queue-worker-a", Kind: "queue"},
			{From: "queue-producer", Step: "send", To: "queue-worker-b", Kind: "queue"},
			{From: "tap-producer", Step: "audit", To: "tap-consumer", Kind: "queue"},
			{From: "topic-producer", Step: "publish", To: "topic-audit", Kind: "topic"},
			{From: "topic-producer", Step: "publish", To: "topic-notifications", Kind: "topic"},
		}},
		{"../testdata/examples/request-reply", []FlowLinkInfo{
			{From: "results", Step: "step0", To: "unmatched", Kind: "queue"},
			{From: "submit", Step: "step2", To: "worker", Kind: "request"},
			{From: "submit", Step: "step2", To: "results", Kind: "reply"},
		}},
	} {
		p, err := PrepareProgram(context.Background(), directorySources(t, tc.dir), ProgramLimits{})
		if err != nil {
			t.Fatal(err)
		}
		if got := p.Info().Links; !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: links\n%+v, want\n%+v", tc.dir, got, tc.want)
		}
	}

	info := inspectText(t, "channels.dil", `flow orders {
  message as in
    -> queue:CHANNEL-ORDERS(delivery: "enqueue") as send
    -> queue:CHANNEL-NOBODY(delivery: "enqueue") as lost
    -> topic:CHANNEL-NEWS as publish

  on error as failed { deadletter(deadLetterQueue: "CHANNEL-DEAD") as park }
}

flow worker {
  queue:CHANNEL-ORDERS as in
    -> queue:CHANNEL-ORDERS(delivery: "enqueue") as again
}

flow reader {
  topic:CHANNEL-NEWS as in
    -> passthrough as out
}

flow repair {
  queue:CHANNEL-DEAD as in
    -> passthrough as out
}
`)
	want := []FlowLinkInfo{
		{From: "orders", Step: "send", To: "worker", Kind: "queue"},
		{From: "orders", Step: "publish", To: "reader", Kind: "topic"},
		{From: "orders", Step: "park", To: "repair", Kind: "deadletter"},
		{From: "worker", Step: "again", To: "worker", Kind: "queue"},
	}
	if !reflect.DeepEqual(info.Links, want) {
		t.Fatalf("links\n%+v, want\n%+v", info.Links, want)
	}
	data, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "CHANNEL-") {
		t.Fatalf("the description names a channel: %s", data)
	}
}

func TestMissingFlowLinks(t *testing.T) {
	p, err := PrepareProgram(context.Background(), []ProgramSource{{Name: "missing.dil", Data: []byte(`flow caller {
  message as in
    -> flowlink(targetFlowId: "later") as first
    -> flowlink(targetFlowId: "installed") as second
    -> flowlink(targetFlowId: "callee") as third
    -> flowlink(targetFlowId: "later") as again
    -> flowlink(targetFlowId: "another") as fourth
    -> passthrough as out
}

flow callee {
  flowlink as in
    -> passthrough as done
}
`)}}, ProgramLimits{})
	if err != nil {
		t.Fatal(err)
	}
	existing := map[string]bool{"installed": true}
	missing := p.MissingFlowLinks(existing)
	if want := []string{"another", "later"}; !reflect.DeepEqual(missing, want) {
		t.Fatalf("missing = %v, want %v", missing, want)
	}
	if err := p.CheckFlowLinks(existing); err == nil || !strings.Contains(err.Error(), "missing flowlink target") {
		t.Fatalf("check without the missing targets: %v", err)
	}
	for _, target := range missing {
		existing[target] = true
	}
	if err := p.CheckFlowLinks(existing); err != nil {
		t.Fatalf("check with the missing targets seeded: %v", err)
	}
	// A target the host has without a compatible source is not missing:
	// CheckFlowLinks refuses it for that reason.
	if missing := p.MissingFlowLinks(map[string]bool{"installed": false, "later": true, "another": true}); len(missing) != 0 {
		t.Fatalf("incompatible target reported missing: %v", missing)
	}
}
