package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"dif/internal/gateway"
	"dif/internal/secret"
)

// The environment variables of the gateway's logins; each also with a _FILE
// companion that names a file holding the value.
const (
	// GatewayUsernameEnv is the user name of POST /api/authenticate; admin
	// when unset.
	GatewayUsernameEnv = "DIF_GATEWAY_USERNAME"
	// GatewayPasswordEnv is its password; without it that login always fails.
	GatewayPasswordEnv = "DIF_GATEWAY_PASSWORD"
	// GatewaySecretEnv is the key tokens are signed with, at least
	// gatewaySecretMin bytes; without it a random key per process.
	GatewaySecretEnv = "DIF_GATEWAY_SECRET"
)

const (
	gatewaySecretMin   = 32
	gatewayLoginMax    = 64 << 10 // body of a login
	gatewayTokenTTL    = 24 * time.Hour
	gatewayRememberTTL = 30 * 24 * time.Hour
	gatewayDefaultUser = "admin"
)

// gatewayLogins are the routes that need no token, always.
var gatewayLogins = []string{"POST /api/authenticate", "GET /api/db/authenticate"}

// gatewayAuth is what the logins and the token check of the gateway know.
type gatewayAuth struct {
	username, password string         // of the API login; password "": it always fails
	key                []byte         // signs and verifies every token
	users              *gateway.Users // of the database login; nil: it always fails
	public             *http.ServeMux // the requests that need no token
}

// gatewayIdentity is who a request of the gateway is authenticated as.
type gatewayIdentity struct {
	Name        string   // the user name, or the email of a database login
	Authorities []string // such as ROLE_ADMIN, ROLE_USER
}

type gatewayIdentityKey struct{}

// gatewayUser returns who r is authenticated as; ok false for a request that
// needs no token and carried none.
func gatewayUser(r *http.Request) (id gatewayIdentity, ok bool) {
	id, ok = r.Context().Value(gatewayIdentityKey{}).(gatewayIdentity)
	return
}

// gatewaySetup reads the logins of the gateway from the environment and the
// users file. It fails on a signing key that is too short, a _FILE that does
// not read or a users file that does not.
func (s *Service) gatewaySetup() (*gatewayAuth, error) {
	username, _, err := secret.Env(GatewayUsernameEnv)
	if err != nil {
		return nil, fmt.Errorf("gateway: %w", err)
	}
	if username == "" {
		username = gatewayDefaultUser
	}
	password, _, err := secret.Env(GatewayPasswordEnv)
	if err != nil {
		return nil, fmt.Errorf("gateway: %w", err)
	}
	key, given, err := secret.Env(GatewaySecretEnv)
	if err != nil {
		return nil, fmt.Errorf("gateway: %w", err)
	}
	a := &gatewayAuth{username: username, password: password, key: []byte(key)}
	if !given {
		a.key = make([]byte, 64)
		rand.Read(a.key)
	} else if len(a.key) < gatewaySecretMin {
		return nil, fmt.Errorf("gateway: %s must be at least %d bytes", GatewaySecretEnv, gatewaySecretMin)
	}
	if path := s.options.GatewayUsers; path != "" {
		if a.users, err = gateway.Open(path); err != nil {
			return nil, fmt.Errorf("gateway: %w", err)
		}
		a.users.Report = func(n int, err error) {
			if err != nil {
				s.logger.Warn("gateway users file not reloaded: the previous users stay", "error", err.Error())
				return
			}
			s.logger.Info("gateway users file reloaded", "users", n)
		}
	}
	if a.public, err = gatewayPublicMux(s.options.GatewayPublic); err != nil {
		return nil, err
	}
	return a, nil
}

// gatewayPublicMux returns a mux with the patterns of --gateway-public, to
// ask whether a request needs a token. An invalid pattern is an error, never
// a panic.
func gatewayPublicMux(patterns []string) (*http.ServeMux, error) {
	mux := http.NewServeMux()
	for _, p := range patterns {
		fields := strings.Fields(p)
		if len(fields) != 2 || !slices.Contains([]string{"GET", "HEAD", "POST", "PUT", "DELETE", "PATCH", "OPTIONS"}, fields[0]) || !strings.HasPrefix(fields[1], "/api/") {
			return nil, fmt.Errorf(`gateway-public %q must be a method and a path under /api/, such as "GET /api/integration/stats/flows"`, p)
		}
		pattern := fields[0] + " " + fields[1]
		if slices.Contains(gatewayLogins, pattern) {
			continue
		}
		if err := handle(mux, pattern); err != nil {
			return nil, fmt.Errorf("gateway-public %q: %v", p, err)
		}
	}
	return mux, nil
}

var registeredAt = regexp.MustCompile(` \(registered at [^)]*\)`)

// handle registers pattern on mux, and returns the panic of a pattern the mux
// refuses as an error.
func handle(mux *http.ServeMux, pattern string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			// Where the mux registered a pattern is of no use to whoever
			// configured it.
			err = errors.New(registeredAt.ReplaceAllString(fmt.Sprint(r), ""))
		}
	}()
	mux.HandleFunc(pattern, http.NotFound)
	return nil
}

// GatewayAddr returns the address the management API of gateway mode
// listens on, or nil when it does not (yet).
func (s *Service) GatewayAddr() net.Addr {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.gatewayAddr
}

// gatewayServer returns the server of the management API.
func (s *Service) gatewayServer() *http.Server {
	return &http.Server{Handler: s.GatewayHandler(), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: s.managementWriteTimeout(), IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
}

// managementWriteTimeout bounds the writes of a listener that manages flows:
// they may last an install, a build and a start and the stop of the flow it
// replaces.
func (s *Service) managementWriteTimeout() time.Duration {
	return duration(s.options.StartupTimeout) + duration(s.options.ShutdownTimeout) + 10*time.Second
}

// GatewayHandler is the management API of gateway mode, compatible with the
// one of the Assimbly gateway. Every route is behind gatewayMiddleware.
func (s *Service) GatewayHandler() http.Handler { return s.gatewayHandler() }

// gatewayHandler is GatewayHandler with the routes of extra registered too,
// behind the same middleware.
func (s *Service) gatewayHandler(extra ...func(*http.ServeMux)) http.Handler {
	s.mu.RLock()
	auth := s.auth
	s.mu.RUnlock()
	if auth == nil {
		// Not in gateway mode, or not running: no login succeeds and no
		// token verifies.
		auth = &gatewayAuth{}
		auth.public, _ = gatewayPublicMux(nil)
	}
	mux := http.NewServeMux()
	s.gatewayRoutes(mux, auth)
	for _, f := range extra {
		f(mux)
	}
	return s.gatewayMiddleware(auth, mux)
}

// gatewayRoutes registers every route of the management API. A group of
// routes is a method that takes the mux, called from here; whatever it
// registers is behind gatewayMiddleware.
func (s *Service) gatewayRoutes(mux *http.ServeMux, auth *gatewayAuth) {
	s.gatewayLoginRoutes(mux, auth)
	s.gatewayFlowRoutes(mux)
	s.gatewayStatsRoutes(mux)
	s.gatewayCollectorsRoutes(mux)
	// The description of the API and the page to try it out on: outside
	// /api/, so without a token, as a browser asks for them.
	mux.HandleFunc("GET /openapi.json", gateway.ServeOpenAPI)
	mux.HandleFunc("GET /docs", gateway.ServeDocs)
}

// gatewayMiddleware answers 401 to a request under /api/ without a valid
// token, unless it is a login or matches --gateway-public; it does so before
// any body is read and before routing can tell whether the path exists. It
// caps request bodies, keeps answers out of caches and puts the identity of
// a token in the request context (see gatewayUser).
func (s *Service) gatewayMiddleware(auth *gatewayAuth, next http.Handler) http.Handler {
	maxBytes := s.options.MaxBytes
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		s.mu.RLock()
		stopping := s.stopping
		s.mu.RUnlock()
		if stopping {
			http.Error(w, "the service is stopping", http.StatusServiceUnavailable)
			return
		}
		limit := maxBytes
		if r.URL.Path == "/api/authenticate" || r.URL.Path == "/api/db/authenticate" {
			limit = gatewayLoginMax
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/api" {
			if !auth.isPublic(r) {
				id, ok := auth.identify(r)
				if !ok {
					gatewayUnauthorized(w)
					return
				}
				r = r.WithContext(context.WithValue(r.Context(), gatewayIdentityKey{}, id))
			} else if id, ok := auth.identify(r); ok {
				r = r.WithContext(context.WithValue(r.Context(), gatewayIdentityKey{}, id))
			}
		}
		next.ServeHTTP(w, r)
	})
}

// isPublic reports whether r needs no token: a login, or a request that
// matches a pattern of --gateway-public.
func (a *gatewayAuth) isPublic(r *http.Request) bool {
	switch r.URL.Path {
	case "/api/authenticate":
		return r.Method == http.MethodPost
	case "/api/db/authenticate":
		return r.Method == http.MethodGet || r.Method == http.MethodHead
	}
	_, pattern := a.public.Handler(r)
	return pattern != ""
}

// gatewayUnauthorized answers a request without a valid token, never saying
// what was wrong with it.
func gatewayUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	http.Error(w, "authentication required", http.StatusUnauthorized)
}

// identify verifies the token of r, raw or after "Bearer ", whichever login
// issued it.
func (a *gatewayAuth) identify(r *http.Request) (gatewayIdentity, bool) {
	token := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(token) >= 7 && strings.EqualFold(token[:7], "bearer ") {
		token = strings.TrimSpace(token[7:])
	}
	if token == "" {
		return gatewayIdentity{}, false
	}
	claims, err := gateway.Verify(token, a.key, time.Now())
	if err != nil {
		return gatewayIdentity{}, false
	}
	if authorities, ok := claims["auth"].(string); ok {
		if name := claims.String("sub"); name != "" {
			return gatewayIdentity{Name: name, Authorities: strings.Fields(authorities)}, true
		}
		return gatewayIdentity{}, false
	}
	if name := claims.String("name"); name != "" {
		return gatewayIdentity{Name: name, Authorities: []string{"ROLE_USER"}}, true
	}
	return gatewayIdentity{}, false
}

// readGatewayBody reads the body of a gateway request, which the middleware
// caps. status is 0 when it read, else what to answer: 413 for a body over
// the cap, 400 for one that did not read.
func readGatewayBody(r *http.Request) (body []byte, status int) {
	body, err := io.ReadAll(r.Body)
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return nil, http.StatusRequestEntityTooLarge
	case err != nil:
		return nil, http.StatusBadRequest
	}
	return body, 0
}

func (s *Service) gatewayLoginRoutes(mux *http.ServeMux, auth *gatewayAuth) {
	mux.HandleFunc("POST /api/authenticate", func(w http.ResponseWriter, r *http.Request) { s.serveAPILogin(w, r, auth) })
	mux.HandleFunc("GET /api/db/authenticate", func(w http.ResponseWriter, r *http.Request) { s.serveDBLogin(w, r, auth) })
	mux.HandleFunc("GET /api/authenticate", func(w http.ResponseWriter, r *http.Request) {
		id, ok := gatewayUser(r)
		if !ok {
			gatewayUnauthorized(w)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, id.Name)
	})
	mux.HandleFunc("GET /api/account", func(w http.ResponseWriter, r *http.Request) {
		id, ok := gatewayUser(r)
		if !ok {
			gatewayUnauthorized(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(struct {
			Login       string   `json:"login"`
			Authorities []string `json:"authorities"`
			Activated   bool     `json:"activated"`
		}{id.Name, id.Authorities, true})
	})
}

// writeProblem answers with a problem in the JSON shape of the gateway.
func writeProblem(w http.ResponseWriter, status int, title, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(struct {
		Title  string `json:"title"`
		Status int    `json:"status"`
		Detail string `json:"detail"`
	}{title, status, detail})
}

// equal compares two secrets in constant time, their lengths included.
func equal(a, b string) int {
	ha, hb := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:])
}

// logName shortens a user name a client sent, for the log.
func logName(name string) string {
	if len(name) > 100 {
		name = name[:100]
	}
	return name
}

// serveAPILogin answers POST /api/authenticate: the user name and password
// of the environment in, an HS512 token out.
func (s *Service) serveAPILogin(w http.ResponseWriter, r *http.Request, auth *gatewayAuth) {
	body, status := readGatewayBody(r)
	if status != 0 {
		writeProblem(w, status, http.StatusText(status), "the body must be a JSON object of at most 64 KiB")
		return
	}
	var login struct {
		Username   *string `json:"username"`
		Password   *string `json:"password"`
		RememberMe bool    `json:"rememberMe"`
	}
	d := json.NewDecoder(bytes.NewReader(body))
	if trimmed := bytes.TrimSpace(body); len(trimmed) == 0 || trimmed[0] != '{' || d.Decode(&login) != nil || d.Decode(new(any)) != io.EOF ||
		login.Username == nil || login.Password == nil {
		writeProblem(w, http.StatusBadRequest, "Bad Request", `the body must be {"username","password","rememberMe"}`)
		return
	}
	username, password := *login.Username, *login.Password
	if n := utf8.RuneCountInString(username); n < 1 || n > 50 {
		writeProblem(w, http.StatusBadRequest, "Bad Request", "username must have 1 to 50 characters")
		return
	}
	if n := utf8.RuneCountInString(password); n < 4 || n > 100 {
		writeProblem(w, http.StatusBadRequest, "Bad Request", "password must have 4 to 100 characters")
		return
	}
	match := equal(username, auth.username) & equal(password, auth.password)
	if match != 1 || auth.password == "" {
		s.logger.Warn("gateway login failed", "login", "api", "user", logName(username), "remote", r.RemoteAddr)
		writeProblem(w, http.StatusUnauthorized, "Unauthorized", "Bad credentials")
		return
	}
	now := time.Now()
	ttl := gatewayTokenTTL
	if login.RememberMe {
		ttl = gatewayRememberTTL
	}
	token, err := gateway.Sign("HS512", auth.key, map[string]any{"sub": auth.username, "auth": "ROLE_ADMIN ROLE_USER", "iat": now.Unix(), "exp": now.Add(ttl).Unix()})
	if err != nil {
		http.Error(w, "cannot issue a token", http.StatusInternalServerError)
		return
	}
	s.logger.Info("gateway login", "login", "api", "user", auth.username, "remote", r.RemoteAddr)
	w.Header().Set("Authorization", "Bearer "+token)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(struct {
		IDToken string `json:"id_token"`
	}{token})
}

// serveDBLogin answers GET /api/db/authenticate, the login of the Fluxygen
// app: Authorization is base64 of email:passwordDigest, checked against the
// users file; an HS256 token out as plain text.
func (s *Service) serveDBLogin(w http.ResponseWriter, r *http.Request, auth *gatewayAuth) {
	fail := func(email string) {
		s.logger.Warn("gateway login failed", "login", "db", "user", logName(email), "remote", r.RemoteAddr)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, "Invalid authentication")
	}
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("db")), "mongo") {
		fail("")
		return
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(r.Header.Get("Authorization")))
	if err != nil {
		fail("")
		return
	}
	parts := strings.Split(string(decoded), ":")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		fail("")
		return
	}
	email, digest := parts[0], parts[1]
	if auth.users == nil || !auth.users.Check(email, digest) {
		fail(email)
		return
	}
	token, err := gateway.Sign("HS256", auth.key, map[string]any{"sub": randomAlnum(10), "name": email, "scope": "role", "exp": time.Now().Add(gatewayTokenTTL).Unix()})
	if err != nil {
		http.Error(w, "cannot issue a token", http.StatusInternalServerError)
		return
	}
	s.logger.Info("gateway login", "login", "db", "user", email, "remote", r.RemoteAddr)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	io.WriteString(w, token)
}

const alphanumerics = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// randomAlnum returns n random alphanumeric characters.
func randomAlnum(n int) string {
	out := make([]byte, 0, n)
	var buf [32]byte
	for len(out) < n {
		rand.Read(buf[:])
		for _, b := range buf {
			// 248 is the largest multiple of 62 below 256: no bias.
			if b < 248 && len(out) < n {
				out = append(out, alphanumerics[b%62])
			}
		}
	}
	return string(out)
}
