package mcp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"dif/api"
	"dif/internal/diagram"
	"dif/internal/dilformat"
	"dif/internal/transpile/camel"
)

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
