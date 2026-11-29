package service

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"dif/api"
)

func (s *Service) viewsStatus() []api.ViewStatus {
	s.mu.RLock()
	r := s.runtime
	s.mu.RUnlock()
	if r == nil {
		return nil
	}
	return r.Views()
}

func authorizeMonitorToken(w http.ResponseWriter, r *http.Request, token string) bool {
	given, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || subtle.ConstantTimeCompare([]byte(given), []byte(token)) != 1 {
		w.Header().Set("WWW-Authenticate", `Bearer realm="dif views"`)
		http.Error(w, "accessing /views requires the replay token: Authorization: Bearer <token>", http.StatusUnauthorized)
		return false
	}
	return true
}

// serveViewsList answers GET /views behind DIF_REPLAY_TOKEN, returning metadata
// for all registered materialized views.
func (s *Service) serveViewsList(w http.ResponseWriter, r *http.Request, token string) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "views takes a GET", http.StatusMethodNotAllowed)
		return
	}
	if !authorizeMonitorToken(w, r, token) {
		return
	}
	vs := s.viewsStatus()
	if vs == nil {
		vs = []api.ViewStatus{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(vs)
}

// serveViewQuery answers GET /views/<name> behind DIF_REPLAY_TOKEN, supporting
// ?key=<k> for single-row lookup or ?where=...&sort=...&limit=<n> for queries.
func (s *Service) serveViewQuery(w http.ResponseWriter, r *http.Request, token string) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "views takes a GET", http.StatusMethodNotAllowed)
		return
	}
	if !authorizeMonitorToken(w, r, token) {
		return
	}
	rawName := strings.TrimPrefix(r.URL.Path, "/views/")
	name, err := url.PathUnescape(rawName)
	if err != nil || name == "" || strings.Contains(name, "/") {
		http.Error(w, "invalid view name", http.StatusBadRequest)
		return
	}
	s.mu.RLock()
	runtime := s.runtime
	s.mu.RUnlock()
	if runtime == nil {
		http.Error(w, "the service is starting; try again", http.StatusServiceUnavailable)
		return
	}

	q := r.URL.Query()
	if q.Has("key") {
		key := q.Get("key")
		row, found, err := runtime.GetView(name, key)
		if err != nil {
			if errors.Is(err, api.ErrViewNotFound) {
				http.Error(w, "view not found: "+name, http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(struct {
			View  string         `json:"view"`
			Key   string         `json:"key"`
			Found bool           `json:"found"`
			Row   map[string]any `json:"row,omitempty"`
		}{View: name, Key: key, Found: found, Row: row})
		return
	}

	vq := api.ViewQuery{
		Where: q.Get("where"),
		Sort:  q.Get("sort"),
	}
	if lim := q.Get("limit"); lim != "" {
		n, err := strconv.Atoi(lim)
		if err != nil || n < 0 {
			http.Error(w, "limit must be a non-negative integer", http.StatusBadRequest)
			return
		}
		vq.Limit = n
	}
	rows, err := runtime.QueryView(name, vq)
	if err != nil {
		if errors.Is(err, api.ErrViewNotFound) {
			http.Error(w, "view not found: "+name, http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if rows == nil {
		rows = []map[string]any{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(struct {
		View string           `json:"view"`
		Rows []map[string]any `json:"rows"`
	}{View: name, Rows: rows})
}
