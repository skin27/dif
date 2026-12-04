package service

import (
	"fmt"
	"math"
	"net/http"
	"runtime"
	"runtime/metrics"
	"strings"
	"time"

	"dif/engine"
	"dif/internal/gateway"
)

// gatewayStatsRoutes registers the stats calls of the flows and of the
// gateway, as the Assimbly gateway has them.
func (s *Service) gatewayStatsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/integration/flow/{flowId}/stats", s.serveFlowStats)
	mux.HandleFunc("GET /api/integration/stats/flows", s.serveFlowsStats)
	mux.HandleFunc("POST /api/integration/statsbyflowids", s.serveStatsByFlowIDs)
	mux.HandleFunc("POST /api/integration/flow/{flowId}/stats/reset", s.serveResetFlowStats)
	mux.HandleFunc("POST /api/integration/stats/reset", s.serveResetStats)
	mux.HandleFunc("GET /api/integration/stats", s.serveIntegrationStats)
}

// statsOptions say what a stats call of a flow answers besides its counts.
type statsOptions struct {
	full, metadata bool
}

// boolHeader returns the boolean header name of r: true or false in any
// case; anything else is def.
func boolHeader(r *http.Request, name string, def bool) bool {
	v := strings.TrimSpace(r.Header.Get(name))
	switch {
	case strings.EqualFold(v, "true"):
		return true
	case strings.EqualFold(v, "false"):
		return false
	}
	return def
}

// flowStats returns the stats of the flow id, in state st when installed,
// at now. dil, the document it was installed from, is read only for its
// metadata. A flow not installed has zero counts and, in full,
// gateway.StatusUnconfigured.
func flowStats(id string, st FlowState, installed bool, o statsOptions, dil []byte, now time.Time) gateway.FlowStats {
	var c gateway.Counts
	if installed {
		c = gateway.Counts{Completed: st.Completed, Failed: st.Failed, Pending: st.InFlight}
	}
	f := gateway.NewStatsFlow(id, c)
	if o.full {
		d := &gateway.StatsDetails{Status: gateway.StatusUnconfigured, Timeout: gatewayDefaultTimeout.Milliseconds()}
		var up time.Duration
		if installed {
			d.Status = statusWord(st.State)
			if st.State != engine.Stopped && !st.Since.IsZero() {
				up = max(now.Sub(st.Since), 0)
			}
			d.LastFailed, d.LastCompleted = epochMillis(st.LastFailed), epochMillis(st.LastCompleted)
			if n := st.Completed + st.Failed; n > 0 {
				d.MeanProcessingTime = time.Duration(st.DurationNanos / n).Milliseconds()
			}
			d.MaxProcessingTime = time.Duration(st.MaxDurationNanos).Milliseconds()
			d.LastProcessingTime = time.Duration(st.LastDurationNanos).Milliseconds()
		}
		d.Uptime, d.UptimeMillis = gateway.Uptime(up), up.Milliseconds()
		f.StatsDetails = d
	}
	if o.metadata && installed {
		doc := readFlowDocument(id, dil)
		m := &gateway.StatsMetadata{Environment: doc.environment, Tenant: doc.tenant, Version: doc.version}
		if st.Info != nil {
			m.Name = st.Info.Name
		}
		if *m != (gateway.StatsMetadata{}) {
			f.StatsMetadata = m
		}
	}
	return gateway.FlowStats{Flow: f}
}

// epochMillis returns t in milliseconds since the epoch; 0 for the zero time.
func epochMillis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// serveFlowStats answers GET .../{flowId}/stats: the stats of the flow, also
// when it is not installed. IncludeSteps and filter are accepted and ignored:
// DIF counts messages per flow, not per step.
func (s *Service) serveFlowStats(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("flowId")
	o := statsOptions{full: boolHeader(r, "FullStats", false), metadata: boolHeader(r, "IncludeMetaData", false)}
	f := s.installed()
	st, ok := f.Get(id)
	var dil []byte
	if ok && o.metadata {
		dil = f.document(id)
	}
	gateway.WriteJSON(w, http.StatusOK, flowStats(id, st, ok, o, dil, time.Now()))
}

// serveFlowsStats answers GET /api/integration/stats/flows: the stats of
// every installed flow, sorted by id; full unless FullStats is false.
func (s *Service) serveFlowsStats(w http.ResponseWriter, r *http.Request) {
	o := statsOptions{full: boolHeader(r, "FullStats", true)}
	now := time.Now()
	list := s.installed().List()
	out := make([]gateway.FlowStats, 0, len(list))
	for _, st := range list {
		out = append(out, flowStats(st.ID, st, true, o, nil, now))
	}
	gateway.WriteJSON(w, http.StatusOK, out)
}

// serveStatsByFlowIDs answers POST /api/integration/statsbyflowids: the full
// stats of the flows whose ids the body lists, separated by commas, in that
// order and once each. An id not installed is answered as unconfigured, as
// the Assimbly gateway does.
func (s *Service) serveStatsByFlowIDs(w http.ResponseWriter, r *http.Request) {
	const path = "/integration/statsbyflowids"
	body, status := readGatewayBody(r)
	switch status {
	case http.StatusRequestEntityTooLarge:
		gateway.Write(w, r.Header.Get("Accept"), status, path, fmt.Sprintf("the body is larger than %d bytes", s.options.MaxBytes))
		return
	case http.StatusBadRequest:
		gateway.Write(w, r.Header.Get("Accept"), status, path, "the body did not read")
		return
	}
	f, now := s.installed(), time.Now()
	out := []gateway.FlowStats{}
	seen := map[string]bool{}
	for _, id := range strings.Split(string(body), ",") {
		if id = strings.TrimSpace(id); id == "" || seen[id] {
			continue
		}
		seen[id] = true
		st, ok := f.Get(id)
		out = append(out, flowStats(id, st, ok, statsOptions{full: true}, nil, now))
	}
	gateway.WriteJSON(w, http.StatusOK, out)
}

// serveResetFlowStats answers POST .../{flowId}/stats/reset. Like the
// Assimbly gateway it succeeds when nothing is installed under the id: there
// is nothing to reset.
func (s *Service) serveResetFlowStats(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("flowId")
	err := s.installed().ResetStats(id)
	user, _ := gatewayUser(r)
	s.logger.Info("gateway stats reset", "flow_id", logName(id), "user", logName(user.Name), "installed", err == nil)
	gateway.Write(w, r.Header.Get("Accept"), http.StatusOK, "/integration/flow/{flowId}/stats/reset", "success")
}

// serveResetStats answers POST /api/integration/stats/reset: it resets the
// stats of every installed flow.
func (s *Service) serveResetStats(w http.ResponseWriter, r *http.Request) {
	n := s.installed().ResetAllStats()
	user, _ := gatewayUser(r)
	s.logger.Info("gateway stats reset", "flows", n, "user", logName(user.Name))
	gateway.Write(w, r.Header.Get("Accept"), http.StatusOK, "/integration/stats/reset", "success")
}

// serveIntegrationStats answers GET /api/integration/stats: the stats of
// the gateway itself.
func (s *Service) serveIntegrationStats(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	readyAt := s.readyAt
	s.mu.RUnlock()
	var up time.Duration
	if !readyAt.IsZero() {
		up = time.Since(readyAt)
	}
	gateway.WriteJSON(w, http.StatusOK, integrationStats(s.installed().List(), up, runtime.NumGoroutine(), memoryUsage()))
}

// integrationStats returns the stats of a gateway with the installed flows
// list that has been up for up: its counts are the sums of those of the
// flows, its started steps the steps of its started flows as written.
func integrationStats(list []FlowState, up time.Duration, threads int, memory float64) gateway.IntegrationStats {
	out := gateway.IntegrationStats{Status: gateway.StatusStarted, Uptime: gateway.Uptime(up), UptimeMillis: up.Milliseconds(),
		TotalThreads: threads, MemoryUsage: memory}
	var sum gateway.Counts
	for _, st := range list {
		sum = sum.Plus(gateway.Counts{Completed: st.Completed, Failed: st.Failed, Pending: st.InFlight})
		if st.State != engine.Started {
			continue
		}
		out.StartedFlows++
		if st.Info != nil {
			for _, n := range st.Info.Steps {
				if !n.Interceptor && n.Block == "" {
					out.StartedSteps++
				}
			}
		}
	}
	out.SetCounts(sum)
	return out
}

// memoryNames are the runtime metrics of memoryUsage: the heap in use (the
// bytes of objects, live or not yet swept, and the unused bytes of the spans
// that hold them; HeapInuse of runtime.MemStats) and all memory the runtime
// has mapped from the operating system (Sys of runtime.MemStats).
var memoryNames = [...]string{"/memory/classes/heap/objects:bytes", "/memory/classes/heap/unused:bytes", "/memory/classes/total:bytes"}

// memoryUsage returns the heap in use as a percentage of the memory the Go
// runtime has obtained from the operating system, with at most two
// decimals. runtime/metrics reads it without stopping the world.
func memoryUsage() float64 {
	samples := make([]metrics.Sample, len(memoryNames))
	for i, name := range memoryNames {
		samples[i].Name = name
	}
	metrics.Read(samples)
	var v [len(memoryNames)]float64
	for i, s := range samples {
		if s.Value.Kind() != metrics.KindUint64 {
			return 0
		}
		v[i] = float64(s.Value.Uint64())
	}
	if v[2] <= 0 {
		return 0
	}
	return math.Round((v[0]+v[1])/v[2]*100*100) / 100
}
