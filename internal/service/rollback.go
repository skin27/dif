package service

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"dif/api"
)

// serveRollback answers POST /rollback: it executes compensating rollback for
// the message(s) selected by a JSON api.RollbackRequest and returns the
// api.RollbackReport. Like POST /replay, it is registered only when
// DIF_REPLAY_TOKEN is configured and requires Bearer authentication.
func (s *Service) serveRollback(w http.ResponseWriter, r *http.Request, token string) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "rollback takes a POST", http.StatusMethodNotAllowed)
		return
	}
	given, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || subtle.ConstantTimeCompare([]byte(given), []byte(token)) != 1 {
		w.Header().Set("WWW-Authenticate", `Bearer realm="dif rollback"`)
		http.Error(w, "a rollback needs the replay token: Authorization: Bearer <token>", http.StatusUnauthorized)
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
		http.Error(w, "the service keeps no message history (channels.history): there is nothing to roll back from", http.StatusBadRequest)
		return
	}

	var req api.RollbackRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, replayBodyMax))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, fmt.Sprintf("the request is larger than %d bytes", replayBodyMax), http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "the request is not a rollback request in JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if dec.More() {
		http.Error(w, "the request is not a rollback request in JSON: something follows it", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), replayDeadline)
	defer cancel()
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(replayDeadline + 30*time.Second))

	began := time.Now()
	report, err := runtime.Rollback(ctx, s.replayRunner, req)
	attrs := rollbackLogAttrs(r, req)
	if err != nil {
		status, text := http.StatusInternalServerError, "the history could not be read"
		var bad *api.RollbackRequestError
		switch {
		case errors.As(err, &bad), errors.Is(err, api.ErrNoHistory):
			status, text = http.StatusBadRequest, err.Error()
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
			status, text = http.StatusGatewayTimeout, "the history could not be read in time; narrow the request"
		}
		s.logger.Warn("rollback refused", append(attrs, "status", status, "error", err.Error())...)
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
	attrs = append(attrs, "messages", len(report.Items), "duration_ms", time.Since(began).Milliseconds())
	for _, name := range []string{"planned", api.RollbackCompleted, api.RollbackFailed, api.RollbackPending, "skipped", "refused"} {
		if n := counts[name]; n > 0 {
			attrs = append(attrs, name, n)
		}
	}
	s.logger.Info("rollback", attrs...)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(report)
}

// rollbackLogAttrs logs rollback request metadata without values or tokens.
func rollbackLogAttrs(r *http.Request, req api.RollbackRequest) []any {
	attrs := []any{"remote", r.RemoteAddr, "dry_run", req.DryRun}
	for _, f := range [][2]string{{"flow_id", req.Flow}, {"message_id", req.MessageID}, {"to", req.To}} {
		if f[1] != "" {
			attrs = append(attrs, f[0], f[1])
		}
	}
	if req.Incomplete {
		attrs = append(attrs, "incomplete", true)
	}
	if req.Force {
		attrs = append(attrs, "force", true)
	}
	return attrs
}
