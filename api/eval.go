package api

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"dif/engine"
	flowdef "dif/flows/definition"
	"dif/internal/dilsyntax"
	"dif/internal/mapping"
	"dif/message"
	stepdef "dif/steps/definition"
	stepimpl "dif/steps/impl"
)

type (
	Trace      = engine.Trace
	StepTrace  = engine.StepTrace
	HeaderDiff = engine.HeaderDiff
)

// Trace runs msg once through f with an opt-in step-diff Trace attached,
// bypassing f's live source processor.
func (f *Flow) Trace(ctx context.Context, msg Message) (*Result, *engine.Trace, error) {
	if f == nil || f.Runner == nil {
		return nil, nil, fmt.Errorf("flow is nil")
	}
	return f.Runner.Trace(ctx, msg)
}

// TraceFlow runs msg once through flow with an opt-in step-diff Trace attached,
// bypassing the live source processor.
func TraceFlow(ctx context.Context, flow *Flow, msg Message) (*Result, *engine.Trace, error) {
	if flow == nil || flow.Runner == nil {
		return nil, nil, fmt.Errorf("flow is nil")
	}
	return flow.Trace(ctx, msg)
}

// EvalExpression evaluates a simple, difmap/1 (or map), xpath, or jsonpath
// expression against msg without mutating msg, returning the computed value
// and its human-readable type name. ${store:...} and ${view:...} read the
// default runtime, that of the flows loaded without one; before anything was
// loaded without a runtime there is none (EvalExpression does not make it),
// and they fail.
func EvalExpression(ctx context.Context, lang, expr string, msg Message) (any, string, error) {
	return evalExpression(ctx, defaultChannels(), lang, expr, msg)
}

// EvalExpression evaluates an expression as the package-level EvalExpression
// does, with ${store:...} and ${view:...} reading the runtime's stores and views.
func (r *Runtime) EvalExpression(ctx context.Context, lang, expr string, msg Message) (any, string, error) {
	return evalExpression(ctx, r.channels, lang, expr, msg)
}

func evalExpression(ctx context.Context, rt *stepimpl.Channels, lang, expr string, msg Message) (any, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var m message.Message
	if msg != nil {
		m = cloneMessage(msg)
	} else {
		m = message.Message{}
	}
	normalized := strings.ToLower(strings.TrimSpace(lang))
	var (
		val any
		err error
	)
	switch normalized {
	case "simple", "xpath", "jsonpath":
		val, err = stepimpl.EvalExpression(ctx, rt, normalized, expr, m)
	case "map", "difmap/1":
		ct, _ := m[message.ContentType].(string)
		val, err = mapping.EvalExpression(ctx, expr, m[message.Body], ct, m, mapping.Limits{})
	default:
		return nil, "", fmt.Errorf("unsupported language %q; use simple, map (difmap/1), xpath or jsonpath", lang)
	}
	if err != nil {
		return nil, "", err
	}
	return val, valueTypeName(val), nil
}

// ExecInline wraps a .dil step chain (e.g.
// `setbody(language: "simple", expression: "${uppercase(${body})}") -> passthrough`)
// into an ephemeral flow, compiles it via internal/dilsyntax, runs it once
// against a copy of msg with step tracing attached, and returns the outcome
// and trace.
func ExecInline(ctx context.Context, dilChain string, msg Message) (*Result, *engine.Trace, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	chain := strings.TrimSpace(dilChain)
	chain = strings.TrimSpace(strings.TrimPrefix(chain, "->"))
	if chain == "" {
		return nil, nil, fmt.Errorf("empty chain")
	}
	src := "flow _repl {\n  message:_repl\n  -> " + chain + "\n}\n"
	data, err := dilsyntax.Document("<repl>", "", []byte(src))
	if err != nil {
		return nil, nil, err
	}
	steps, err := stepRegistry()
	if err != nil {
		return nil, nil, err
	}
	rt, err := defaults.defaultRuntime() // the chain's steps use the default runtime, as flows loaded without one do
	if err != nil {
		return nil, nil, err
	}
	f, err := parseFlow(steps, data, func(n *flowdef.Node) (stepdef.Processor, error) {
		if n.Kind == stepdef.Source {
			return noopSourceProcessor{}, nil
		}
		return rt.processor(steps, n)
	})
	if err != nil {
		return nil, nil, err
	}
	var in message.Message
	if msg != nil {
		in = cloneMessage(msg)
	} else {
		in = message.New(nil)
	}
	tr := engine.NewTrace()
	res, err := engine.Run(engine.WithTrace(ctx, tr), f, in)
	return res, tr, err
}

// TraceFlow builds a single flow from a prepared program, bypassing its live
// source processor, and runs one message through it with step tracing enabled.
// When flowID is empty, the program must contain exactly one flow.
func (p *PreparedProgram) TraceFlow(ctx context.Context, flowID string, body any, hasBody bool, headers map[string]any) (string, *Result, *engine.Trace, error) {
	return p.TraceFlowWithOptions(ctx, TraceOptions{
		FlowID:  flowID,
		Body:    body,
		HasBody: hasBody,
		Headers: headers,
	})
}

func valueTypeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case []byte:
		return "bytes"
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, json.Number:
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return fmt.Sprintf("%T", v)
	}
}

func cloneMessage(m message.Message) message.Message {
	out := make(message.Message, len(m))
	for k, v := range m {
		out[k] = cloneAny(v)
	}
	return out
}

func cloneAny(v any) any {
	switch x := v.(type) {
	case []byte:
		return slices.Clone(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = cloneAny(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = cloneAny(e)
		}
		return out
	default:
		return v
	}
}
