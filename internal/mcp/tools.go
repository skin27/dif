package mcp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"dif/api"
	"dif/engine"
	flowimpl "dif/flows/impl"
	"dif/internal/catalogdocs"
	"dif/internal/diagram"
	"dif/internal/dilformat"
	"dif/internal/suggest"
	"dif/internal/transpile/camel"
	"dif/message"
	stepdef "dif/steps/definition"
)

func (s *Server) toolDefinitions() []Tool {
	return []Tool{
		{
			Name:        "dif_catalog_list",
			Description: "List DIF steps filtered by tier (core or extended), kind (source, action, router, sink), or search query.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"tier": map[string]any{
						"type":        "string",
						"enum":        []string{api.TierCore, api.TierExtended},
						"description": "Filter by step tier: core (recommended starting set) or extended.",
					},
					"kind": map[string]any{
						"type":        "string",
						"enum":        []string{stepdef.Source, stepdef.Action, stepdef.Router, stepdef.Sink},
						"description": "Filter by step kind.",
					},
					"query": map[string]any{
						"type":        "string",
						"description": "Case-insensitive substring search across step name, pattern, title, description, and aliases.",
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "dif_catalog_get",
			Description: "Return the full JSON specification for a DIF step across all its kinds, including options, exchanges, capabilities, connections, static effect, and runnable .dil examples.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Registered step name (e.g. content, rest, https, setbody).",
					},
				},
				"required":             []string{"name"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "dif_validate",
			Description: "Validate inline .dil, DIL JSON, YAML, or XML source (or a file under --root) with schema validation, static flowcheck analysis, link checking, and optional capability policy enforcement.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"source": map[string]any{
						"type":        "string",
						"description": "Inline .dil text, DIL JSON, YAML, or XML document content.",
					},
					"filename": map[string]any{
						"type":        "string",
						"description": "Optional diagnostic filename label for inline source (e.g. orders.dil, orders.yaml, orders.xml).",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "Relative or absolute file path inside the configured --root directory.",
					},
					"strict": map[string]any{
						"type":        "boolean",
						"description": "Treat static check warnings as validation failures.",
					},
					"allowNet": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Capability policy net.connect grants (e.g. api.example.com:443).",
					},
					"allowListen": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Capability policy net.listen grants (e.g. 0.0.0.0:9002).",
					},
					"allowFsRead": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Capability policy fs.read grants.",
					},
					"allowFsWrite": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Capability policy fs.write grants.",
					},
					"allowEnv": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Capability policy env variable grants.",
					},
					"sandbox": map[string]any{
						"type":        "boolean",
						"description": "Enforce an empty capability policy (deny all external capabilities not explicitly granted).",
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "dif_explain",
			Description: "Explain a DIF validation diagnostic code and how to fix it, or list all known diagnostic codes when code is omitted.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"code": map[string]any{
						"type":        "string",
						"description": "Diagnostic code (e.g. body-mismatch, unknown-option, header-leak). Omit to list all codes.",
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "dif_describe",
			Description: "Return the structural description, links, error handlers, required configuration, and capability manifest of a DIF program without exposing option or secret values.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"source": map[string]any{
						"type":        "string",
						"description": "Inline .dil text, DIL JSON, YAML, or XML document content.",
					},
					"filename": map[string]any{
						"type":        "string",
						"description": "Optional diagnostic filename label for inline source.",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "Relative or absolute file path inside the configured --root directory.",
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "dif_diagram",
			Description: "Draw a DIF program as a Mermaid flowchart: the steps of its flows with their links and error routes (level step), or its flows with the links between them (level flow). Built from the model of dif_describe: option values, expressions, URI paths, channel names and file paths are never shown.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"source": map[string]any{
						"type":        "string",
						"description": "Inline .dil text, DIL JSON, YAML, or XML document content.",
					},
					"filename": map[string]any{
						"type":        "string",
						"description": "Optional diagnostic filename label for inline source.",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "Relative or absolute file path inside the configured --root directory.",
					},
					"level": map[string]any{
						"type":        "string",
						"enum":        []string{diagram.LevelStep, diagram.LevelFlow},
						"description": "What to draw: step (the default), the steps of each flow; or flow, the flows of the program and the links between them.",
					},
					"flow": map[string]any{
						"type":        "string",
						"description": "Flow ID to draw at the step level when the document defines multiple flows.",
					},
					"format": map[string]any{
						"type":        "string",
						"enum":        []string{diagram.FormatMermaid, diagram.FormatMarkdown},
						"description": "mermaid (the default): one flowchart; markdown: a heading and a mermaid code block per flow.",
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "dif_test",
			Description: "Run declarative test blocks in a DIF document hermetically under an empty capability sandbox with a bounded timeout.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"source": map[string]any{
						"type":        "string",
						"description": "Inline .dil text, DIL JSON, YAML, or XML document containing test declarations.",
					},
					"filename": map[string]any{
						"type":        "string",
						"description": "Optional diagnostic filename label for inline source.",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "Relative or absolute file path inside the configured --root directory.",
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "dif_trace",
			Description: "Trace a single message through a flow strictly hermetically under an empty capability sandbox (refusing flows with non-source external capabilities) and return step-by-step body and header diffs.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"source": map[string]any{
						"type":        "string",
						"description": "Inline .dil text, DIL JSON, YAML, or XML document content.",
					},
					"filename": map[string]any{
						"type":        "string",
						"description": "Optional diagnostic filename label for inline source.",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "Relative or absolute file path inside the configured --root directory.",
					},
					"flow": map[string]any{
						"type":        "string",
						"description": "Flow ID to trace when the document defines multiple flows.",
					},
					"body": map[string]any{
						"type":        "string",
						"description": "Optional input message body override.",
					},
					"headers": map[string]any{
						"type":                 "object",
						"additionalProperties": map[string]any{"type": "string"},
						"description":          "Optional input message headers to set.",
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "dif_convert",
			Description: "Convert a DIF document between .dil text, canonical DIL JSON, YAML, and XML.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"source": map[string]any{
						"type":        "string",
						"description": "DIL text (.dil), DIL JSON, YAML, or XML document content.",
					},
					"to": map[string]any{
						"type":        "string",
						"enum":        []string{"dil", "json", "yaml", "xml"},
						"description": "Target format (dil, json, yaml, or xml). Defaults to json for .dil input and dil for json/yaml/xml input.",
					},
				},
				"required":             []string{"source"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "dif_export",
			Description: "Transpile validated DIF flows (.dil, JSON, YAML, or XML, inline or under --root) to portable Apache Camel 4 YAML DSL or Camel XML DSL without constructing processors or decrypting ENC(...) secrets. Sensitive options are emitted as Camel property placeholders with structured warnings.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"source": map[string]any{
						"type":        "string",
						"description": "Inline .dil text, DIL JSON, YAML, or XML document content.",
					},
					"filename": map[string]any{
						"type":        "string",
						"description": "Optional diagnostic filename label for inline source.",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "Relative or absolute file path inside the configured --root directory.",
					},
					"to": map[string]any{
						"type":        "string",
						"enum":        []string{camel.FormatYAML, camel.FormatXML},
						"description": "Target format: camel-yaml (default) or camel-xml.",
					},
					"flow": map[string]any{
						"type":        "string",
						"description": "Optional flow ID to export when the document defines multiple flows.",
					},
					"queueScheme": map[string]any{
						"type":        "string",
						"enum":        []string{camel.QueueSchemeSEDA, camel.QueueSchemeJMS, camel.QueueSchemeActiveMQ},
						"description": "Camel component scheme for queue, topic, and deadletter steps: seda (default), jms, or activemq.",
					},
					"strict": map[string]any{
						"type":        "boolean",
						"description": "Fail instead of returning partial output when any step has no direct Camel mapping.",
					},
				},
				"additionalProperties": false,
			},
		},
	}
}

func (s *Server) callTool(ctx context.Context, name string, rawArgs json.RawMessage) ToolCallResult {
	var (
		payload any
		err     error
	)
	switch name {
	case "dif_catalog_list":
		payload, err = s.toolCatalogList(rawArgs)
	case "dif_catalog_get":
		payload, err = s.toolCatalogGet(rawArgs)
	case "dif_validate":
		payload, err = s.toolValidate(ctx, rawArgs)
	case "dif_explain":
		payload, err = s.toolExplain(rawArgs)
	case "dif_describe":
		payload, err = s.toolDescribe(ctx, rawArgs)
	case "dif_diagram":
		payload, err = s.toolDiagram(ctx, rawArgs)
	case "dif_test":
		payload, err = s.toolTest(ctx, rawArgs)
	case "dif_trace":
		payload, err = s.toolTrace(ctx, rawArgs)
	case "dif_convert":
		payload, err = s.toolConvert(rawArgs)
	case "dif_export":
		payload, err = s.toolExport(ctx, rawArgs)
	default:
		return toolErrorResult(fmt.Errorf("unknown tool %q", name))
	}
	if err != nil {
		return toolErrorResult(err)
	}
	return toolJSONResult(payload)
}

func toolJSONResult(v any) ToolCallResult {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return toolErrorResult(err)
	}
	return ToolCallResult{
		Content: []ContentBlock{{
			Type: "text",
			Text: strings.TrimRight(buf.String(), "\n"),
		}},
	}
}

func toolErrorResult(err error) ToolCallResult {
	return ToolCallResult{
		Content: []ContentBlock{{
			Type: "text",
			Text: err.Error(),
		}},
		IsError: true,
	}
}

func decodeArgs(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

// --- 1. dif_catalog_list ---

type catalogListArgs struct {
	Tier  string `json:"tier"`
	Kind  string `json:"kind"`
	Query string `json:"query"`
}

type catalogListEntry struct {
	Name         string `json:"name"`
	Kind         string `json:"kind"`
	Tier         string `json:"tier"`
	Pattern      string `json:"pattern,omitempty"`
	Description  string `json:"description"`
	ExampleCount int    `json:"exampleCount"`
}

type catalogListResponse struct {
	Steps []catalogListEntry `json:"steps"`
}

func (s *Server) toolCatalogList(raw json.RawMessage) (any, error) {
	var args catalogListArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.Tier != "" && args.Tier != api.TierCore && args.Tier != api.TierExtended {
		return nil, fmt.Errorf("tier must be %q or %q, got %q", api.TierCore, api.TierExtended, args.Tier)
	}
	validKinds := []string{stepdef.Source, stepdef.Action, stepdef.Router, stepdef.Sink}
	if args.Kind != "" && !slices.Contains(validKinds, args.Kind) {
		return nil, fmt.Errorf("kind must be one of %s, got %q", strings.Join(validKinds, ", "), args.Kind)
	}

	q := strings.ToLower(strings.TrimSpace(args.Query))
	items := []catalogListEntry{}
	for _, step := range api.StepCatalog() {
		if step.AliasOf != "" {
			continue
		}
		if args.Tier != "" && step.Tier != args.Tier {
			continue
		}
		if args.Kind != "" && step.Kind != args.Kind {
			continue
		}
		if q != "" && !stepMatchesQuery(step, q) {
			continue
		}
		items = append(items, catalogListEntry{
			Name:         step.Name,
			Kind:         step.Kind,
			Tier:         step.Tier,
			Pattern:      step.Pattern,
			Description:  catalogdocs.FirstSentence(step.Description),
			ExampleCount: len(step.Examples),
		})
	}
	return catalogListResponse{Steps: items}, nil
}

func stepMatchesQuery(s api.StepInfo, q string) bool {
	if strings.Contains(strings.ToLower(s.Name), q) ||
		strings.Contains(strings.ToLower(s.Pattern), q) ||
		strings.Contains(strings.ToLower(s.Title), q) ||
		strings.Contains(strings.ToLower(s.Description), q) {
		return true
	}
	for _, a := range s.Aliases {
		if strings.Contains(strings.ToLower(a), q) {
			return true
		}
	}
	return false
}

// --- 2. dif_catalog_get ---

type catalogGetArgs struct {
	Name string `json:"name"`
}

type catalogGetResponse struct {
	Name  string         `json:"name"`
	Steps []api.StepInfo `json:"steps"`
}

func (s *Server) toolCatalogGet(raw json.RawMessage) (any, error) {
	var args catalogGetArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(args.Name)
	if name == "" {
		return nil, errors.New("name is required")
	}
	catalog := api.StepCatalog()
	var matched []api.StepInfo
	var allNames []string
	seen := map[string]bool{}
	for _, step := range catalog {
		if !seen[step.Name] {
			seen[step.Name] = true
			allNames = append(allNames, step.Name)
		}
		if step.Name == name {
			matched = append(matched, step)
		}
	}
	if len(matched) == 0 {
		msg := fmt.Sprintf("step %q not found", name)
		if hints := suggest.Closest(name, allNames, 3); len(hints) > 0 {
			msg += "; did you mean " + strings.Join(hints, " or ") + "?"
		}
		return nil, errors.New(msg)
	}
	return catalogGetResponse{Name: name, Steps: matched}, nil
}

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

// --- dif_diagram ---

type diagramArgs struct {
	Source   string `json:"source"`
	Filename string `json:"filename"`
	Path     string `json:"path"`
	Level    string `json:"level"`
	Flow     string `json:"flow"`
	Format   string `json:"format"`
}

type diagramResponse struct {
	Format   string   `json:"format"`
	Level    string   `json:"level"`
	Content  string   `json:"content"`
	Warnings []string `json:"warnings"`
}

func (s *Server) toolDiagram(ctx context.Context, raw json.RawMessage) (any, error) {
	var args diagramArgs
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
	format, level := cmp.Or(args.Format, diagram.FormatMermaid), cmp.Or(args.Level, diagram.LevelStep)
	result, err := diagram.Render(info, format, diagram.Options{Level: level, Flow: args.Flow})
	if err != nil {
		return nil, err
	}
	return diagramResponse{Format: format, Level: level, Content: result.Text, Warnings: append([]string{}, result.Warnings...)}, nil
}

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

// --- 8. dif_convert ---

type convertArgs struct {
	Source string `json:"source"`
	To     string `json:"to"`
}

type convertResponse struct {
	Format  string `json:"format"`
	Content string `json:"content"`
}

func (s *Server) toolConvert(raw json.RawMessage) (any, error) {
	var args convertArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if strings.TrimSpace(args.Source) == "" {
		return nil, errors.New("source is required")
	}
	data := []byte(args.Source)
	srcFmt := dilformat.Detect("", data)
	var dstFmt dilformat.Format
	if strings.TrimSpace(args.To) == "" {
		if srcFmt == dilformat.FormatDIL {
			dstFmt = dilformat.FormatJSON
		} else {
			dstFmt = dilformat.FormatDIL
		}
	} else {
		var ok bool
		dstFmt, ok = dilformat.ParseFormat(args.To)
		if !ok {
			return nil, fmt.Errorf("to must be \"dil\", \"json\", \"yaml\", or \"xml\", got %q", args.To)
		}
	}
	if srcFmt == dstFmt {
		return nil, fmt.Errorf("source is already DIL %s", dilformat.Label(srcFmt))
	}

	inlineName := "inline." + string(srcFmt)
	compiled, err := dilformat.ToJSON(inlineName, "", data)
	if err != nil {
		return nil, err
	}
	out, err := dilformat.FromJSON(compiled, dstFmt)
	if err != nil {
		return nil, err
	}
	return convertResponse{Format: string(dstFmt), Content: string(out)}, nil
}

// --- dif_export ---

type exportArgs struct {
	Source      string `json:"source"`
	Filename    string `json:"filename"`
	Path        string `json:"path"`
	To          string `json:"to"`
	Flow        string `json:"flow"`
	QueueScheme string `json:"queueScheme"`
	Strict      bool   `json:"strict"`
}

type exportResponse struct {
	Format   string          `json:"format"`
	Output   string          `json:"output"`
	Warnings []camel.Warning `json:"warnings"`
}

func (s *Server) toolExport(ctx context.Context, raw json.RawMessage) (any, error) {
	var args exportArgs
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
	if fromPath {
		if err := s.verifyDocumentsWithinRoot(prepared.Info(), sources[0].Name); err != nil {
			return nil, err
		}
	}
	format := cmp.Or(strings.TrimSpace(args.To), camel.FormatYAML)
	res, err := camel.ExportProgram(prepared, camel.Options{
		Format:      format,
		QueueScheme: strings.TrimSpace(args.QueueScheme),
		Flow:        strings.TrimSpace(args.Flow),
		Strict:      args.Strict,
	})
	if err != nil {
		return nil, err
	}
	warnings := res.Warnings
	if warnings == nil {
		warnings = []camel.Warning{}
	}
	return exportResponse{
		Format:   format,
		Output:   res.Text,
		Warnings: warnings,
	}, nil
}

// --- Input resolution & --root path confinement ---

func (s *Server) resolveInput(source, filename, relPath string) ([]api.ProgramSource, bool, error) {
	hasSource := source != ""
	hasPath := strings.TrimSpace(relPath) != ""
	if hasSource && hasPath {
		return nil, false, errors.New("provide either source or path, not both")
	}
	if !hasSource && !hasPath {
		return nil, false, errors.New("either source or path is required")
	}
	if hasSource {
		name := strings.TrimSpace(filename)
		if name == "" {
			switch dilformat.Detect("", []byte(source)) {
			case dilformat.FormatDIL:
				name = "inline.dil"
			case dilformat.FormatYAML:
				name = "inline.yaml"
			case dilformat.FormatXML:
				name = "inline.xml"
			default:
				name = "inline.json"
			}
		}
		return []api.ProgramSource{{Name: name, Data: []byte(source)}}, false, nil
	}

	resolved, display, err := s.resolveConfinedPath(relPath)
	if err != nil {
		return nil, false, err
	}
	if err := s.checkImportsWithinRoot(resolved, map[string]bool{}); err != nil {
		return nil, false, err
	}
	return []api.ProgramSource{{Name: display, Path: resolved}}, true, nil
}

// checkImportsWithinRoot verifies before PrepareProgram runs that no local
// import (direct or transitive) escapes the configured --root directory.
// Parse/decode errors are ignored so PrepareProgram reports normal diagnostics.
func (s *Server) checkImportsWithinRoot(realPath string, visited map[string]bool) error {
	if visited[realPath] {
		return nil
	}
	visited[realPath] = true

	f, err := os.Open(realPath)
	if err != nil {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxScannerTokenBytes+1))
	_ = f.Close()
	if err != nil || int64(len(data)) > maxScannerTokenBytes {
		return nil
	}
	compiled, err := dilformat.ToJSON(realPath, realPath, data)
	if err != nil {
		return nil
	}
	doc, err := flowimpl.DecodeDocument(compiled)
	if err != nil {
		return nil
	}
	for _, imp := range doc.Imports() {
		if strings.Contains(imp.Path, "://") || strings.HasPrefix(imp.Path, `\\`) || strings.HasPrefix(imp.Path, "//") {
			continue
		}
		candidate := imp.Path
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(filepath.Dir(realPath), candidate)
		}
		candidate = filepath.Clean(candidate)
		if !isWithinDir(s.rootReal, candidate) {
			return fmt.Errorf("import %q escapes configured --root directory", imp.Path)
		}
		if resolved, err := filepath.EvalSymlinks(candidate); err == nil {
			if !isWithinDir(s.rootReal, resolved) {
				return fmt.Errorf("import %q resolves outside configured --root directory", imp.Path)
			}
			if err := s.checkImportsWithinRoot(resolved, visited); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) resolveConfinedPath(raw string) (realPath, displayName string, err error) {
	if s.root == "" {
		return "", "", errors.New("file path inputs are disabled because --root is not enabled; pass inline source or start dif mcp with --root <dir>")
	}
	cleaned := filepath.Clean(strings.TrimSpace(raw))
	var candidate string
	if filepath.IsAbs(cleaned) {
		candidate = cleaned
	} else {
		candidate = filepath.Join(s.root, cleaned)
	}
	if !isWithinDir(s.root, candidate) {
		return "", "", fmt.Errorf("path %q escapes configured --root directory", raw)
	}
	info, err := os.Stat(candidate)
	if err != nil {
		return "", "", fmt.Errorf("cannot access %q: %w", raw, err)
	}
	if !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("path %q is not a regular file", raw)
	}
	real, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", "", fmt.Errorf("cannot resolve %q: %w", raw, err)
	}
	if !isWithinDir(s.rootReal, real) {
		return "", "", fmt.Errorf("path %q resolves outside configured --root directory", raw)
	}
	rel, err := filepath.Rel(s.rootReal, real)
	if err != nil {
		rel = filepath.Base(real)
	}
	return real, filepath.ToSlash(rel), nil
}

func (s *Server) verifyDocumentsWithinRoot(info *api.ProgramInfo, entrypointName string) error {
	if s.rootReal == "" || info == nil {
		return nil
	}
	for _, doc := range info.Documents {
		if doc.Name == entrypointName {
			continue
		}
		if !isWithinDir(s.rootReal, doc.Name) {
			return fmt.Errorf("imported document %q escapes configured --root directory", filepath.Base(doc.Name))
		}
	}
	return nil
}

// isWithinDir reports whether target lies inside (or equals) base lexically.
// Both base and target must be absolute paths.
func isWithinDir(base, target string) bool {
	rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(target))
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}
