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
	"slices"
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
	// Version is reported as the server's version: in serverInfo of
	// `initialize`, and in the _meta of stateless results.
	Version string

	// Root optionally confines file path inputs to a local directory. When
	// empty, only inline source inputs are permitted.
	Root string

	// ExecTimeout bounds execution time of dif_test and dif_trace. Defaults to
	// DefaultExecTimeout (10s) when zero or negative.
	ExecTimeout time.Duration

	// ErrLog receives diagnostic/error logs (never stdout). Defaults to io.Discard.
	ErrLog io.Writer

	// The runtime of a running service, for the runtime tools; each is
	// optional, and without it its tools are not registered, so the tools a
	// server lists are fixed when New returns. Flows registers
	// dif_runtime_status and dif_flow_get, Errors dif_errors (and the recent
	// errors of dif_flow_get), History dif_history.
	Flows   FlowReader
	Errors  ErrorReader
	History HistorySearcher

	// Operator changes the flows of a gateway: it registers dif_flow_install,
	// dif_flow_control and dif_flow_uninstall. Optional, as the readers are;
	// a read-only endpoint, and one of a service that does not install flows,
	// leaves it nil.
	Operator FlowOperator
}

// Server is a DIF Model Context Protocol server. It keeps no state between
// requests and is safe for concurrent use once New returns.
type Server struct {
	version      string
	root         string
	rootReal     string
	execTimeout  time.Duration
	errLog       io.Writer
	tools        toolRegistry
	instructions string // what a model reads about the server

	flows           FlowReader
	errors          ErrorReader
	history         HistorySearcher
	historyDeadline time.Duration
	operator        FlowOperator
}

// New validates cfg and constructs a Server with its tools registered.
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

	s := &Server{
		version:         version,
		root:            rootAbs,
		rootReal:        rootReal,
		execTimeout:     timeout,
		errLog:          &lockedWriter{w: errLog},
		flows:           cfg.Flows,
		errors:          cfg.Errors,
		history:         cfg.History,
		historyDeadline: HistorySearchDeadline,
		operator:        cfg.Operator,
	}
	runtime, operate := s.runtimeTools(), s.operateTools()
	for _, t := range slices.Concat(s.authoringTools(), runtime, operate) {
		if err := s.registerTool(t.def, t.run); err != nil {
			return nil, fmt.Errorf("register MCP tool: %w", err)
		}
	}
	s.instructions = instructions(runtime, operate)
	return s, nil
}

// ToolNames returns the names of the tools the server lists, in their order.
func (s *Server) ToolNames() []string {
	names := make([]string, len(s.tools.tools))
	for i, t := range s.tools.tools {
		names[i] = t.def.Name
	}
	return names
}

// Serve runs the newline-delimited JSON-RPC 2.0 loop reading requests from r
// and writing responses strictly to w until EOF, context cancellation, or a
// fatal I/O error. Each message is answered by Handle.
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

		resp, reply := s.Handle(ctx, &req, RequestInfo{})
		if !reply {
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

// Handle answers one decoded JSON-RPC message, whatever transport it came
// from. The answer depends only on the message, info and the server's fixed
// configuration: the era is decided per request and nothing is remembered.
// reply is false for a notification, which gets no response. ctx bounds the
// work, a tool call included.
func (s *Server) Handle(ctx context.Context, req *Request, info RequestInfo) (resp Response, reply bool) {
	if req.isNotification() {
		switch req.Method {
		case "notifications/initialized", "notifications/cancelled":
		default:
			fmt.Fprintf(s.errLog, "mcp: ignoring notification %q\n", req.Method)
		}
		return Response{}, false
	}
	if req.JSONRPC != JSONRPCVersion || req.Method == "" {
		return Response{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Error:   &RPCError{Code: CodeInvalidRequest, Message: "invalid JSON-RPC 2.0 request"},
		}, true
	}
	result, rpcErr := s.dispatch(ctx, req, info)
	if rpcErr != nil {
		return Response{JSONRPC: JSONRPCVersion, ID: req.ID, Error: rpcErr}, true
	}
	return Response{JSONRPC: JSONRPCVersion, ID: req.ID, Result: result}, true
}

// lockedWriter serializes writes to a log shared by concurrent requests.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
