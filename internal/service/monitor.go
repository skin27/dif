package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"dif/api"
	"dif/engine"
	"dif/internal/history"
)

// historyDeadline bounds a search of the message history for /history.
const historyDeadline = 5 * time.Second

// historyMax is the most transitions /history returns.
const historyMax = 1000

func (s *Service) snapshot() (ready, started, stopping bool, flows []engine.FlowStatus) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ready, started, stopping = s.ready, s.started, s.stopping
	flows = make([]engine.FlowStatus, 0, len(s.runners))
	for _, r := range s.runners {
		status := r.Status()
		flows = append(flows, status)
		if status.State != engine.Started || status.Source == "starting" || status.Source == "failed" || status.Source == "cancelled" {
			ready = false
		}
	}
	// Installed flows are shown, but do not decide readiness: a flow stopped
	// or paused through the gateway is not an outage.
	for _, state := range s.flows.List() {
		flows = append(flows, state.FlowStatus)
	}
	return
}

// Handler exposes operational data. No route without a token returns a value
// of a message, DIL or option values: /livez, /readyz, /startupz, /status,
// /metrics, /errors, /history and /analytics (/errors and /history do show the
// text of recent errors, which may quote the failing system). /history is the
// message history as transitions: which message was where and when, never what
// it held. /analytics projects operational counts, latencies, error classes,
// and modified field names from the history, never values.
//
// The routes behind a token are registered only when their token is set;
// without it they do not exist (404). With a replay token (see ReplayTokenEnv)
// it has POST /replay and POST /rollback, the routes that change anything, and
// GET /views and /views/{name}, rows projected from message values. With an
// inspect token (see InspectTokenEnv) it has the /inspect/ routes, which
// return the headers and bodies of recorded messages (credential headers
// masked, never metadata). Deploy it on a private monitoring network.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	s.mu.RLock()
	token, inspect := s.replayToken, s.inspectToken
	s.mu.RUnlock()
	if inspect != "" {
		// inspectToken lets only a token of at least 32 bytes through, so
		// this does not fail; if it did, the routes would stay out.
		if h, err := s.inspectHandler(inspect); err == nil {
			mux.Handle("/inspect/", h)
		} else {
			s.logger.Error("inspect routes left out", "error", err.Error())
		}
	}
	if token != "" {
		mux.HandleFunc("/replay", func(w http.ResponseWriter, r *http.Request) { s.serveReplay(w, r, token) })
		mux.HandleFunc("/rollback", func(w http.ResponseWriter, r *http.Request) { s.serveRollback(w, r, token) })
		mux.HandleFunc("/views", func(w http.ResponseWriter, r *http.Request) { s.serveViewsList(w, r, token) })
		mux.HandleFunc("/views/", func(w http.ResponseWriter, r *http.Request) { s.serveViewQuery(w, r, token) })
	}
	for _, path := range []string{"/livez", "/readyz", "/startupz"} {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			ready, started, _, _ := s.snapshot()
			ok := path == "/livez" || path == "/readyz" && ready || path == "/startupz" && started
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			if !ok {
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprintln(w, "not ready")
				return
			}
			fmt.Fprintln(w, "ok")
		})
	}
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		ready, started, stopping, flows := s.snapshot()
		active, queued := s.work.Counts()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(struct {
			Channels      api.ChannelStatus        `json:"channels"`
			History       *api.HistoryStatus       `json:"history,omitempty"`
			Subscriptions *api.SubscriptionsStatus `json:"subscriptions,omitempty"`
			Views         []api.ViewStatus         `json:"views,omitempty"`
			STOMP         *api.STOMPStatus         `json:"stomp,omitempty"`
			Ready         bool                     `json:"ready"`
			Started       bool                     `json:"started"`
			Stopping      bool                     `json:"stopping"`
			Active        int64                    `json:"active"`
			Queued        int64                    `json:"queued"`
			Flows         []engine.FlowStatus      `json:"flows"`
			Groups        []engine.GroupStatus     `json:"groups,omitempty"`
			Reload        *reloadStatus            `json:"reload,omitempty"`
			Restore       []RestoreFailure         `json:"restoreFailures,omitempty"`
		}{s.channelStatus(), s.historyStatus(), s.subscriptionsStatus(), s.viewsStatus(), s.stompStatus(), ready, started, stopping, active, queued, flows, engine.SummarizeGroups(flows), s.reloadStatus(), s.installed().RestoreFailures()})
	})
	mux.HandleFunc("GET /history", s.serveHistory)
	mux.HandleFunc("GET /analytics", s.serveAnalytics)
	mux.HandleFunc("GET /errors", func(w http.ResponseWriter, r *http.Request) {
		flow, group, last := r.URL.Query().Get("flow"), r.URL.Query().Get("group"), 0
		if v := r.URL.Query().Get("last"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				http.Error(w, "last must be a positive number", http.StatusBadRequest)
				return
			}
			last = n
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(s.recordedErrorsFiltered(flow, group, last))
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		ready, _, _, flows := s.snapshot()
		active, queued := s.work.Counts()
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		value := 0
		if ready {
			value = 1
		}
		fmt.Fprintf(w, "# TYPE dif_ready gauge\ndif_ready %d\n# TYPE dif_active_work gauge\ndif_active_work %d\n# TYPE dif_queued_messages gauge\ndif_queued_messages %d\n", value, active, queued)
		channels := s.channelStatus()
		fmt.Fprintf(w, "# TYPE dif_channel_journal_bytes gauge\ndif_channel_journal_bytes %d\n# TYPE dif_channel_storage_failures_total counter\ndif_channel_storage_failures_total %d\n", channels.JournalBytes, channels.StorageFailures)
		for _, q := range channels.Queues {
			label := strconv.Quote(q.Name)
			fmt.Fprintf(w, "dif_queue_waiting{queue=%s} %d\ndif_queue_inflight{queue=%s} %d\ndif_queue_parked{queue=%s} %d\ndif_queue_blocked_producers{queue=%s} %d\ndif_queue_redeliveries_total{queue=%s} %d\n", label, q.Waiting, label, q.InFlight, label, q.Parked, label, q.Blocked, label, q.Redeliveries)
		}
		for _, t := range channels.Topics {
			fmt.Fprintf(w, "dif_topic_waiting{topic=%s} %d\ndif_topic_blocked_producers{topic=%s} %d\n", strconv.Quote(t.Name), t.Waiting, strconv.Quote(t.Name), t.Blocked)
		}
		if len(channels.Stores) > 0 {
			fmt.Fprintf(w, "# TYPE dif_store_keys gauge\n")
		}
		for _, s := range channels.Stores {
			fmt.Fprintf(w, "dif_store_keys{store=%s} %d\n", strconv.Quote(s.Name), s.Keys)
		}
		if stomp := s.stompStatus(); stomp != nil {
			fmt.Fprintf(w, "# TYPE dif_stomp_connections gauge\ndif_stomp_connections %d\n", stomp.Connections)
		}
		if h := s.historyStatus(); h != nil {
			fmt.Fprintf(w, "# TYPE dif_history_bytes gauge\ndif_history_bytes %d\n# TYPE dif_history_segments gauge\ndif_history_segments %d\n", h.Bytes, h.Segments)
			fmt.Fprintf(w, "# TYPE dif_history_records_total counter\ndif_history_records_total %d\n# TYPE dif_history_dropped_total counter\ndif_history_dropped_total %d\n", h.Records, h.Dropped)
		}
		if subs := s.subscriptionsStatus(); subs != nil {
			fmt.Fprintf(w, "# TYPE dif_subscriptions gauge\ndif_subscriptions{mode=\"live\"} %d\ndif_subscriptions{mode=\"replay\"} %d\n", len(subs.Live), len(subs.Replay))
			fmt.Fprintf(w, "# TYPE dif_subscription_dropped_taps_total counter\ndif_subscription_dropped_taps_total %d\n# TYPE dif_subscription_gaps_total counter\ndif_subscription_gaps_total %d\n", subs.DroppedTaps, subs.Gaps)
		}
		if vs := s.viewsStatus(); len(vs) > 0 {
			fmt.Fprintf(w, "# TYPE dif_view_keys gauge\n")
			for _, v := range vs {
				fmt.Fprintf(w, "dif_view_keys{view=%s} %d\n", strconv.Quote(v.Name), v.Keys)
			}
			fmt.Fprintf(w, "# TYPE dif_view_events_total counter\n")
			for _, v := range vs {
				fmt.Fprintf(w, "dif_view_events_total{view=%s} %d\n", strconv.Quote(v.Name), v.Events)
			}
		}
		metrics := []struct {
			name, kind string
			value      func(engine.FlowStatus) string
		}{
			{"dif_messages_completed_total", "counter", func(f engine.FlowStatus) string { return strconv.FormatInt(f.Completed, 10) }},
			{"dif_messages_failed_total", "counter", func(f engine.FlowStatus) string { return strconv.FormatInt(f.Failed, 10) }},
			{"dif_processing_seconds_total", "counter", func(f engine.FlowStatus) string {
				return strconv.FormatFloat(float64(f.DurationNanos)/1e9, 'g', -1, 64)
			}},
			{"dif_flow_inflight", "gauge", func(f engine.FlowStatus) string { return strconv.FormatInt(f.InFlight, 10) }},
		}
		promEscape := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
		for _, metric := range metrics {
			fmt.Fprintf(w, "# TYPE %s %s\n", metric.name, metric.kind)
			for _, f := range flows {
				label := `"` + promEscape.Replace(f.ID) + `"`
				if f.Group != "" {
					groupLabel := `"` + promEscape.Replace(f.Group) + `"`
					fmt.Fprintf(w, "%s{flow=%s,group=%s} %s\n", metric.name, label, groupLabel, metric.value(f))
				} else {
					fmt.Fprintf(w, "%s{flow=%s} %s\n", metric.name, label, metric.value(f))
				}
			}
		}
	})
	return mux
}

// serveHistory answers GET /history: the last transitions of the message
// history that match the query (message, correlation, flow, step, status,
// since; last is how many, 100 by default and at most 1000), oldest first.
// It never asks for what a transition changed, so no body or header leaves.
// With after in the query it is the cursor mode (serveHistoryCursor).
func (s *Service) serveHistory(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	runtime := s.runtime
	s.mu.RUnlock()
	var reader *api.HistoryReader
	if runtime != nil {
		reader = runtime.History()
	}
	q := r.URL.Query()
	if q.Has("after") {
		s.serveHistoryCursor(w, r, reader)
		return
	}
	if reader == nil {
		http.Error(w, "the service keeps no message history (channels.history)", http.StatusNotFound)
		return
	}
	f, err := historyFilterOf(q, time.Now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	last := 100
	if v := q.Get("last"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > historyMax {
			http.Error(w, fmt.Sprintf("last must be a number between 1 and %d", historyMax), http.StatusBadRequest)
			return
		}
		last = n
	}
	ctx, cancel := context.WithTimeout(r.Context(), historyDeadline)
	defer cancel()
	list, err := reader.Last(ctx, f, last)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, context.DeadlineExceeded) {
			status = http.StatusGatewayTimeout
		}
		http.Error(w, "the history could not be searched in time; narrow the search", status)
		return
	}
	if list == nil {
		list = []api.HistoryTransition{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(list)
}

// serveAnalytics answers GET /analytics: operational analytics projected from
// the message history (per-flow, per-step, hourly volume, and field mutation
// leaderboards). Supports ?flow=, ?since=, ?until=, and ?by=flow|step|hour|field.
// Never exposes message bodies or header values.
func (s *Service) serveAnalytics(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	runtime := s.runtime
	s.mu.RUnlock()
	if runtime == nil || runtime.History() == nil {
		http.Error(w, "the service keeps no message history (channels.history)", http.StatusNotFound)
		return
	}
	q := r.URL.Query()
	now := time.Now()
	f := api.AnalyticsFilter{Flow: q.Get("flow")}
	if v := q.Get("since"); v != "" {
		since, err := history.ParseSince(v, now)
		if err != nil {
			http.Error(w, "since must be a duration such as 15m or an RFC 3339 time", http.StatusBadRequest)
			return
		}
		f.Since = since
	}
	if v := q.Get("until"); v != "" {
		until, err := history.ParseSince(v, now)
		if err != nil {
			http.Error(w, "until must be a duration such as 15m or an RFC 3339 time", http.StatusBadRequest)
			return
		}
		f.Until = until
	}
	by := q.Get("by")
	switch by {
	case "", "flow", "step", "hour", "field":
	default:
		http.Error(w, "by must be flow, step, hour, or field", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), historyDeadline)
	defer cancel()
	rep, err := runtime.Analytics(ctx, f)
	if err != nil {
		if errors.Is(err, api.ErrHistoryNotFound) {
			http.Error(w, "the service keeps no message history (channels.history)", http.StatusNotFound)
			return
		}
		status := http.StatusInternalServerError
		if errors.Is(err, context.DeadlineExceeded) {
			status = http.StatusGatewayTimeout
		}
		http.Error(w, "analytics could not be computed in time; narrow the query", status)
		return
	}
	if by != "" {
		rep = rep.FilterBy(by)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(rep)
}

// historyStatus is nil when the service keeps no message history.
func (s *Service) historyStatus() *api.HistoryStatus {
	s.mu.RLock()
	r := s.runtime
	s.mu.RUnlock()
	if r == nil {
		return nil
	}
	status, ok := r.HistoryStatus()
	if !ok {
		return nil
	}
	return &status
}

// subscriptionsStatus is nil when no flow subscribes to a step of another
// and no subscription missed anything: a service without subscriptions.
func (s *Service) subscriptionsStatus() *api.SubscriptionsStatus {
	s.mu.RLock()
	r := s.runtime
	s.mu.RUnlock()
	if r == nil {
		return nil
	}
	status := r.Subscriptions()
	if len(status.Live) == 0 && len(status.Replay) == 0 && status.DroppedTaps == 0 && status.Gaps == 0 {
		return nil
	}
	return &status
}

func (s *Service) channelStatus() api.ChannelStatus {
	s.mu.RLock()
	r := s.runtime
	s.mu.RUnlock()
	if r == nil {
		return api.ChannelStatus{}
	}
	return r.ChannelStatus()
}

// recordedErrors returns the failures the runtime recorded, oldest first; see
// api.Runtime.Errors. They hold no message bodies or headers.
func (s *Service) recordedErrors(flow string, last int) []api.ErrorRecord {
	s.mu.RLock()
	r := s.runtime
	s.mu.RUnlock()
	if r == nil {
		return []api.ErrorRecord{}
	}
	return r.Errors(flow, last)
}

func (s *Service) recordedErrorsFiltered(flow, group string, last int) []api.ErrorRecord {
	if group == "" {
		return s.recordedErrors(flow, last)
	}
	s.mu.RLock()
	r := s.runtime
	s.mu.RUnlock()
	if r == nil {
		return []api.ErrorRecord{}
	}
	if flow == "" {
		return r.ErrorsByGroup(group, last)
	}
	all := r.ErrorsByGroup(group, 0)
	out := make([]api.ErrorRecord, 0, len(all))
	for _, rec := range all {
		if rec.Flow == flow {
			out = append(out, rec)
		}
	}
	if last > 0 && len(out) > last {
		out = out[len(out)-last:]
	}
	return out
}

// reloadStatus is nil when the service does not watch its files.
func (s *Service) reloadStatus() *reloadStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.reload
}

// stompStatus is nil when no channel is served.
func (s *Service) stompStatus() *api.STOMPStatus {
	s.mu.RLock()
	srv := s.stomp
	s.mu.RUnlock()
	if srv == nil {
		return nil
	}
	status := srv.Status()
	return &status
}
