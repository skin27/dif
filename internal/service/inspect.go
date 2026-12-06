package service

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"dif/internal/history"
	"dif/internal/mcp"
	"dif/internal/secret"
)

// InspectTokenEnv holds the token a client of the inspect routes must
// present; InspectTokenEnv+"_FILE" names a file with it. Without either the
// monitor has no /inspect/ routes. The token reads every recorded message,
// bodies and credentials included: it is its own permission, apart from the
// replay token, and at least mcp.MinHTTPTokenBytes long.
const InspectTokenEnv = "DIF_INSPECT_TOKEN"

// Caps of the inspect routes.
const (
	// inspectConcurrent is how many inspect requests run at a time. The
	// answer caps bound what is written, not what the reader holds while it
	// puts a message together: this cap bounds that memory.
	inspectConcurrent = 4
	// inspectBudget bounds the values of one answer: of the state and its
	// parent together.
	inspectBudget = 8 << 20
	// inspectValueBytes is how much of a text or bytes value an answer
	// sends by default; valueBytes may say between the min and max.
	inspectValueBytes    = 256 << 10
	inspectValueBytesMin = 1 << 10
	inspectValueBytesMax = 4 << 20
	// inspectTimeline is how many transitions a timeline holds when limit
	// does not say; inspectTimelineMax is the most (about 400 bytes each).
	inspectTimeline    = 1000
	inspectTimelineMax = 10000
)

// Error codes of the inspect routes.
const (
	inspectInvalid   = "invalid"
	inspectNoHistory = "no-history"
	inspectNotFound  = "not-found"
	inspectExpired   = "expired"
	inspectBusy      = "busy"
	inspectTimeout   = "timeout"
	inspectRead      = "read"
)

// inspectToken reads the inspect token from the environment: "" when none is
// configured. A token that is set but empty, or shorter than
// mcp.MinHTTPTokenBytes, is an error that names the variable, never the value.
func inspectToken() (string, error) {
	token, given, err := secret.Env(InspectTokenEnv)
	if err != nil {
		return "", fmt.Errorf("inspect: %w", err)
	}
	if !given {
		return "", nil
	}
	switch token = strings.TrimSpace(token); {
	case token == "":
		return "", fmt.Errorf("inspect: %s (or %s_FILE) is set but empty: give it a token of at least %d bytes, or unset it to leave the inspect routes out", InspectTokenEnv, InspectTokenEnv, mcp.MinHTTPTokenBytes)
	case len(token) < mcp.MinHTTPTokenBytes:
		return "", fmt.Errorf("inspect: %s (or %s_FILE) is shorter than %d bytes: it reads every recorded message, so give it a longer token", InspectTokenEnv, InspectTokenEnv, mcp.MinHTTPTokenBytes)
	}
	return token, nil
}

// inspectRoutes is the handler of everything under /inspect/: the bearer
// token, the cap on concurrent requests and the audit line in front of the
// routes themselves. It is one handler, mounted on the monitor's mux, so that
// it can be mounted on a listener of its own later.
type inspectRoutes struct {
	token   string
	logger  *slog.Logger
	history func() *history.Reader // nil when the service keeps no history
	slots   chan struct{}          // one per request that runs
	routes  *http.ServeMux
}

// inspectHandler returns the inspect routes of the service behind token.
func (s *Service) inspectHandler(token string) (*inspectRoutes, error) {
	return newInspectRoutes(token, s.logger, s.inspectHistory)
}

// newInspectRoutes returns the inspect routes behind token, on the history
// that reader returns at the time of a request. A token shorter than
// mcp.MinHTTPTokenBytes, the empty one included, is refused: "Bearer " with
// nothing after it must never pass.
func newInspectRoutes(token string, logger *slog.Logger, reader func() *history.Reader) (*inspectRoutes, error) {
	if len(token) < mcp.MinHTTPTokenBytes {
		return nil, fmt.Errorf("inspect: the token must be at least %d bytes", mcp.MinHTTPTokenBytes)
	}
	h := &inspectRoutes{token: token, logger: logger, history: reader, slots: make(chan struct{}, inspectConcurrent), routes: http.NewServeMux()}
	h.routes.HandleFunc("GET /inspect/states/{id}", h.serveState)
	h.routes.HandleFunc("GET /inspect/timeline", h.serveTimeline)
	return h, nil
}

// ServeHTTP refuses a request without the token before anything is read,
// answers 503 above the cap, and logs every request it serves at INFO: the
// route, what it asked for, who, the status and size of the answer and how
// long it took; never a value, and never the token.
func (h *inspectRoutes) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	began := time.Now()
	w.Header().Set("Cache-Control", "no-store")
	given, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || h.token == "" || subtle.ConstantTimeCompare([]byte(given), []byte(h.token)) != 1 {
		h.logger.Warn("inspect token refused", "remote", r.RemoteAddr, "path", r.URL.Path)
		w.Header().Set("WWW-Authenticate", `Bearer realm="dif inspect"`)
		http.Error(w, "the inspect routes need the inspect token: Authorization: Bearer <token>", http.StatusUnauthorized)
		return
	}
	rec := &inspectRecorder{ResponseWriter: w}
	route := r.URL.Path
	select {
	case h.slots <- struct{}{}:
		func() {
			defer func() { <-h.slots }()
			h.routes.ServeHTTP(rec, r)
		}()
		if r.Pattern != "" { // the pattern of the route that served it
			route = r.Pattern
		}
	default:
		w.Header().Set("Retry-After", "1")
		inspectError(rec, http.StatusServiceUnavailable, inspectBusy, fmt.Sprintf("more than %d inspect requests at once; try again", inspectConcurrent))
	}
	attrs := []any{"route", route}
	if id := r.PathValue("id"); id != "" {
		attrs = append(attrs, "state", id)
	}
	if r.URL.Path == "/inspect/timeline" {
		q := r.URL.Query()
		for _, p := range [][2]string{{"exec", "exec"}, {"message", "message_id"}} {
			if v := q.Get(p[0]); v != "" {
				attrs = append(attrs, p[1], v)
			}
		}
	}
	h.logger.Info("inspect", append(attrs, "remote", r.RemoteAddr, "status", rec.status, "bytes", rec.bytes, "duration_ms", time.Since(began).Milliseconds())...)
}

// inspectRecorder notes the status and size of an answer, for the log.
type inspectRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *inspectRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *inspectRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += int64(n)
	return n, err
}

func (r *inspectRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// inspectError answers an error of the inspect routes as JSON.
func inspectError(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(struct {
		Error  string `json:"error"`
		Detail string `json:"detail"`
	}{code, detail})
}

// inspectJSON answers v as JSON. <, > and & are written as they are, not as
// six-byte escapes: an XML or HTML body would grow six-fold otherwise.
func inspectJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

// inspectHistory returns the history reader of the runtime, nil when the
// service keeps no message history (or has no runtime yet).
func (s *Service) inspectHistory() *history.Reader {
	s.mu.RLock()
	runtime := s.runtime
	s.mu.RUnlock()
	if runtime == nil {
		return nil
	}
	return runtime.History()
}

// serveState answers GET /inspect/states/{id}: the message as it was
// in the state, masked and capped (see inspectView); with parent=true also
// the message in its parent state, the input of the step whose output the
// state is. A parent that cannot be read is reported in the answer, which is
// still 200: the state itself was read.
func (h *inspectRoutes) serveState(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var withParent bool
	switch q.Get("parent") {
	case "", "false":
	case "true":
		withParent = true
	default:
		inspectError(w, http.StatusBadRequest, inspectInvalid, "parent must be true or false")
		return
	}
	valueBytes := inspectValueBytes
	if v := q.Get("valueBytes"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < inspectValueBytesMin || n > inspectValueBytesMax {
			inspectError(w, http.StatusBadRequest, inspectInvalid, fmt.Sprintf("valueBytes must be a number between %d and %d", inspectValueBytesMin, inspectValueBytesMax))
			return
		}
		valueBytes = n
	}
	reader := h.history()
	if reader == nil {
		inspectError(w, http.StatusNotFound, inspectNoHistory, "the service keeps no message history (channels.history)")
		return
	}
	st, err := reader.Message(r.PathValue("id"))
	if err != nil {
		switch {
		case errors.Is(err, history.ErrExpired):
			inspectError(w, http.StatusGone, inspectExpired, "the state, or the snapshot it is built from, is older than the retained history")
		case errors.Is(err, history.ErrNotFound):
			inspectError(w, http.StatusNotFound, inspectNotFound, "the history has no state with this id, or cannot read it")
		default:
			h.logger.Error("inspect: the history could not be read", "error", err.Error())
			inspectError(w, http.StatusInternalServerError, inspectRead, "the history could not be read")
		}
		return
	}
	budget := int64(inspectBudget)
	side := inspectView(st, valueBytes, &budget)
	if !withParent {
		inspectJSON(w, side)
		return
	}
	answer := inspectAnswer{inspectSide: side}
	if parent := side.Transition.Parent; parent != "" {
		pst, err := reader.Message(parent)
		switch {
		case err == nil:
			p := inspectView(pst, valueBytes, &budget)
			answer.Parent = &p
		case errors.Is(err, history.ErrExpired):
			answer.Parent = &inspectSide{State: parent, Error: inspectExpired}
		case errors.Is(err, history.ErrNotFound):
			answer.Parent = &inspectSide{State: parent, Error: inspectNotFound}
		default:
			h.logger.Error("inspect: the history could not be read", "error", err.Error())
			answer.Parent = &inspectSide{State: parent, Error: inspectRead}
		}
	}
	inspectJSON(w, answer)
}

// inspectTimelineAnswer is the answer of GET /inspect/timeline: the
// transitions in log order, without their changes, and whether limit cut it.
type inspectTimelineAnswer struct {
	Transitions []history.Transition `json:"transitions"`
	Truncated   bool                 `json:"truncated"`
}

// serveTimeline answers GET /inspect/timeline: every transition of an
// execution (exec, the id of its first state) or of every execution of a
// message (message, its Message-Id, narrowed to one flow by flow), in log
// order and without changes. limit bounds it, 1,000 transitions by default
// and 10,000 at most; truncated says that it cut the list, which is then the
// first limit transitions. An exec that is not a state id is invalid; an
// execution or message the history does not hold is an empty list. A segment
// dropped while the timeline is read is 410 expired, not a list with a hole.
// The search gets the deadline of /history.
func (h *inspectRoutes) serveTimeline(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	exec, messageID := q.Get("exec"), q.Get("message")
	var f history.Filter
	switch {
	case (exec == "") == (messageID == ""):
		inspectError(w, http.StatusBadRequest, inspectInvalid, "give exactly one of exec (the first state of an execution) or message (a Message-Id)")
		return
	case exec != "" && q.Has("flow"):
		inspectError(w, http.StatusBadRequest, inspectInvalid, "flow narrows a message: leave it out with exec, which is one execution")
		return
	case exec != "":
		if _, err := history.ParseID(exec); err != nil {
			inspectError(w, http.StatusBadRequest, inspectInvalid, "exec must be a state id, the exec of a transition in /history")
			return
		}
		f.Exec = exec
	default:
		f.MessageID, f.Flow = messageID, q.Get("flow")
	}
	limit := inspectTimeline
	if q.Has("limit") {
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n < 1 || n > inspectTimelineMax {
			inspectError(w, http.StatusBadRequest, inspectInvalid, fmt.Sprintf("limit must be a number between 1 and %d", inspectTimelineMax))
			return
		}
		limit = n
	}
	reader := h.history()
	if reader == nil {
		inspectError(w, http.StatusNotFound, inspectNoHistory, "the service keeps no message history (channels.history)")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), historyDeadline)
	defer cancel()
	list, truncated, err := reader.TimelineLimit(ctx, f, limit) // f.Changes is false: no changes are read
	switch {
	case err == nil:
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
		inspectError(w, http.StatusGatewayTimeout, inspectTimeout, "the history could not be read in time; ask again")
		return
	case errors.Is(err, history.ErrExpired):
		inspectError(w, http.StatusGone, inspectExpired, "retention dropped a segment of the history while the timeline was read; ask again")
		return
	default:
		h.logger.Error("inspect: the history could not be read", "error", err.Error())
		inspectError(w, http.StatusInternalServerError, inspectRead, "the history could not be read")
		return
	}
	if list == nil {
		list = []history.Transition{}
	}
	inspectJSON(w, inspectTimelineAnswer{Transitions: list, Truncated: truncated})
}
