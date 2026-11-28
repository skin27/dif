package impl

import (
	"context"
	"slices"
	"testing"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

// TestEverySourceDeclaresItsExchanges checks that every built-in source says
// which exchanges it supports, except the service source, whose contract
// decides, and that each declaration names a registered step.
func TestEverySourceDeclaresItsExchanges(t *testing.T) {
	registered := map[string]bool{}
	for _, s := range steps.Steps() {
		registered[s.Name+"/"+s.Kind] = true
		if s.Kind == stepdef.Source && len(s.Exchanges) == 0 && s.Name != "service" {
			t.Errorf("source %s declares no exchanges", s.Name)
		}
	}
	for key := range stepExchanges {
		if !registered[key] {
			t.Errorf("stepExchanges has %s, which is not registered", key)
		}
	}
	for _, s := range steps.Steps() {
		choice := false
		for _, o := range s.Options {
			choice = choice || o.Name == stepdef.ExchangeOption
		}
		if choice && len(s.Exchanges) != 2 {
			t.Errorf("%s (%s) has the option exchange, but supports %v", s.Name, s.Kind, s.Exchanges)
		}
	}
}

// TestExchangeOptionOfOutboundSteps checks that exchange chooses what the
// designer's exchangePattern chooses for flowlink and queue.
func TestExchangeOptionOfOutboundSteps(t *testing.T) {
	for _, tc := range []struct {
		uri   string
		opts  map[string]any
		inOut bool
	}{
		{"flowlink", map[string]any{"targetFlowId": "x"}, true},
		{"flowlink", map[string]any{"targetFlowId": "x", "exchange": "one-way"}, false},
		{"flowlink", map[string]any{"targetFlowId": "x", "exchangePattern": "InOnly"}, false},
		{"queue:q", nil, false},
		{"queue:q", map[string]any{"exchange": "request-reply"}, true},
		{"queue:q", map[string]any{"exchangePattern": "InOut"}, true},
	} {
		a, ok := mustProcessor(t, stepdef.Action, tc.uri, tc.opts).(flowLinkAction)
		if !ok || a.inOut != tc.inOut {
			t.Errorf("%s %v: %+v, want inOut %v", tc.uri, tc.opts, a, tc.inOut)
		}
	}
	wantInvalid(t, stepdef.Action, "queue:q", map[string]any{"delivery": "enqueue", "exchange": "request-reply"}, "does not support exchange request-reply")
	wantInvalid(t, stepdef.Action, "flowlink", map[string]any{"targetFlowId": "x", "exchange": "one-way", "exchangePattern": "InOut"}, "option exchange contradicts option exchangePattern")
	if e := steps.Effect(node(stepdef.Action, "flowlink", map[string]any{"targetFlowId": "x", "exchange": "one-way"})); e == nil || !e.KeepBody {
		t.Errorf("one-way flowlink effect = %+v, want the message kept", e)
	}
}

// TestOneWayFlowLinkSource checks a flowlink source with exchange one-way: a
// sender that waits gets its own message back as soon as the flow has taken
// it, and the flow goes on without it; its outcome reaches nobody.
func TestOneWayFlowLinkSource(t *testing.T) {
	id := t.Name()
	src := mustProcessor(t, stepdef.Source, "flowlink", map[string]any{"flowId": id, "exchange": "one-way"}).(stepdef.SourceProcessor)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	release, finished := make(chan struct{}), make(chan message.Message, 1)
	go func() {
		defer close(done)
		src.Run(ctx, func(m message.Message, reply func(message.Message, error)) error {
			if reply != nil {
				t.Error("a one-way source passed a reply function to the flow")
			}
			go func() { // the flow, still working after the sender has its reply
				<-release
				m[message.Body] = "processed"
				finished <- m
			}()
			return nil
		})
	}()
	start := time.Now()
	out, err := link(t, map[string]any{"targetFlowId": id, "exchange": "request-reply", "requestTimeout": 5000}).Process(context.Background(), message.New("order"))
	if err != nil || out[message.Body] != "order" {
		t.Fatalf("out = %v, err = %v; want the message back at once", out, err)
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("the sender waited %v", time.Since(start))
	}
	close(release)
	select {
	case m := <-finished:
		if m[message.Body] != "processed" {
			t.Errorf("flow ended with %v", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the flow did not go on")
	}
	if !slices.Equal(steps.Endpoint(node(stepdef.Source, "flowlink", map[string]any{"flowId": id, "exchange": "one-way"})).Exchanges, requestReplyFirst) {
		t.Error("flowlink source endpoint")
	}
}

func node(kind, uri string, options map[string]any) *flowdef.Node {
	return &flowdef.Node{ID: "n", Kind: kind, URI: uri, Options: options}
}
