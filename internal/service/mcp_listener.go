package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"dif/api"
	"dif/internal/mcp"
	"dif/internal/secret"
)

// MCPTokenEnv holds the bearer token of the MCP endpoint; MCPTokenEnv+"_FILE"
// names a file with it. It is never an option: with --mcp-address and without
// a token of at least mcp.MinHTTPTokenBytes the service does not start.
const MCPTokenEnv = "DIF_MCP_TOKEN"

// mcpPath is the one path of the MCP listener; every other path is 404.
const mcpPath = "/mcp"

// mcpEndpoint is the MCP endpoint of a running service: its handler, and
// once listening its server and the goroutine that serves it.
type mcpEndpoint struct {
	handler http.Handler
	tools   int
	srv     *http.Server
	served  chan struct{} // closed when the serving goroutine returned
}

// mcpSetup builds the MCP endpoint of --mcp-address, or returns nil without
// one. It reads the token, and fails without a valid one, before any listener
// is bound or flow started; the error names the variable, never a value. The
// endpoint lists dif_history only when runtime keeps a message history, which
// does not change while the service runs.
func (s *Service) mcpSetup(runtime *api.Runtime) (*mcpEndpoint, error) {
	if s.options.MCPAddress == "" {
		return nil, nil
	}
	token, given, err := secret.Env(MCPTokenEnv)
	if err != nil {
		return nil, fmt.Errorf("mcp: %w", err)
	}
	if !given || token == "" {
		return nil, fmt.Errorf("mcp: --mcp-address needs a bearer token: set %s or %s_FILE to at least %d bytes", MCPTokenEnv, MCPTokenEnv, mcp.MinHTTPTokenBytes)
	}
	reader := mcpRuntime{s}
	cfg := mcp.Config{Version: s.options.Version, Flows: reader, Errors: reader}
	if runtime.History() != nil {
		cfg.History = mcpHistory{s}
	}
	server, err := mcp.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("mcp: %w", err)
	}
	handler, err := mcp.NewHTTPHandler(server, mcp.HTTPConfig{
		Token:          token,
		AllowedOrigins: s.options.MCPAllowedOrigins,
		MaxBodyBytes:   s.options.MaxBytes,
		Logger:         s.logger,
		Stopping:       s.isStopping,
	})
	if err != nil {
		return nil, fmt.Errorf("mcp endpoint: %w; the token comes from %s or %s_FILE", err, MCPTokenEnv, MCPTokenEnv)
	}
	mux := http.NewServeMux()
	mux.Handle(mcpPath, handler) // any method: the handler answers 405 itself
	return &mcpEndpoint{handler: mux, tools: len(server.ToolNames())}, nil
}

// listenMCP binds the MCP listener of e, if there is one, and serves it; a
// listener that fails sends on failures. It is bound before any flow starts,
// so that a taken port fails startup, and tools answer while the service is
// still starting.
func (s *Service) listenMCP(ctx context.Context, e *mcpEndpoint, failures chan<- error) error {
	if e == nil {
		return nil
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.options.MCPAddress)
	if err != nil {
		return fmt.Errorf("mcp listener: %w", err)
	}
	s.mu.Lock()
	s.mcpAddr = ln.Addr()
	s.mu.Unlock()
	// A slow upload holds a slot of the endpoint's concurrency cap until
	// ReadTimeout; writes may last as long as a management request of the
	// gateway does.
	e.srv = &http.Server{Handler: e.handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: s.managementWriteTimeout(), IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	e.served = make(chan struct{})
	go func() {
		defer close(e.served)
		if err := e.srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error("mcp listener failed", "error", err.Error())
			failures <- errors.New("mcp listener failed")
		}
	}()
	s.logger.Info("mcp listener started", "address", ln.Addr().String(), "allowed_origins", len(s.options.MCPAllowedOrigins), "tools", e.tools)
	return nil
}

// shutdown begins to shut the listener of e down within ctx: it closes now,
// and requests on connections still open get 503 from the handler. The
// function it returns waits for that, closes what is still open at the
// deadline and joins the serving goroutine. Without a listener both do
// nothing.
func (e *mcpEndpoint) shutdown(ctx context.Context) (wait func() error) {
	if e == nil || e.srv == nil {
		return func() error { return nil }
	}
	done := make(chan error, 1)
	go func() { done <- e.srv.Shutdown(ctx) }()
	return func() error {
		err := <-done
		if err != nil {
			e.srv.Close()
		}
		<-e.served
		return err
	}
}

// MCPAddr returns the address the MCP endpoint listens on, or nil when it
// does not (yet).
func (s *Service) MCPAddr() net.Addr {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.mcpAddr
}

// isStopping reports whether the service drains.
func (s *Service) isStopping() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.stopping
}
