package api

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"dif/engine"
	flowimpl "dif/flows/impl"
	"dif/internal/policy"
	"dif/internal/program"
	"dif/message"
)

type (
	Debugger        = engine.Debugger
	StepEvent       = engine.StepEvent
	StepErrorEvent  = engine.StepErrorEvent
	DebugAction     = engine.DebugAction
	DebugActionKind = engine.DebugActionKind
)

const (
	DebugStepNext = engine.DebugStepNext
	DebugContinue = engine.DebugContinue
	DebugAbort    = engine.DebugAbort
)

// DebugMock specifies an explicit step mock for TraceFlowWithOptions or DebugFlow.
type DebugMock struct {
	Step    string
	Body    any
	HasBody bool
	Headers map[string]any
	Error   string
}

// TraceOptions configures PreparedProgram.TraceFlowWithOptions.
type TraceOptions struct {
	FlowID   string
	TestName string
	Body     any
	HasBody  bool
	Headers  map[string]any
	Mocks    []DebugMock
}

// DebugOptions configures PreparedProgram.DebugFlow.
type DebugOptions struct {
	FlowID   string
	TestName string
	Body     any
	HasBody  bool
	Headers  map[string]any
	Mocks    []DebugMock
}

// DebugRunInfo summarizes the resolved target flow, test, and mocked steps
// for a debug or hermetic trace run.
type DebugRunInfo struct {
	FlowID      string
	TestName    string
	MockedSteps map[string]bool
	Sandboxed   bool
}

// SourceLine is one 1-based numbered line of DIL source text.
type SourceLine struct {
	Number int    `json:"number"`
	Text   string `json:"text"`
}

// SourceContext locates a step in its DIL text source along with surrounding lines.
type SourceContext struct {
	File   string       `json:"file"`
	Line   int          `json:"line"`
	Col    int          `json:"col"`
	Length int          `json:"length"`
	Lines  []SourceLine `json:"lines"`
}

// Debug runs msg once through f with an opt-in Debugger and step-diff Trace
// attached, bypassing f's live source processor.
func (f *Flow) Debug(ctx context.Context, msg Message, dbg engine.Debugger) (*Result, *engine.Trace, error) {
	if f == nil || f.Runner == nil {
		return nil, nil, fmt.Errorf("flow is nil")
	}
	return f.Runner.Debug(ctx, msg, dbg)
}

// StepSourceContext returns the file, target line, and up to contextLines lines
// before and after stepID in flowID for flows compiled from DIL text.
// A step of a block is located at the call of its block.
// Returns ok=false for DIL JSON flows or unknown flow/step ids.
func (p *PreparedProgram) StepSourceContext(flowID, stepID string, contextLines int) (SourceContext, bool) {
	if p == nil || p.resolved == nil {
		return SourceContext{}, false
	}
	var origin string
	for _, entry := range p.resolved.Flows {
		if entry.Plan.ID == flowID {
			origin = entry.Origin
			break
		}
	}
	if origin == "" {
		return SourceContext{}, false
	}
	sm := p.resolved.SourceMaps[origin]
	raw := p.resolved.SourceTexts[origin]
	if sm == nil || len(raw) == 0 {
		return SourceContext{}, false
	}
	span, ok := stepSpan(sm, flowID, stepID)
	if !ok || span.Line <= 0 {
		return SourceContext{}, false
	}
	if contextLines < 0 {
		contextLines = 0
	}
	text := strings.TrimPrefix(string(raw), "\xef\xbb\xbf")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	allLines := strings.Split(text, "\n")
	if len(allLines) > 0 && allLines[len(allLines)-1] == "" {
		allLines = allLines[:len(allLines)-1]
	}
	if span.Line > len(allLines) {
		return SourceContext{}, false
	}
	start := max(1, span.Line-contextLines)
	end := min(len(allLines), span.Line+contextLines)
	lines := make([]SourceLine, 0, end-start+1)
	for ln := start; ln <= end; ln++ {
		lines = append(lines, SourceLine{Number: ln, Text: allLines[ln-1]})
	}
	return SourceContext{
		File:   origin,
		Line:   span.Line,
		Col:    span.Col,
		Length: span.Len,
		Lines:  lines,
	}, true
}

// StepBlock returns the id of the block that step stepID of flow flowID is a step
// of: the call of a processor with steps that it was expanded from. It returns
// "" for any other step, and for an unknown flow or step.
func (p *PreparedProgram) StepBlock(flowID, stepID string) string {
	if p == nil {
		return ""
	}
	for _, info := range p.infos {
		if info.ID != flowID {
			continue
		}
		for _, s := range info.Steps {
			if s.ID == stepID {
				return s.Block
			}
		}
	}
	return ""
}

// ResolveDebugInfo validates and resolves opts into its target flow id, optional
// test name, and mocked step set without running the flow.
func (p *PreparedProgram) ResolveDebugInfo(opts DebugOptions) (*DebugRunInfo, error) {
	res, err := p.resolveRunSpec(opts.FlowID, opts.TestName, opts.Mocks, true)
	if err != nil {
		return nil, err
	}
	mocked := make(map[string]bool, len(res.mocks))
	blocks := blockSteps(res.info)
	for _, m := range res.mocks {
		if len(blocks[m.Step]) == 0 {
			mocked[m.Step] = true
		}
		for _, inner := range blocks[m.Step] { // a mock of a block mocks its steps
			mocked[inner] = true
		}
	}
	return &DebugRunInfo{
		FlowID:      res.entry.Plan.ID,
		TestName:    opts.TestName,
		MockedSteps: mocked,
		Sandboxed:   res.hermetic,
	}, nil
}

// TraceFlowWithOptions builds a single flow from a prepared program, bypassing
// its live source processor, optionally applying a declarative test's input and
// mocks and/or explicit step mocks, and runs one message with step tracing.
// When TestName or Mocks is set, execution runs hermetically under an empty
// capability sandbox.
func (p *PreparedProgram) TraceFlowWithOptions(ctx context.Context, opts TraceOptions) (string, *Result, *engine.Trace, error) {
	hermetic := opts.TestName != "" || len(opts.Mocks) > 0
	return p.runInteractive(ctx, opts.FlowID, opts.TestName, opts.Body, opts.HasBody, opts.Headers, opts.Mocks, hermetic, nil)
}

// DebugFlow builds a single flow from a prepared program hermetically under an
// empty capability sandbox, bypassing its live source processor, applying any
// declarative test input/mocks and explicit step mocks, and executes one message
// with dbg and a step-diff Trace attached.
func (p *PreparedProgram) DebugFlow(ctx context.Context, opts DebugOptions, dbg engine.Debugger) (string, *Result, *engine.Trace, error) {
	return p.runInteractive(ctx, opts.FlowID, opts.TestName, opts.Body, opts.HasBody, opts.Headers, opts.Mocks, true, dbg)
}

type resolvedRunSpec struct {
	entry     program.Entry
	info      *FlowInfo
	testInput *flowimpl.TestInput
	mocks     []flowimpl.TestMock
	hermetic  bool
}

func (p *PreparedProgram) resolveRunSpec(flowID, testName string, explicitMocks []DebugMock, hermetic bool) (*resolvedRunSpec, error) {
	if p == nil || p.resolved == nil || len(p.resolved.Flows) == 0 {
		return nil, fmt.Errorf("program contains no flows")
	}

	var testSpec *flowimpl.TestSpec
	if testName != "" {
		for i := range p.resolved.Tests {
			if p.resolved.Tests[i].Test.Name == testName {
				ts := p.resolved.Tests[i].Test
				testSpec = &ts
				break
			}
		}
		if testSpec == nil {
			if len(p.resolved.Tests) == 0 {
				return nil, fmt.Errorf("test %q not found (program defines no tests)", testName)
			}
			names := make([]string, len(p.resolved.Tests))
			for i, te := range p.resolved.Tests {
				names[i] = fmt.Sprintf("%q", te.Test.Name)
			}
			return nil, fmt.Errorf("test %q not found; available tests: %s", testName, strings.Join(names, ", "))
		}
		if flowID == "" {
			flowID = testSpec.Flow
		} else if flowID != testSpec.Flow {
			return nil, fmt.Errorf("test %q targets flow %q, not %q", testName, testSpec.Flow, flowID)
		}
	}

	targetIdx := -1
	if flowID == "" {
		if len(p.resolved.Flows) > 1 {
			ids := make([]string, len(p.resolved.Flows))
			for i, e := range p.resolved.Flows {
				ids[i] = e.Plan.ID
			}
			slices.Sort(ids)
			return nil, fmt.Errorf("multiple flows found (%s); specify one with --flow", strings.Join(ids, ", "))
		}
		targetIdx = 0
	} else {
		for i, e := range p.resolved.Flows {
			if e.Plan.ID == flowID {
				targetIdx = i
				break
			}
		}
		if targetIdx < 0 {
			return nil, fmt.Errorf("flow %q not found", flowID)
		}
	}

	var mergedMocks []flowimpl.TestMock
	if testSpec != nil {
		mergedMocks = append(mergedMocks, testSpec.Mocks...)
	}
	for _, m := range explicitMocks {
		mergedMocks = append(mergedMocks, flowimpl.TestMock{
			Step:    m.Step,
			Body:    m.Body,
			HasBody: m.HasBody,
			Headers: m.Headers,
			Error:   m.Error,
		})
	}

	var testInput *flowimpl.TestInput
	if testSpec != nil {
		testInput = testSpec.Input
	}

	return &resolvedRunSpec{
		entry:     p.resolved.Flows[targetIdx],
		info:      p.infos[targetIdx],
		testInput: testInput,
		mocks:     mergedMocks,
		hermetic:  hermetic,
	}, nil
}

func (p *PreparedProgram) runInteractive(
	ctx context.Context,
	flowID, testName string,
	body any,
	hasBody bool,
	headers map[string]any,
	explicitMocks []DebugMock,
	hermetic bool,
	dbg engine.Debugger,
) (string, *Result, *engine.Trace, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	spec, err := p.resolveRunSpec(flowID, testName, explicitMocks, hermetic)
	if err != nil {
		return "", nil, nil, err
	}

	mocksByStep, failures := buildMocksAndCheckHermeticity(
		spec.info,
		spec.mocks,
		spec.hermetic,
		"add --mock <step>=<body> or --test <name>",
	)
	if len(failures) > 0 {
		return spec.entry.Plan.ID, nil, nil, fmt.Errorf("%s", strings.Join(failures, "; "))
	}

	f, rt, err := p.buildFlowWithMocks(spec.entry, mocksByStep)
	if err != nil {
		return spec.entry.Plan.ID, nil, nil, err
	}
	defer rt.Close()

	in := buildTestInput(f.Input, spec.testInput)
	if hasBody {
		in[message.Body] = cloneAny(body)
	}
	for k, v := range headers {
		in[k] = cloneAny(v)
	}
	in.EnsureIdentity()

	runCtx := ctx
	if spec.hermetic {
		sandbox, err := policy.New(nil)
		if err != nil {
			return spec.entry.Plan.ID, nil, nil, err
		}
		runCtx = WithPolicy(runCtx, sandbox)
	}
	tr := engine.TraceFrom(runCtx)
	if tr == nil {
		tr = engine.NewTrace()
		runCtx = engine.WithTrace(runCtx, tr)
	}
	if dbg != nil {
		runCtx = engine.WithDebugger(runCtx, dbg)
	}
	res, runErr := engine.Run(runCtx, f, in)
	return spec.entry.Plan.ID, res, tr, runErr
}
