package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"dif/api"
	"dif/internal/diagram"
	"dif/internal/transpile/camel"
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
