package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

type linkTestAction func(context.Context, message.Message) (message.Message, error)

func (f linkTestAction) Process(ctx context.Context, m message.Message) (message.Message, error) {
	return f(ctx, m)
}

type linkTestSink func(context.Context, message.Message) error

func (f linkTestSink) Consume(ctx context.Context, m message.Message) error {
	return f(ctx, m)
}

func requireJSONPrefix(ctx context.Context, m message.Message) error {
	s, _ := m[message.Body].(string)
	if !strings.HasPrefix(s, "{") {
		return &flowdef.ContractError{Kind: "link", Reason: "expected json object"}
	}
	return nil
}

type parallelChoiceRouter struct {
	routes []stepdef.Route
	policy stepdef.ParallelPolicy
}

func (r parallelChoiceRouter) Route(ctx context.Context, m message.Message) ([]stepdef.Route, error) {
	out := make([]stepdef.Route, len(r.routes))
	for i, rt := range r.routes {
		rt.Message = m.Copy()
		out[i] = rt
	}
	return out, nil
}
func (r parallelChoiceRouter) ParallelPolicy() stepdef.ParallelPolicy { return r.policy }

func TestLinkValidatorActionAndErrorHandler(t *testing.T) {
	var seen []string
	sink := &flowdef.Node{
		ID: "sink", Kind: flowdef.Sink, URI: "sink",
		Processor: linkTestSink(func(ctx context.Context, m message.Message) error {
			seen = append(seen, "sink")
			return nil
		}),
	}
	act := &flowdef.Node{
		ID: "act", Kind: flowdef.Action, URI: "act",
		Next:           []*flowdef.Node{sink},
		LinkValidators: []func(context.Context, message.Message) error{requireJSONPrefix},
		Processor: linkTestAction(func(ctx context.Context, m message.Message) (message.Message, error) {
			seen = append(seen, "act")
			return m, nil
		}),
	}
	src := &flowdef.Node{ID: "src", Kind: flowdef.Source, URI: "src", Next: []*flowdef.Node{act}}
	f := &flowdef.Flow{ID: "f", Source: src}

	// Valid message passes through.
	if _, err := Run(context.Background(), f, message.New(`{"ok":true}`)); err != nil {
		t.Fatalf("valid message failed: %v", err)
	}
	if strings.Join(seen, ",") != "act,sink" {
		t.Fatalf("seen = %v, want [act sink]", seen)
	}

	// Invalid message fails with *flowdef.ContractError{Kind: "link"} before reaching sink.
	seen = nil
	_, err := Run(context.Background(), f, message.New("not-json"))
	var ce *flowdef.ContractError
	if !errors.As(err, &ce) || ce.Kind != "link" {
		t.Fatalf("expected link ContractError, got %T (%v)", err, err)
	}
	if strings.Join(seen, ",") != "act" {
		t.Fatalf("sink should not have run; seen = %v", seen)
	}

	// Matched by ContractError error handler.
	var errClass, errStep string
	errRoute := &flowdef.Node{
		ID: "recover", Kind: flowdef.Sink, URI: "recover",
		Processor: linkTestSink(func(ctx context.Context, m message.Message) error {
			errClass, _ = m[ErrorClass].(string)
			errStep, _ = m[ErrorStep].(string)
			m[message.Body] = "recovered"
			return nil
		}),
	}
	f.Handlers = []*flowdef.ErrorHandler{{
		ID: "catch-contract",
		Match: func(fl flowdef.Failure) bool {
			return strings.HasSuffix(fl.Class, "ContractError")
		},
		Route: errRoute,
	}}
	res, err := Run(context.Background(), f, message.New("not-json"))
	if err != nil {
		t.Fatalf("handled failure returned err: %v", err)
	}
	if res.Message[message.Body] != "recovered" || errClass != "*definition.ContractError" || errStep != "act" {
		t.Fatalf("recovery = body:%v class:%q step:%q", res.Message[message.Body], errClass, errStep)
	}
}

func TestLinkValidatorOnSourceAndRouters(t *testing.T) {
	// Source link validator.
	sink := &flowdef.Node{
		ID: "sink", Kind: flowdef.Sink, URI: "sink",
		Processor: linkTestSink(func(ctx context.Context, m message.Message) error { return nil }),
	}
	src := &flowdef.Node{
		ID: "src", Kind: flowdef.Source, URI: "src",
		Next:           []*flowdef.Node{sink},
		LinkValidators: []func(context.Context, message.Message) error{requireJSONPrefix},
	}
	if _, err := Run(context.Background(), &flowdef.Flow{ID: "f", Source: src}, message.New("bad")); err == nil {
		t.Fatal("expected source link validation failure")
	}

	// Router with detached route failing link validation does not fail main route.
	mainRan := false
	mainSink := &flowdef.Node{
		ID: "main", Kind: flowdef.Sink, URI: "sink",
		Processor: linkTestSink(func(ctx context.Context, m message.Message) error {
			mainRan = true
			return nil
		}),
	}
	tapRan := false
	tapSink := &flowdef.Node{
		ID: "tap", Kind: flowdef.Sink, URI: "sink",
		Processor: linkTestSink(func(ctx context.Context, m message.Message) error {
			tapRan = true
			return nil
		}),
	}
	router := &flowdef.Node{
		ID: "r", Kind: flowdef.Router, URI: "wiretap",
		Next:           []*flowdef.Node{mainSink, tapSink},
		LinkValidators: []func(context.Context, message.Message) error{nil, requireJSONPrefix},
		Processor: parallelChoiceRouter{
			routes: []stepdef.Route{{Next: 0}, {Next: 1, Detached: true}},
			policy: stepdef.ParallelPolicy{Parallel: true},
		},
	}
	rsrc := &flowdef.Node{ID: "src", Kind: flowdef.Source, URI: "src", Next: []*flowdef.Node{router}}
	if _, err := Run(context.Background(), &flowdef.Flow{ID: "f", Source: rsrc}, message.New("plain")); err != nil {
		t.Fatalf("detached link failure should not fail main message: %v", err)
	}
	if !mainRan || tapRan {
		t.Fatalf("mainRan=%v tapRan=%v, want true/false", mainRan, tapRan)
	}

	// Parallel non-detached branch link violation fails flow.
	router.Processor = parallelChoiceRouter{
		routes: []stepdef.Route{{Next: 0}, {Next: 1}},
		policy: stepdef.ParallelPolicy{Parallel: true, FailFast: true},
	}
	_, err := Run(context.Background(), &flowdef.Flow{ID: "f", Source: rsrc}, message.New("plain"))
	var ce *flowdef.ContractError
	if !errors.As(err, &ce) || ce.Kind != "link" {
		t.Fatalf("expected parallel branch link ContractError, got %T (%v)", err, err)
	}
}
