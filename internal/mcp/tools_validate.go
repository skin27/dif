package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"dif/api"
	stepdef "dif/steps/definition"
)

// --- 3. dif_validate ---

type validateArgs struct {
	Source       string   `json:"source"`
	Filename     string   `json:"filename"`
	Path         string   `json:"path"`
	Strict       bool     `json:"strict"`
	AllowNet     []string `json:"allowNet"`
	AllowListen  []string `json:"allowListen"`
	AllowFsRead  []string `json:"allowFsRead"`
	AllowFsWrite []string `json:"allowFsWrite"`
	AllowEnv     []string `json:"allowEnv"`
	Sandbox      bool     `json:"sandbox"`
}

type capabilityEntry struct {
	Flow       string `json:"flow"`
	Step       string `json:"step"`
	Kind       string `json:"kind,omitempty"`
	Target     string `json:"target,omitempty"`
	Dynamic    bool   `json:"dynamic,omitempty"`
	Undeclared bool   `json:"undeclared,omitempty"`
}

type validateResponse struct {
	Valid        bool              `json:"valid"`
	Error        string            `json:"error,omitempty"`
	Diagnostics  []api.Diagnostic  `json:"diagnostics"`
	Capabilities []capabilityEntry `json:"capabilities"`
}

func (s *Server) toolValidate(ctx context.Context, raw json.RawMessage) (any, error) {
	var args validateArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	sources, fromPath, err := s.resolveInput(args.Source, args.Filename, args.Path)
	if err != nil {
		return nil, err
	}

	var pol *api.Policy
	if args.Sandbox || len(args.AllowNet) > 0 || len(args.AllowListen) > 0 ||
		len(args.AllowFsRead) > 0 || len(args.AllowFsWrite) > 0 || len(args.AllowEnv) > 0 {
		grants := map[string][]string{}
		if len(args.AllowNet) > 0 {
			grants[stepdef.NetConnect] = args.AllowNet
		}
		if len(args.AllowListen) > 0 {
			grants[stepdef.NetListen] = args.AllowListen
		}
		if len(args.AllowFsRead) > 0 {
			grants[stepdef.FSRead] = args.AllowFsRead
		}
		if len(args.AllowFsWrite) > 0 {
			grants[stepdef.FSWrite] = args.AllowFsWrite
		}
		if len(args.AllowEnv) > 0 {
			grants[stepdef.EnvVar] = args.AllowEnv
		}
		pol, err = api.NewPolicy(grants)
		if err != nil {
			return nil, err
		}
	}

	prepared, err := api.PrepareProgram(ctx, sources, api.ProgramLimits{})
	if err != nil {
		ds := api.ErrorDiagnostics(err)
		if ds == nil {
			ds = []api.Diagnostic{}
		}
		return validateResponse{
			Valid:        false,
			Error:        err.Error(),
			Diagnostics:  ds,
			Capabilities: []capabilityEntry{},
		}, nil
	}

	info := prepared.Info()
	if fromPath {
		if err := s.verifyDocumentsWithinRoot(info, sources[0].Name); err != nil {
			return nil, err
		}
	}

	if pol != nil {
		info.CheckPolicy(pol)
	}

	caps := collectCapabilities(info)
	ds := info.Diagnostics
	if ds == nil {
		ds = []api.Diagnostic{}
	}

	if linkErr := prepared.CheckFlowLinks(nil); linkErr != nil {
		return validateResponse{
			Valid:        false,
			Error:        linkErr.Error(),
			Diagnostics:  ds,
			Capabilities: caps,
		}, nil
	}

	valid := true
	for _, d := range ds {
		if d.Severity == api.SeverityError || (args.Strict && d.Severity == api.SeverityWarning) {
			valid = false
			break
		}
	}
	return validateResponse{
		Valid:        valid,
		Diagnostics:  ds,
		Capabilities: caps,
	}, nil
}

func collectCapabilities(info *api.ProgramInfo) []capabilityEntry {
	caps := []capabilityEntry{}
	if info == nil {
		return caps
	}
	for _, pf := range info.Flows {
		if pf.Flow == nil {
			continue
		}
		for _, step := range pf.Flow.Steps {
			if step.CapabilitiesUndeclared {
				caps = append(caps, capabilityEntry{
					Flow:       pf.Flow.ID,
					Step:       step.ID,
					Undeclared: true,
				})
			}
			for _, c := range step.Capabilities {
				caps = append(caps, capabilityEntry{
					Flow:    pf.Flow.ID,
					Step:    step.ID,
					Kind:    c.Kind,
					Target:  c.Target,
					Dynamic: c.Dynamic,
				})
			}
		}
	}
	return caps
}

// --- 4. dif_explain ---

type explainArgs struct {
	Code string `json:"code"`
}

type explainEntry struct {
	Code        string `json:"code"`
	Explanation string `json:"explanation"`
}

type explainListResponse struct {
	Codes []explainEntry `json:"codes"`
}

func (s *Server) toolExplain(raw json.RawMessage) (any, error) {
	var args explainArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	code := strings.TrimSpace(args.Code)
	if code == "" {
		codes := api.DiagnosticCodes()
		entries := make([]explainEntry, 0, len(codes))
		for _, c := range codes {
			text, _ := api.ExplainDiagnostic(c)
			entries = append(entries, explainEntry{Code: c, Explanation: text})
		}
		return explainListResponse{Codes: entries}, nil
	}
	text, ok := api.ExplainDiagnostic(code)
	if !ok {
		msg := fmt.Sprintf("unknown diagnostic code %q", code)
		if hints := api.SuggestDiagnosticCodes(code); len(hints) > 0 {
			msg += "; did you mean " + strings.Join(hints, " or ") + "?"
		}
		return nil, errors.New(msg)
	}
	return explainEntry{Code: code, Explanation: text}, nil
}

// --- 5. dif_describe ---

type sourceInputArgs struct {
	Source   string `json:"source"`
	Filename string `json:"filename"`
	Path     string `json:"path"`
}

func (s *Server) toolDescribe(ctx context.Context, raw json.RawMessage) (any, error) {
	var args sourceInputArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	sources, fromPath, err := s.resolveInput(args.Source, args.Filename, args.Path)
	if err != nil {
		return nil, err
	}
	prepared, err := api.PrepareProgram(ctx, sources, api.ProgramLimits{})
	if err != nil {
		return nil, err
	}
	info := prepared.Info()
	if fromPath {
		if err := s.verifyDocumentsWithinRoot(info, sources[0].Name); err != nil {
			return nil, err
		}
	}
	if err := prepared.CheckFlowLinks(nil); err != nil {
		return nil, err
	}
	return info, nil
}
