package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"dif/api"
	"dif/internal/diagram"
	"dif/internal/transpile/camel"
	stepdef "dif/steps/definition"
)

// authoringTools returns the ten authoring tools in their listing order. All
// are read-only and closed-world: they compile, check and run programs in an
// empty sandbox inside this process and, with --root, read local files only.
func (s *Server) authoringTools() []registeredTool {
	return []registeredTool{
		{def: Tool{
			Name:        "dif_catalog_list",
			Title:       "List DIF steps",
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
			Annotations: readOnlyLocal(),
		}, run: withoutContext(s.toolCatalogList)},
		{def: Tool{
			Name:        "dif_catalog_get",
			Title:       "Get a DIF step specification",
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
			Annotations: readOnlyLocal(),
		}, run: withoutContext(s.toolCatalogGet)},
		{def: Tool{
			Name:        "dif_validate",
			Title:       "Validate a DIF program",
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
			Annotations: readOnlyLocal(),
		}, run: s.toolValidate},
		{def: Tool{
			Name:        "dif_explain",
			Title:       "Explain a DIF diagnostic code",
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
			Annotations: readOnlyLocal(),
		}, run: withoutContext(s.toolExplain)},
		{def: Tool{
			Name:        "dif_describe",
			Title:       "Describe a DIF program",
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
			Annotations: readOnlyLocal(),
		}, run: s.toolDescribe},
		{def: Tool{
			Name:        "dif_diagram",
			Title:       "Draw a DIF program as a diagram",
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
			Annotations: readOnlyLocal(),
		}, run: s.toolDiagram},
		{def: Tool{
			Name:        "dif_test",
			Title:       "Run the tests of a DIF document",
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
			Annotations: readOnlyLocal(),
		}, run: s.toolTest},
		{def: Tool{
			Name:        "dif_trace",
			Title:       "Trace a message through a DIF flow",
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
			Annotations: readOnlyLocal(),
		}, run: s.toolTrace},
		{def: Tool{
			Name:        "dif_convert",
			Title:       "Convert a DIF document between formats",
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
			Annotations: readOnlyLocal(),
		}, run: withoutContext(s.toolConvert)},
		{def: Tool{
			Name:        "dif_export",
			Title:       "Export DIF flows to Apache Camel",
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
			Annotations: readOnlyLocal(),
		}, run: s.toolExport},
	}
}

// callTool runs the registered tool name. An unknown tool is a protocol error
// (CodeInvalidParams); a failing tool, invalid arguments included, is a tool
// execution error the model can read.
func (s *Server) callTool(ctx context.Context, name string, rawArgs json.RawMessage) (ToolCallResult, *RPCError) {
	tool, ok := s.tools.lookup(name)
	if !ok {
		return ToolCallResult{}, invalidParams(fmt.Sprintf("unknown tool: %s", name))
	}
	payload, err := tool.run(ctx, rawArgs)
	if failed := (*toolFailure)(nil); errors.As(err, &failed) {
		res := toolJSONResult(failed.answer)
		res.IsError = true
		return res, nil
	}
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(payload), nil
}

// toolFailure is the error of a tool whose failure has an answer a model
// needs to act on, such as the diagnostics of an install: the call is a tool
// error (isError) that carries answer as structuredContent and as text, like
// a successful one. A plain error carries its text only.
type toolFailure struct {
	answer any
	err    error
}

// failWith returns the error of a failed call that answers answer.
func failWith(answer any, err error) error { return &toolFailure{answer: answer, err: err} }

func (f *toolFailure) Error() string { return f.err.Error() }
func (f *toolFailure) Unwrap() error { return f.err }

// toolJSONResult answers v as JSON text and, when v is a JSON object, also as
// structuredContent: the handshake revisions that know structuredContent
// accept only an object there.
func toolJSONResult(v any) ToolCallResult {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return toolErrorResult(err)
	}
	text := strings.TrimRight(buf.String(), "\n")
	res := ToolCallResult{
		Content: []ContentBlock{{
			Type: "text",
			Text: text,
		}},
	}
	if strings.HasPrefix(text, "{") {
		res.StructuredContent = json.RawMessage(text)
	}
	return res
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
