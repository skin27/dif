package engine

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

type varsActionFn func(context.Context, message.Message) (message.Message, error)

func (f varsActionFn) Process(ctx context.Context, m message.Message) (message.Message, error) {
	return f(ctx, m)
}

func TestFlowEntryClearsVarsAndTraceRecordsVarDiffs(t *testing.T) {
	src := &flowdef.Node{ID: "in", Kind: flowdef.Source, URI: "message:in"}
	s1 := &flowdef.Node{
		ID: "s1", Kind: flowdef.Action, URI: "setvar",
		Processor: varsActionFn(func(_ context.Context, m message.Message) (message.Message, error) {
			if len(m.VarsCopy()) != 0 {
				return nil, errors.New("expected vars to be cleared on flow entry")
			}
			m.SetVar("customerId", "C042")
			m.SetVar("tmp", "delete-me")
			return m, nil
		}),
	}
	s2 := &flowdef.Node{
		ID: "s2", Kind: flowdef.Action, URI: "setvar",
		Processor: varsActionFn(func(_ context.Context, m message.Message) (message.Message, error) {
			m.SetVar("customerId", "C099")
			m.DeleteVar("tmp")
			return m, nil
		}),
	}
	src.Next = []*flowdef.Node{s1}
	s1.Next = []*flowdef.Node{s2}

	f := &flowdef.Flow{ID: "vars-trace", Source: src}
	in := message.New("hello")
	in.SetVar("staleFromOtherFlow", "must-be-cleared")

	tr := NewTrace()
	res, err := Run(WithTrace(context.Background(), tr), f, in)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, ok := res.Message.Var("staleFromOtherFlow"); ok {
		t.Fatalf("stale var leaked across flow entry")
	}
	if v, ok := res.Message.Var("customerId"); !ok || v != "C099" {
		t.Fatalf("final var customerId = (%v, %v), want (C099, true)", v, ok)
	}

	steps := tr.Snapshot()
	if len(steps) != 2 {
		t.Fatalf("len(steps) = %d, want 2", len(steps))
	}
	if !reflect.DeepEqual(steps[0].VarsAdded, map[string]any{"customerId": "C042", "tmp": "delete-me"}) {
		t.Errorf("step 0 VarsAdded = %v", steps[0].VarsAdded)
	}
	if len(steps[0].VarsChanged) != 0 || len(steps[0].VarsRemoved) != 0 {
		t.Errorf("step 0 unexpected VarsChanged=%v VarsRemoved=%v", steps[0].VarsChanged, steps[0].VarsRemoved)
	}
	if !reflect.DeepEqual(steps[1].VarsChanged, map[string]HeaderDiff{"customerId": {Before: "C042", After: "C099"}}) {
		t.Errorf("step 1 VarsChanged = %v", steps[1].VarsChanged)
	}
	if !reflect.DeepEqual(steps[1].VarsRemoved, []string{"tmp"}) {
		t.Errorf("step 1 VarsRemoved = %v", steps[1].VarsRemoved)
	}
	if len(steps[1].VarsAdded) != 0 {
		t.Errorf("step 1 unexpected VarsAdded = %v", steps[1].VarsAdded)
	}
}

func TestErrorHandlerUseOriginalMessage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		catch bool
		fault bool
	}{
		{name: "default on error", catch: false},
		{name: "step-local catch", catch: true},
		{name: "fault error preserves error body", catch: false, fault: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &flowdef.Node{ID: "in", Kind: flowdef.Source, URI: "rest:orders"}
			mutate := &flowdef.Node{
				ID: "mutate", Kind: flowdef.Action, URI: "setbody",
				Processor: varsActionFn(func(_ context.Context, m message.Message) (message.Message, error) {
					m[message.Body] = `{"mutated":true}`
					m["X-Req"] = "mutated-req"
					m["X-Added"] = "should-disappear"
					delete(m, "X-Deleted")
					m.SetVar("keptVar", "v1")
					return m, nil
				}),
			}
			fail := &flowdef.Node{
				ID: "fail", Kind: flowdef.Action, URI: "https:crm",
				Processor: varsActionFn(func(_ context.Context, m message.Message) (message.Message, error) {
					if tc.fault {
						fm := message.New(`{"code":"E42"}`)
						fm[message.ContentType] = "application/json"
						return nil, &flowdef.FaultError{Service: "crm", Reason: "faulted", Message: fm, Contracted: true}
					}
					return nil, errors.New("upstream down")
				}),
			}
			var gotErrMsg message.Message
			errRoute := &flowdef.Node{
				ID: "dlq", Kind: flowdef.Action, URI: "log",
				Processor: varsActionFn(func(_ context.Context, m message.Message) (message.Message, error) {
					gotErrMsg = m.Copy()
					return m, nil
				}),
			}
			src.Next = []*flowdef.Node{mutate}
			mutate.Next = []*flowdef.Node{fail}

			handler := &flowdef.ErrorHandler{
				ID:                 "err-orig",
				Route:              errRoute,
				UseOriginalMessage: true,
			}
			f := &flowdef.Flow{ID: "orders", Source: src}
			if tc.catch {
				handler.Match = func(fl flowdef.Failure) bool { return fl.Step == "fail" }
				f.Handlers = []*flowdef.ErrorHandler{handler}
			} else {
				f.Error = handler
			}

			in := message.New(`{"id":"ORD-1"}`)
			in["X-Req"] = "original-req"
			in["X-Deleted"] = "must-return"
			origTraceID := in[message.TraceID]

			res, err := Run(context.Background(), f, in)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if res.Err == nil || gotErrMsg == nil {
				t.Fatalf("expected error route to handle failure; res.Err=%v gotErrMsg=%v", res.Err, gotErrMsg)
			}
			if gotErrMsg[message.Body] != `{"id":"ORD-1"}` {
				t.Errorf("error route body = %v, want original body", gotErrMsg[message.Body])
			}
			if gotErrMsg["X-Req"] != "original-req" {
				t.Errorf("X-Req = %v, want original-req", gotErrMsg["X-Req"])
			}
			if gotErrMsg["X-Deleted"] != "must-return" {
				t.Errorf("X-Deleted = %v, want must-return", gotErrMsg["X-Deleted"])
			}
			if _, exists := gotErrMsg["X-Added"]; exists {
				t.Errorf("X-Added should not exist on restored original message")
			}
			if gotErrMsg[ErrorStep] != "fail" || gotErrMsg[ErrorClass] == "" || gotErrMsg[ErrorStackTrace] == "" {
				t.Errorf("missing error.* headers: step=%v class=%v stack=%v", gotErrMsg[ErrorStep], gotErrMsg[ErrorClass], gotErrMsg[ErrorStackTrace])
			}
			if tc.fault {
				if gotErrMsg[ErrorBody] != `{"code":"E42"}` || gotErrMsg[ErrorContentType] != "application/json" {
					t.Errorf("missing fault error.body/contentType: body=%v ct=%v", gotErrMsg[ErrorBody], gotErrMsg[ErrorContentType])
				}
			} else if gotErrMsg[ErrorMessage] != "upstream down" {
				t.Errorf("error.message = %v, want upstream down", gotErrMsg[ErrorMessage])
			}
			if gotErrMsg[message.TraceID] != origTraceID {
				t.Errorf("traceid changed: %v != %v", gotErrMsg[message.TraceID], origTraceID)
			}
			trail, _ := gotErrMsg[message.Trail].(string)
			for _, part := range []string{"flow:orders", "action:mutate", "action:fail", "error:err-orig"} {
				if !strings.Contains(trail, part) {
					t.Errorf("trail %q missing %q", trail, part)
				}
			}
			if v, ok := gotErrMsg.Var("keptVar"); !ok || v != "v1" {
				t.Errorf("metadata.vars keptVar = (%v, %v), want (v1, true)", v, ok)
			}
		})
	}
}

var _ stepdef.ActionProcessor = varsActionFn(nil)
