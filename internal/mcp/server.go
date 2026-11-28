package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultExecTimeout bounds hermetic dif_test and dif_trace executions.
	DefaultExecTimeout = 10 * time.Second

	// maxScannerTokenBytes is the maximum size of a single JSON-RPC line (4 MiB).
	maxScannerTokenBytes = 4 * 1024 * 1024
)

// Config configures a DIF MCP server.
type Config struct {
	// Version is reported in serverInfo.version during MCP initialize.
	Version string

	// Root optionally confines file path inputs to a local directory. When
	// empty, only inline source inputs are permitted.
	Root string

	// ExecTimeout bounds execution time of dif_test and dif_trace. Defaults to
	// DefaultExecTimeout (10s) when zero or negative.
	ExecTimeout time.Duration

	// ErrLog receives diagnostic/error logs (never stdout). Defaults to io.Discard.
	ErrLog io.Writer
}

// Server implements the DIF Model Context Protocol server over stdio JSON-RPC 2.0.
type Server struct {
	version     string
	root        string
	rootReal    string
	execTimeout time.Duration
	errLog      io.Writer
}

// New validates cfg and constructs a Server.
func New(cfg Config) (*Server, error) {
	version := strings.TrimSpace(cfg.Version)
	if version == "" {
		version = "dev"
	}
	timeout := cfg.ExecTimeout
	if timeout <= 0 {
		timeout = DefaultExecTimeout
	}
	errLog := cfg.ErrLog
	if errLog == nil {
		errLog = io.Discard
	}

	var rootAbs, rootReal string
	if strings.TrimSpace(cfg.Root) != "" {
		abs, err := filepath.Abs(strings.TrimSpace(cfg.Root))
		if err != nil {
			return nil, fmt.Errorf("resolve --root %q: %w", cfg.Root, err)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return nil, fmt.Errorf("stat --root %q: %w", cfg.Root, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("--root %q is not a directory", cfg.Root)
		}
		real, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return nil, fmt.Errorf("resolve symlinks for --root %q: %w", cfg.Root, err)
		}
		rootAbs = filepath.Clean(abs)
		rootReal = filepath.Clean(real)
	}

	return &Server{
		version:     version,
		root:        rootAbs,
		rootReal:    rootReal,
		execTimeout: timeout,
		errLog:      errLog,
	}, nil
}

// Serve runs the newline-delimited JSON-RPC 2.0 loop reading requests from r
// and writing responses strictly to w until EOF, context cancellation, or a
// fatal I/O error.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), maxScannerTokenBytes)

	var writeMu sync.Mutex
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)

	send := func(resp Response) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return enc.Encode(resp)
	}

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}

		var req Request
		if err := json.Unmarshal(line, &req); err != nil {
			fmt.Fprintf(s.errLog, "mcp: parse error: %v\n", err)
			if werr := send(Response{
				JSONRPC: JSONRPCVersion,
				ID:      json.RawMessage("null"),
				Error:   &RPCError{Code: CodeParseError, Message: "parse error: " + err.Error()},
			}); werr != nil {
				return werr
			}
			continue
		}

		if req.JSONRPC != JSONRPCVersion || req.Method == "" {
			if req.isNotification() {
				continue
			}
			id := req.ID
			if len(id) == 0 {
				id = json.RawMessage("null")
			}
			if werr := send(Response{
				JSONRPC: JSONRPCVersion,
				ID:      id,
				Error:   &RPCError{Code: CodeInvalidRequest, Message: "invalid JSON-RPC 2.0 request"},
			}); werr != nil {
				return werr
			}
			continue
		}

		resp, shouldReply := s.handleRequest(ctx, &req)
		if !shouldReply {
			continue
		}
		if werr := send(resp); werr != nil {
			return werr
		}
	}

	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		fmt.Fprintf(s.errLog, "mcp: read error: %v\n", err)
		return err
	}
	return nil
}

func (s *Server) handleRequest(ctx context.Context, req *Request) (Response, bool) {
	// Notifications never receive a JSON-RPC response.
	if req.isNotification() {
		switch req.Method {
		case "notifications/initialized", "notifications/cancelled":
			return Response{}, false
		default:
			fmt.Fprintf(s.errLog, "mcp: ignoring notification %q\n", req.Method)
			return Response{}, false
		}
	}

	reply := func(result any) (Response, bool) {
		return Response{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Result:  result,
		}, true
	}
	fail := func(code int, msg string) (Response, bool) {
		return Response{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Error:   &RPCError{Code: code, Message: msg},
		}, true
	}

	switch req.Method {
	case "initialize":
		var params InitializeParams
		if len(bytes.TrimSpace(req.Params)) > 0 {
			if err := json.Unmarshal(req.Params, &params); err != nil {
				return fail(CodeInvalidParams, "invalid initialize params: "+err.Error())
			}
		}
		return reply(InitializeResult{
			ProtocolVersion: negotiateProtocolVersion(params.ProtocolVersion),
			Capabilities: ServerCapabilities{
				Tools:     &ToolsCapability{},
				Resources: &ResourcesCapability{},
			},
			ServerInfo: Implementation{
				Name:    "dif",
				Version: s.version,
			},
			Instructions: "DIF compiler-backed MCP server. Discover steps via dif_catalog_list/dif_catalog_get or dif://catalog/core and dif://step/<name>, read dif://language/dil for syntax, validate with dif_validate, explain codes with dif_explain, draw a program as a Mermaid flowchart with dif_diagram, and verify hermetically with dif_test and dif_trace.",
		})

	case "ping":
		return reply(struct{}{})

	case "tools/list":
		return reply(ToolsListResult{Tools: s.toolDefinitions()})

	case "tools/call":
		var params ToolCallParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return fail(CodeInvalidParams, "invalid tools/call params: "+err.Error())
		}
		if strings.TrimSpace(params.Name) == "" {
			return fail(CodeInvalidParams, "tools/call requires a non-empty tool name")
		}
		return reply(s.callTool(ctx, params.Name, params.Arguments))

	case "resources/list":
		return reply(s.listResources())

	case "resources/templates/list":
		return reply(s.listResourceTemplates())

	case "resources/read":
		var params ResourceReadParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return fail(CodeInvalidParams, "invalid resources/read params: "+err.Error())
		}
		if strings.TrimSpace(params.URI) == "" {
			return fail(CodeInvalidParams, "resources/read requires a non-empty uri")
		}
		res, rpcErr := s.readResource(params.URI)
		if rpcErr != nil {
			return Response{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Error:   rpcErr,
			}, true
		}
		return reply(res)

	default:
		return fail(CodeMethodNotFound, fmt.Sprintf("method not found: %s", req.Method))
	}
}
