package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// toolHandler runs one tool call on its raw arguments. A returned error
// becomes a tool execution error (isError), which the model can read and act
// on; it never becomes a protocol error.
type toolHandler func(ctx context.Context, args json.RawMessage) (any, error)

// registeredTool is a tool definition with the handler that runs it.
type registeredTool struct {
	def Tool
	run toolHandler
}

// toolRegistry holds the tools of one server in registration order. It is
// filled while New builds the server and only read afterwards, so concurrent
// requests read it without a lock.
type toolRegistry struct {
	tools  []registeredTool
	byName map[string]int
}

// registerTool adds a tool to the server. Call it only while New builds the
// server, never once it serves requests. It refuses a tool without a name,
// title, annotations, handler or object input schema, and a duplicate name.
func (s *Server) registerTool(def Tool, run toolHandler) error {
	switch {
	case strings.TrimSpace(def.Name) == "":
		return errors.New("tool without a name")
	case strings.TrimSpace(def.Title) == "":
		return fmt.Errorf("tool %q has no title", def.Name)
	case def.Annotations == nil:
		return fmt.Errorf("tool %q has no annotations", def.Name)
	case def.InputSchema["type"] != "object":
		return fmt.Errorf("tool %q: input schema type must be object", def.Name)
	case run == nil:
		return fmt.Errorf("tool %q has no handler", def.Name)
	}
	r := &s.tools
	if _, dup := r.byName[def.Name]; dup {
		return fmt.Errorf("tool %q registered twice", def.Name)
	}
	if r.byName == nil {
		r.byName = map[string]int{}
	}
	r.byName[def.Name] = len(r.tools)
	r.tools = append(r.tools, registeredTool{def: def, run: run})
	return nil
}

// definitions returns the tool definitions in registration order.
func (r *toolRegistry) definitions() []Tool {
	defs := make([]Tool, len(r.tools))
	for i, t := range r.tools {
		defs[i] = t.def
	}
	return defs
}

// lookup returns the tool registered under name.
func (r *toolRegistry) lookup(name string) (registeredTool, bool) {
	i, ok := r.byName[name]
	if !ok {
		return registeredTool{}, false
	}
	return r.tools[i], true
}

// withoutContext adapts a handler that needs no context.
func withoutContext(run func(json.RawMessage) (any, error)) toolHandler {
	return func(_ context.Context, args json.RawMessage) (any, error) {
		return run(args)
	}
}

// readOnlyLocal returns the annotations of a tool that changes nothing and
// reaches nothing outside this process except, with --root, local files.
func readOnlyLocal() *ToolAnnotations {
	return &ToolAnnotations{ReadOnlyHint: true, DestructiveHint: false, IdempotentHint: true, OpenWorldHint: false}
}
