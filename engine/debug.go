package engine

import (
	"context"
	"errors"

	"dif/message"
)

// ErrDebugAborted is returned (wrapped with context.Canceled) when a Debugger
// aborts a flow execution via DebugAbort.
var ErrDebugAborted = errors.New("debug session aborted")

type debugAbortError struct{}

func (debugAbortError) Error() string { return ErrDebugAborted.Error() }

func (debugAbortError) Is(target error) bool {
	return target == ErrDebugAborted || target == context.Canceled
}

// DebugActionKind controls how execution proceeds after a Debugger callback.
type DebugActionKind int

const (
	// DebugStepNext executes the current step and continues stepping.
	DebugStepNext DebugActionKind = iota
	// DebugContinue resumes execution until the next breakpoint or error.
	DebugContinue
	// DebugAbort cancels the current flow execution cleanly.
	DebugAbort
)

// DebugAction is returned by Debugger callbacks to direct the engine.
// When Message is non-nil, it replaces the message for the step (or error route).
type DebugAction struct {
	Kind    DebugActionKind
	Message message.Message
}

// StepEvent describes a step about to execute.
type StepEvent struct {
	FlowID   string
	StepID   string
	Kind     string
	URI      string
	Message  message.Message
	Trail    []string
	Detached bool
}

// StepErrorEvent describes a step that failed after its retries exhausted,
// before handoff to any matching error route.
type StepErrorEvent struct {
	FlowID   string
	StepID   string
	Kind     string
	URI      string
	Err      error
	Attempts int
	Message  message.Message
}

// Debugger receives step-by-step lifecycle hooks during flow execution.
// Calls are serialized per flow execution, including across parallel branches.
type Debugger interface {
	BeforeStep(ctx context.Context, ev StepEvent) DebugAction
	OnStepError(ctx context.Context, ev StepErrorEvent) DebugAction
}

type debuggerKey struct{}

// WithDebugger returns ctx carrying d so engine.Run invokes d before each step
// and on step errors. A nil d leaves ctx unchanged.
func WithDebugger(ctx context.Context, d Debugger) context.Context {
	if d == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, debuggerKey{}, d)
}

// DebuggerFrom returns the Debugger attached to ctx, or nil if none is attached.
func DebuggerFrom(ctx context.Context) Debugger {
	if ctx == nil {
		return nil
	}
	d, _ := ctx.Value(debuggerKey{}).(Debugger)
	return d
}
