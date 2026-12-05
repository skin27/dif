package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"dif/api"
	"dif/engine"
	"dif/message"
	stepdef "dif/steps/definition"
)

// --- 6. dif_test ---

func (s *Server) toolTest(ctx context.Context, raw json.RawMessage) (any, error) {
	var args sourceInputArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	sources, fromPath, err := s.resolveInput(args.Source, args.Filename, args.Path)
	if err != nil {
		return nil, err
	}
	tctx, cancel := context.WithTimeout(ctx, s.execTimeout)
	defer cancel()

	prepared, err := api.PrepareProgram(tctx, sources, api.ProgramLimits{})
	if err != nil {
		return nil, err
	}
	if fromPath {
		if err := s.verifyDocumentsWithinRoot(prepared.Info(), sources[0].Name); err != nil {
			return nil, err
		}
	}
	return prepared.RunTests(tctx)
}

// --- 7. dif_trace ---

type traceArgs struct {
	Source   string            `json:"source"`
	Filename string            `json:"filename"`
	Path     string            `json:"path"`
	Flow     string            `json:"flow"`
	Body     *string           `json:"body"`
	Headers  map[string]string `json:"headers"`
}

type traceOutput struct {
	Body    any            `json:"body"`
	Headers map[string]any `json:"headers,omitempty"`
}

type traceResponse struct {
	Flow       string             `json:"flow"`
	Status     string             `json:"status"`
	DurationMs int64              `json:"durationMs"`
	Error      string             `json:"error,omitempty"`
	Trail      []string           `json:"trail,omitempty"`
	Output     *traceOutput       `json:"output,omitempty"`
	Steps      []engine.StepTrace `json:"steps"`
}

func (s *Server) toolTrace(ctx context.Context, raw json.RawMessage) (any, error) {
	var args traceArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	sources, fromPath, err := s.resolveInput(args.Source, args.Filename, args.Path)
	if err != nil {
		return nil, err
	}
	tctx, cancel := context.WithTimeout(ctx, s.execTimeout)
	defer cancel()

	prepared, err := api.PrepareProgram(tctx, sources, api.ProgramLimits{})
	if err != nil {
		return nil, err
	}
	info := prepared.Info()
	if fromPath {
		if err := s.verifyDocumentsWithinRoot(info, sources[0].Name); err != nil {
			return nil, err
		}
	}

	targetFlow, err := selectTraceFlow(info, args.Flow)
	if err != nil {
		return nil, err
	}

	// Strictly enforce hermeticity before constructing or running the flow:
	// every non-source step must declare zero external capabilities.
	if err := checkHermeticFlow(targetFlow); err != nil {
		return nil, err
	}

	sandbox, err := api.NewPolicy(nil)
	if err != nil {
		return nil, err
	}
	sandboxCtx := api.WithPolicy(tctx, sandbox)

	var body any
	hasBody := false
	if args.Body != nil {
		body = *args.Body
		hasBody = true
	}
	var hdrs map[string]any
	if len(args.Headers) > 0 {
		hdrs = make(map[string]any, len(args.Headers))
		for k, v := range args.Headers {
			hdrs[k] = v
		}
	}

	resolvedID, res, tr, runErr := prepared.TraceFlow(sandboxCtx, targetFlow.ID, body, hasBody, hdrs)
	if tr == nil && runErr != nil {
		return nil, runErr
	}
	return buildTraceResponse(resolvedID, res, tr, runErr), nil
}

func selectTraceFlow(info *api.ProgramInfo, flowID string) (*api.FlowInfo, error) {
	if info == nil || len(info.Flows) == 0 {
		return nil, errors.New("program contains no flows")
	}
	if flowID == "" {
		if len(info.Flows) > 1 {
			ids := make([]string, len(info.Flows))
			for i, f := range info.Flows {
				ids[i] = f.Flow.ID
			}
			slices.Sort(ids)
			return nil, fmt.Errorf("multiple flows found (%s); specify one with the flow parameter", strings.Join(ids, ", "))
		}
		return info.Flows[0].Flow, nil
	}
	for _, f := range info.Flows {
		if f.Flow != nil && f.Flow.ID == flowID {
			return f.Flow, nil
		}
	}
	return nil, fmt.Errorf("flow %q not found", flowID)
}

func checkHermeticFlow(flow *api.FlowInfo) error {
	var reasons []string
	for _, step := range flow.Steps {
		if step.Kind == stepdef.Source || step.ID == flow.Source {
			continue
		}
		if step.CapabilitiesUndeclared {
			reasons = append(reasons, fmt.Sprintf("step %q declares no capabilities", step.ID))
			continue
		}
		for _, c := range step.Capabilities {
			reasons = append(reasons, fmt.Sprintf("step %q requires %s", step.ID, c.String()))
		}
	}
	if len(reasons) > 0 {
		return fmt.Errorf("trace refused under empty capability sandbox: %s (use dif_test with mocks to test flows with external steps)", strings.Join(reasons, "; "))
	}
	return nil
}

func buildTraceResponse(flowID string, res *api.Result, tr *engine.Trace, runErr error) traceResponse {
	status := "ok"
	var errText string
	if runErr != nil {
		status = "error"
		errText = runErr.Error()
	} else if res != nil && res.Err != nil {
		status = "handled"
		errText = res.Err.Error()
	}
	var dur int64
	var trail []string
	var out *traceOutput
	if res != nil {
		dur = res.Duration.Milliseconds()
		trail = res.Trail
		if res.Message != nil {
			out = &traceOutput{
				Body:    res.Message[message.Body],
				Headers: userHeadersOf(res.Message),
			}
		}
	}
	steps := []engine.StepTrace{}
	if tr != nil {
		steps = tr.Snapshot()
	}
	return traceResponse{
		Flow:       flowID,
		Status:     status,
		DurationMs: dur,
		Error:      errText,
		Trail:      trail,
		Output:     out,
		Steps:      steps,
	}
}

func userHeadersOf(m message.Message) map[string]any {
	var out map[string]any
	for k, v := range m {
		if k == message.Body || message.IsMetadata(k) {
			continue
		}
		if out == nil {
			out = map[string]any{}
		}
		out[k] = v
	}
	return out
}
