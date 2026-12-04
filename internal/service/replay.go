package service

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"dif/api"
	"dif/engine"
	"dif/internal/secret"
	names "dif/internal/suggest"
)

// ReplayTokenEnv holds the token a client of POST /replay must present;
// ReplayTokenEnv+"_FILE" names a file with it. Without either the monitor has
// no /replay and stays read-only.
const ReplayTokenEnv = "DIF_REPLAY_TOKEN"

// replayBodyMax bounds the body of a replay request.
const replayBodyMax = 1 << 20

// replayDeadline bounds a replay request as a whole.
const replayDeadline = 10 * time.Minute

// replayToken reads the replay token from the environment: "" when none is
// configured. A token that is configured but empty is an error: it would be
// an endpoint that changes messages behind no secret at all.
func replayToken() (string, error) {
	token, given, err := secret.Env(ReplayTokenEnv)
	if err != nil {
		return "", fmt.Errorf("replay: %w", err)
	}
	if !given {
		return "", nil
	}
	if token = strings.TrimSpace(token); token == "" {
		return "", fmt.Errorf("replay: %s (or %s_FILE) is set but empty: give it a token, or unset it to leave the monitor read-only", ReplayTokenEnv, ReplayTokenEnv)
	}
	return token, nil
}

// replayRunner returns the runner of flow id in the generation that runs, or
// in gateway mode of the installed flow id. It
// has none while the service stops or replaces its flows: a message that is
// replayed then would enter a flow that is being drained.
func (s *Service) replayRunner(id string) (*engine.Runner, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	switch {
	case s.stopping:
		return nil, errors.New("the service is stopping")
	case s.swapping:
		return nil, errors.New("the service is reloading its flows")
	}
	ids := make([]string, 0, len(s.runners))
	for _, r := range s.runners {
		if r.ID() == id {
			return r, nil
		}
		ids = append(ids, r.ID())
	}
	if r, ok := s.flows.runner(id); ok {
		return r, nil
	}
	ids = append(ids, s.flows.ids()...)
	return nil, &engine.NotFoundError{ID: id, Suggestions: names.Matching(id, ids, 3)}
}

// serveReplay answers POST /replay: it replays the messages a JSON
// api.ReplayRequest selects and returns the api.ReplayReport. It is the one
// route of the monitor that changes anything, and it exists only when a
// replay token is configured: the request must carry that token as a bearer
// token.
func (s *Service) serveReplay(w http.ResponseWriter, r *http.Request, token string) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "replay takes a POST", http.StatusMethodNotAllowed)
		return
	}
	given, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || subtle.ConstantTimeCompare([]byte(given), []byte(token)) != 1 {
		w.Header().Set("WWW-Authenticate", `Bearer realm="dif replay"`)
		http.Error(w, "a replay needs the replay token: Authorization: Bearer <token>", http.StatusUnauthorized)
		return
	}
	s.mu.RLock()
	runtime, started, stopping, swapping := s.runtime, s.started, s.stopping, s.swapping
	s.mu.RUnlock()
	switch {
	case stopping:
		http.Error(w, "the service is stopping", http.StatusServiceUnavailable)
		return
	case swapping:
		http.Error(w, "the service is reloading its flows; try again", http.StatusServiceUnavailable)
		return
	case runtime == nil || !started:
		http.Error(w, "the service is starting; try again", http.StatusServiceUnavailable)
		return
	case runtime.History() == nil:
		http.Error(w, "the service keeps no message history (channels.history): there is nothing to replay from", http.StatusBadRequest)
		return
	}
	var req api.ReplayRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, replayBodyMax))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, fmt.Sprintf("the request is larger than %d bytes", replayBodyMax), http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "the request is not a replay request in JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if dec.More() {
		http.Error(w, "the request is not a replay request in JSON: something follows it", http.StatusBadRequest)
		return
	}

	// A replay waits for its messages: it gets its own deadline, in place of
	// the short one of the routes that only read.
	ctx, cancel := context.WithTimeout(r.Context(), replayDeadline)
	defer cancel()
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(replayDeadline + 30*time.Second))

	began := time.Now()
	report, err := runtime.Replay(ctx, s.replayRunner, req)
	attrs := replayLogAttrs(r, req)
	if err != nil {
		status, text := http.StatusInternalServerError, "the history could not be read"
		var bad *api.ReplayRequestError
		switch {
		case errors.As(err, &bad), errors.Is(err, api.ErrNoHistory):
			status, text = http.StatusBadRequest, err.Error()
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
			status, text = http.StatusGatewayTimeout, "the history could not be read in time; narrow the request"
		}
		s.logger.Warn("replay refused", append(attrs, "status", status, "error", err.Error())...)
		http.Error(w, text, status)
		return
	}
	counts := map[string]int{}
	for _, it := range report.Items {
		switch {
		case it.Outcome != "":
			counts[it.Outcome]++
		case it.Skipped != "":
			counts["skipped"]++
		case it.Error != "":
			counts["refused"]++
		default:
			counts["planned"]++
		}
	}
	attrs = append(attrs, "messages", len(report.Items), "more", report.More, "duration_ms", time.Since(began).Milliseconds())
	for _, name := range []string{"planned", api.ReplayCompleted, api.ReplayHandled, api.ReplayFailed, api.ReplayPending, "skipped", "refused"} {
		if n := counts[name]; n > 0 {
			attrs = append(attrs, name, n)
		}
	}
	s.logger.Info("replay", attrs...)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(report)
}

// replayLogAttrs describes a replay request for the log: what it selects and
// the names of what it changes, never a value of a header or the body, and
// never the token.
func replayLogAttrs(r *http.Request, req api.ReplayRequest) []any {
	attrs := []any{"remote", r.RemoteAddr, "dry_run", req.DryRun}
	for _, f := range [][2]string{{"flow_id", req.Flow}, {"message_id", req.MessageID}, {"status", req.Status}, {"step", req.Step},
		{"from", req.From}, {"state", req.State}} {
		if f[1] != "" {
			attrs = append(attrs, f[0], f[1])
		}
	}
	for _, f := range []struct {
		name string
		on   bool
	}{{"incomplete", req.Incomplete}, {"after", req.After}, {"force", req.Force}, {"body_replaced", req.Body != nil}} {
		if f.on {
			attrs = append(attrs, f.name, true)
		}
	}
	if !req.Since.IsZero() {
		attrs = append(attrs, "since", req.Since.UTC().Format(time.RFC3339))
	}
	if !req.Until.IsZero() {
		attrs = append(attrs, "until", req.Until.UTC().Format(time.RFC3339))
	}
	if len(req.Set) > 0 {
		keys := make([]string, 0, len(req.Set))
		for k := range req.Set {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		attrs = append(attrs, "set", strings.Join(keys, ","))
	}
	if len(req.Unset) > 0 {
		keys := slices.Clone(req.Unset)
		slices.Sort(keys)
		attrs = append(attrs, "unset", strings.Join(keys, ","))
	}
	return attrs
}
