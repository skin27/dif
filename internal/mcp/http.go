package mcp

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
)

const (
	// DefaultHTTPMaxConcurrent is the number of requests the HTTP handler
	// serves at once when HTTPConfig.MaxConcurrent is zero.
	DefaultHTTPMaxConcurrent = 8

	// MinHTTPTokenBytes is the shortest bearer token NewHTTPHandler accepts.
	MinHTTPTokenBytes = 32
)

// HTTPConfig configures the Streamable HTTP handler.
type HTTPConfig struct {
	// Token is the bearer token every request must present as
	// `Authorization: Bearer <Token>`. Required, at least MinHTTPTokenBytes of
	// visible ASCII.
	Token string

	// AllowedOrigins are the browser origins accepted, each exactly
	// scheme://host[:port], such as https://app.example. A request that carries
	// an Origin header not in this list is refused; one without Origin (a
	// non-browser client) is not. Default none.
	AllowedOrigins []string

	// MaxBodyBytes caps the size of a request body. Required, above zero.
	MaxBodyBytes int64

	// MaxConcurrent caps the requests served at once; above it a request is
	// refused with 503 at once rather than queued. Default
	// DefaultHTTPMaxConcurrent when zero.
	MaxConcurrent int

	// Logger receives one line per tool call and per refused request. Default:
	// discard.
	Logger *slog.Logger

	// Stopping, when set and returning true, makes the handler refuse every
	// request with 503, so its owner can drain without this package knowing it.
	Stopping func() bool
}

// httpHandler serves the MCP endpoint. It is immutable after
// NewHTTPHandler, so concurrent requests share it without a lock; the
// semaphore channel is its only moving part.
type httpHandler struct {
	server    *Server
	tokenHash [sha256.Size]byte
	origins   map[string]struct{}
	maxBody   int64
	slots     chan struct{}
	log       *slog.Logger
	stopping  func() bool
}

// NewHTTPHandler returns the Streamable HTTP transport of s as an
// http.Handler for one MCP endpoint, JSON responses only. It implements these
// rules of the 2026-07-28 transport, and serves the handshake revisions
// (2025-11-25 and earlier) on the same endpoint without sessions:
//
//   - Only POST is served; any other method gets 405 with `Allow: POST`. There
//     is no GET stream, no SSE response and no session: an incoming
//     Mcp-Session-Id is ignored and none is ever sent.
//   - A request whose Origin header is present and not allowed gets 403.
//   - Every request must carry `Authorization: Bearer <token>`, compared in
//     constant time before anything is read from the body; otherwise 401 with
//     `WWW-Authenticate: Bearer`.
//   - The body must be `application/json` (415), at most MaxBodyBytes (413),
//     and exactly one JSON-RPC request or notification: a batch array,
//     invalid JSON or an empty body gets 400 with a JSON-RPC error.
//   - Above MaxConcurrent requests in flight: 503 with `Retry-After: 1`. While
//     Stopping reports true: 503.
//   - A request of the stateless revision must carry MCP-Protocol-Version,
//     Mcp-Method and, for tools/call, resources/read and prompts/get, Mcp-Name
//     (plain or `=?base64?...?=`), each equal to the body: 400 with -32020
//     otherwise. In either era a header that is present must match the body.
//     A version the server lacks gets 400 with -32022.
//   - A notification that is accepted gets 202 with no body. A request gets
//     its JSON-RPC response as `application/json`, with the HTTP status of
//     httpStatus.
//   - The request's context reaches the tool: a client that disconnects
//     cancels its call.
//
// Every response carries `Cache-Control: no-store`. NewHTTPHandler refuses a
// server built with a Root: over HTTP, sources are inline only.
func NewHTTPHandler(s *Server, cfg HTTPConfig) (http.Handler, error) {
	if s == nil {
		return nil, errors.New("mcp http: nil server")
	}
	if s.root != "" {
		return nil, errors.New("mcp http: the server has a root directory; the HTTP endpoint takes inline sources only")
	}
	if err := checkToken(cfg.Token); err != nil {
		return nil, fmt.Errorf("mcp http: token: %w", err)
	}
	if cfg.MaxBodyBytes <= 0 {
		return nil, fmt.Errorf("mcp http: max body bytes must be above zero, got %d", cfg.MaxBodyBytes)
	}
	concurrent := cfg.MaxConcurrent
	switch {
	case concurrent < 0:
		return nil, fmt.Errorf("mcp http: max concurrent requests must not be negative, got %d", concurrent)
	case concurrent == 0:
		concurrent = DefaultHTTPMaxConcurrent
	}
	origins := make(map[string]struct{}, len(cfg.AllowedOrigins))
	for _, o := range cfg.AllowedOrigins {
		canon, err := canonicalOrigin(o)
		if err != nil {
			return nil, fmt.Errorf("mcp http: allowed origin %q: %w", o, err)
		}
		origins[canon] = struct{}{}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &httpHandler{
		server:    s,
		tokenHash: sha256.Sum256([]byte(cfg.Token)),
		origins:   origins,
		maxBody:   cfg.MaxBodyBytes,
		slots:     make(chan struct{}, concurrent),
		log:       logger,
		stopping:  cfg.Stopping,
	}, nil
}

// checkToken refuses a token that is short or that no header could carry.
func checkToken(token string) error {
	if len(token) < MinHTTPTokenBytes {
		return fmt.Errorf("must be at least %d bytes", MinHTTPTokenBytes)
	}
	for i := 0; i < len(token); i++ {
		if c := token[i]; c < 0x21 || c > 0x7e {
			return errors.New("must be visible ASCII without spaces")
		}
	}
	return nil
}

// ValidateOrigin reports whether o can be an allowed origin of HTTPConfig:
// exactly scheme://host[:port], with scheme http or https. It lets an owner
// refuse an origin when it reads its options, before NewHTTPHandler would.
func ValidateOrigin(o string) error {
	_, err := canonicalOrigin(o)
	return err
}

// canonicalOrigin returns o as a browser serializes an Origin header:
// lowercase scheme://host[:port], nothing else.
func canonicalOrigin(o string) (string, error) {
	u, err := url.Parse(o)
	if err != nil {
		return "", err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("scheme must be http or https")
	}
	if u.Host == "" || u.User != nil || u.Opaque != "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return "", errors.New("must be scheme://host[:port] and nothing more")
	}
	return strings.ToLower(u.Scheme + "://" + u.Host), nil
}

func (h *httpHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	if h.stopping != nil && h.stopping() {
		h.refuse(w, r, http.StatusServiceUnavailable, slog.LevelDebug, "stopping")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		h.refuse(w, r, http.StatusMethodNotAllowed, slog.LevelDebug, "method")
		return
	}
	if !h.originAllowed(r.Header.Values("Origin")) {
		h.refuse(w, r, http.StatusForbidden, slog.LevelWarn, "origin")
		return
	}
	if !h.authenticated(r.Header.Values("Authorization")) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		h.refuse(w, r, http.StatusUnauthorized, slog.LevelWarn, "authentication")
		return
	}
	if !isJSONContentType(r.Header.Get("Content-Type")) {
		h.refuse(w, r, http.StatusUnsupportedMediaType, slog.LevelDebug, "content type")
		return
	}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		w.Header().Set("Retry-After", "1")
		h.refuse(w, r, http.StatusServiceUnavailable, slog.LevelInfo, "busy")
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.maxBody))
	if err != nil {
		if maxErr := (*http.MaxBytesError)(nil); errors.As(err, &maxErr) {
			h.refuse(w, r, http.StatusRequestEntityTooLarge, slog.LevelDebug, "body too large")
			return
		}
		h.refuse(w, r, http.StatusBadRequest, slog.LevelDebug, "body unreadable")
		return
	}
	h.serveMessage(w, r, body)
}

// refuse answers a request the handler turns away before its body is
// decoded, with a short plain-text reason, and logs it at level. It logs the
// remote address only: never a header value or the body.
func (h *httpHandler) refuse(w http.ResponseWriter, r *http.Request, status int, level slog.Level, reason string) {
	h.log.Log(r.Context(), level, "mcp request refused",
		slog.Int("status", status), slog.String("reason", reason), slog.String("remote", r.RemoteAddr))
	http.Error(w, http.StatusText(status), status)
}

// originAllowed reports whether every Origin header is an allowed origin.
// No Origin header (a non-browser client) is allowed.
func (h *httpHandler) originAllowed(values []string) bool {
	for _, v := range values {
		if _, ok := h.origins[strings.ToLower(strings.TrimSpace(v))]; !ok {
			return false
		}
	}
	return true
}

// authenticated reports whether values hold exactly one credential
// `Bearer <token>`. The token is compared through its SHA-256 in constant
// time, so neither its content nor its length leaks through timing.
func (h *httpHandler) authenticated(values []string) bool {
	if len(values) != 1 {
		return false
	}
	scheme, token, found := strings.Cut(values[0], " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	got := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(got[:], h.tokenHash[:]) == 1
}

// isJSONContentType reports whether ct is application/json in UTF-8, the
// only encoding of JSON-RPC messages.
func isJSONContentType(ct string) bool {
	mediaType, params, err := mime.ParseMediaType(ct)
	if err != nil || mediaType != "application/json" {
		return false
	}
	charset, ok := params["charset"]
	return !ok || strings.EqualFold(charset, "utf-8")
}
