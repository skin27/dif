package mcp

import (
	"context"
	"encoding/json"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestRegisteredToolsContract(t *testing.T) {
	s := newTestServer(t)
	for _, info := range []RequestInfo{{}, {ProtocolVersion: StatelessProtocolVersion}} {
		var params any
		if info.ProtocolVersion != "" {
			params = map[string]any{"_meta": statelessMeta()}
		}
		res := resultAs[ToolsListResult](t, handle(t, s, info, methodToolsList, params))
		var names []string
		for _, tool := range res.Tools {
			names = append(names, tool.Name)
			if tool.Title == "" || tool.Description == "" {
				t.Errorf("%s: title %q, description %q", tool.Name, tool.Title, tool.Description)
			}
			if a := tool.Annotations; a == nil || !a.ReadOnlyHint || a.DestructiveHint || !a.IdempotentHint || a.OpenWorldHint {
				t.Errorf("%s: annotations %+v, want read-only, not destructive, idempotent, closed world", tool.Name, a)
			}
			if tool.InputSchema["type"] != "object" || tool.InputSchema["additionalProperties"] != false {
				t.Errorf("%s: input schema %v is not a closed object", tool.Name, tool.InputSchema)
			}
		}
		want := []string{"dif_catalog_list", "dif_catalog_get", "dif_validate", "dif_explain", "dif_describe", "dif_diagram", "dif_test", "dif_trace", "dif_convert", "dif_export"}
		if !slices.Equal(names, want) {
			t.Errorf("tools = %v, want %v in that order", names, want)
		}
	}
}

func TestToolsListAnnotationsOnTheWire(t *testing.T) {
	s := newTestServer(t)
	raw := mustJSON(t, handle(t, s, RequestInfo{}, methodToolsList, nil).Result)
	// All four hints are sent, false ones included, since the defaults differ.
	for _, want := range []string{`"title":"List DIF steps"`, `"readOnlyHint":true`, `"destructiveHint":false`, `"idempotentHint":true`, `"openWorldHint":false`} {
		if !strings.Contains(raw, want) {
			t.Errorf("tools/list lacks %s", want)
		}
	}
}

func TestRegisterToolRefusesBadTools(t *testing.T) {
	run := func(context.Context, json.RawMessage) (any, error) { return struct{}{}, nil }
	closed := map[string]any{"type": "object", "additionalProperties": false}
	good := func() Tool {
		return Tool{Name: "x_tool", Title: "X", Description: "X.", InputSchema: closed, Annotations: readOnlyLocal()}
	}
	tests := []struct {
		name   string
		mutate func(*Tool)
		run    toolHandler
		want   string
	}{
		{"no name", func(d *Tool) { d.Name = " " }, run, "without a name"},
		{"no title", func(d *Tool) { d.Title = "" }, run, "no title"},
		{"no annotations", func(d *Tool) { d.Annotations = nil }, run, "no annotations"},
		{"schema not an object", func(d *Tool) { d.InputSchema = map[string]any{"type": "string"} }, run, "must be object"},
		{"no handler", func(*Tool) {}, nil, "no handler"},
		{"duplicate", func(d *Tool) { d.Name = "dif_validate" }, run, "registered twice"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t)
			def := good()
			tc.mutate(&def)
			err := s.registerTool(def, tc.run)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("registerTool = %v, want an error with %q", err, tc.want)
			}
			if got := len(s.tools.definitions()); got != 10 {
				t.Errorf("%d tools after a refused registration, want 10", got)
			}
		})
	}
	s := newTestServer(t)
	if err := s.registerTool(good(), run); err != nil {
		t.Fatalf("registerTool(good) = %v", err)
	}
	if defs := s.tools.definitions(); len(defs) != 11 || defs[10].Name != "x_tool" {
		t.Errorf("a registered tool is listed last; got %d tools", len(defs))
	}
}

// TestPackageImportsNoServiceLayer guards the architecture: the MCP server
// defines what it needs from the service as its own interfaces and never
// imports the service or the gateway.
func TestPackageImportsNoServiceLayer(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	forbidden := []string{"dif/internal/service", "dif/internal/gateway"}
	fset := token.NewFileSet()
	checked := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		checked++
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("%s: import %s: %v", name, imp.Path.Value, err)
			}
			for _, bad := range forbidden {
				if path == bad || strings.HasPrefix(path, bad+"/") {
					t.Errorf("%s imports %s", name, path)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no source files found")
	}
}
