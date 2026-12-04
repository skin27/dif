package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"dif/api"
	"dif/engine"
	"dif/internal/gateway"
	"dif/message"
	stepdef "dif/steps/definition"
)

// statsAction processes a message by its body: a time.Duration takes that
// long, "fail" fails and "hold" signals entered and waits for release.
type statsAction struct {
	entered chan struct{}
	release chan struct{}
}

func (a statsAction) Process(ctx context.Context, m message.Message) (message.Message, error) {
	switch b := m[message.Body].(type) {
	case time.Duration:
		time.Sleep(b)
	case string:
		switch b {
		case "fail":
			return nil, errors.New("failed on purpose")
		case "hold":
			a.entered <- struct{}{}
			select {
			case <-a.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	return m, nil
}

// statsFlows registers a statsAction and returns it with a function that
// makes the document of a flow of a manual source, that action and a sink.
func statsFlows(t *testing.T) (statsAction, func(id string) []byte) {
	t.Helper()
	a := statsAction{entered: make(chan struct{}), release: make(chan struct{})}
	uri := register(t, stepdef.Action, a)
	return a, func(id string) []byte {
		return flowDoc(t, 0, id, "message:manual", nil, []map[string]any{step("work", uri, nil)})
	}
}

// installed installs doc as the flow id through the API.
func (a *flowAPI) installed(t *testing.T, id string, doc []byte) {
	t.Helper()
	if rec, _ := a.install(t, id, doc); rec.Code != 200 {
		t.Fatalf("install %s: %d %s", id, rec.Code, rec.Body.String())
	}
}

// send runs a message with body through the flow id and waits until the
// flow has counted it.
func (a *flowAPI) send(t *testing.T, id string, body any) {
	t.Helper()
	r, ok := a.f.runner(id)
	if !ok {
		t.Fatalf("%s is not installed", id)
	}
	before := stateOf(a.f, id)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	m := r.NewMessage()
	m[message.Body] = body
	r.Request(ctx, m) // fails for "fail"
	await(t, func() bool { st := stateOf(a.f, id); return st.Completed+st.Failed > before.Completed+before.Failed })
}

// hold sends a message that the statsAction of the flow id holds until it
// is released; done is closed once the flow answered it.
func (a *flowAPI) hold(t *testing.T, act statsAction, id string) (done chan struct{}) {
	t.Helper()
	r, _ := a.f.runner(id)
	done = make(chan struct{})
	m := r.NewMessage()
	m[message.Body] = "hold"
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		r.Request(ctx, m)
	}()
	select {
	case <-act.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the message did not reach the action")
	}
	return done
}

// readJSON decodes a 200 JSON answer into v.
func readJSON(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("answer: %d %q %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		t.Fatalf("answer %s: %v", rec.Body.String(), err)
	}
}

// flowStats returns the flow of the stats of the flow id.
func (a *flowAPI) flowStats(t *testing.T, id string, headers ...string) map[string]any {
	t.Helper()
	var out struct{ Flow map[string]any }
	readJSON(t, a.do("GET", flowPath(id, "stats"), "", headers...), &out)
	if out.Flow == nil || out.Flow["id"] != id {
		t.Fatalf("stats of %s: %v", id, out)
	}
	return out.Flow
}

// statsList returns the flows of an answer with several stats.
func statsList(t *testing.T, rec *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	var out []struct{ Flow map[string]any }
	readJSON(t, rec, &out)
	if out == nil {
		t.Fatalf("not an array: %s", rec.Body.String())
	}
	list := make([]map[string]any, len(out))
	for i, e := range out {
		list[i] = e.Flow
	}
	return list
}

// num returns the number key of flow, failing when it is not one.
func num(t *testing.T, flow map[string]any, key string) int64 {
	t.Helper()
	v, ok := flow[key].(float64)
	if !ok {
		t.Fatalf("%s is %T in %v", key, flow[key], flow)
	}
	return int64(v)
}

var (
	basicStatsKeys = []string{"id", "exchangesTotal", "exchangesCompleted", "exchangesFailed", "exchangesPending",
		"transactionsTotal", "transactionsCompleted", "transactionsFailed", "transactionsPending"}
	fullStatsKeys = []string{"status", "timeout", "uptime", "uptimeMillis", "lastFailed", "lastCompleted",
		"meanProcessingTime", "maxProcessingTime", "lastProcessingTime"}
)

// keys checks that flow has exactly the keys of the basic stats, of the
// full stats when full, and more.
func keys(t *testing.T, flow map[string]any, full bool, more ...string) {
	t.Helper()
	want := append([]string{}, basicStatsKeys...)
	if full {
		want = append(want, fullStatsKeys...)
	}
	want = append(want, more...)
	var got []string
	for k := range flow {
		got = append(got, k)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("keys %v, want %v", got, want)
	}
	for _, k := range want {
		switch k {
		case "id", "status", "uptime", "name", "version", "tenant", "environment":
			if _, ok := flow[k].(string); !ok {
				t.Errorf("%s is %T", k, flow[k])
			}
		default:
			num(t, flow, k)
		}
	}
}

// counts checks the counts of flow: exchanges equal transactions and the
// total is completed plus failed.
func counts(t *testing.T, flow map[string]any, completed, failed, pending int64) {
	t.Helper()
	for _, p := range []string{"exchanges", "transactions"} {
		if num(t, flow, p+"Completed") != completed || num(t, flow, p+"Failed") != failed ||
			num(t, flow, p+"Pending") != pending || num(t, flow, p+"Total") != completed+failed {
			t.Fatalf("%s counts of %v, want %d completed, %d failed, %d pending", p, flow, completed, failed, pending)
		}
	}
}

// runtimeStats has the fields and types of RuntimeStats of the Fluxygen
// backend (InstallationService), which reads the full stats of a flow.
type runtimeStats struct {
	Status                *string `json:"status"`
	Timeout               *int32  `json:"timeout"`
	Uptime                *string `json:"uptime"`
	UptimeMillis          *int64  `json:"uptimeMillis"`
	LastFailed            *int64  `json:"lastFailed"`
	LastCompleted         *int64  `json:"lastCompleted"`
	ExchangesTotal        *int64  `json:"exchangesTotal"`
	ExchangesCompleted    *int64  `json:"exchangesCompleted"`
	ExchangesFailed       *int64  `json:"exchangesFailed"`
	ExchangesPending      *int64  `json:"exchangesPending"`
	TransactionsTotal     *int64  `json:"transactionsTotal"`
	TransactionsCompleted *int64  `json:"transactionsCompleted"`
	TransactionsFailed    *int64  `json:"transactionsFailed"`
	TransactionsPending   *int64  `json:"transactionsPending"`
	MeanProcessingTime    *int64  `json:"meanProcessingTime"`
	MaxProcessingTime     *int64  `json:"maxProcessingTime"`
	LastProcessingTime    *int64  `json:"lastProcessingTime"`
}

// clientStats reads the stats of the flow id as the Fluxygen backend does:
// with FullStats and its filter header, into RuntimeStats.
func (a *flowAPI) clientStats(t *testing.T, id string) runtimeStats {
	t.Helper()
	var out struct{ Flow runtimeStats }
	readJSON(t, a.do("GET", flowPath(id, "stats"), "", "FullStats", "true", "filter", "_throttling"), &out)
	f := out.Flow
	for _, p := range []any{f.Status, f.Timeout, f.Uptime, f.UptimeMillis, f.LastFailed, f.LastCompleted, f.ExchangesTotal, f.ExchangesCompleted,
		f.ExchangesFailed, f.ExchangesPending, f.TransactionsTotal, f.TransactionsCompleted, f.TransactionsFailed, f.TransactionsPending,
		f.MeanProcessingTime, f.MaxProcessingTime, f.LastProcessingTime} {
		if p == nil || p == (*string)(nil) || p == (*int32)(nil) || p == (*int64)(nil) {
			t.Fatalf("a field of RuntimeStats is missing: %+v", f)
		}
	}
	return f
}

func TestFlowStatsMapping(t *testing.T) {
	now := time.Now()
	st := FlowState{FlowStatus: engine.FlowStatus{ID: "a", State: engine.Started, Since: now.Add(-2 * time.Second),
		Completed: 3, Failed: 1, InFlight: 2, DurationNanos: int64(40 * time.Millisecond), MaxDurationNanos: int64(25 * time.Millisecond),
		LastDurationNanos: int64(3*time.Millisecond + 900*time.Microsecond), LastCompleted: time.UnixMilli(1700000000123), LastFailed: time.UnixMilli(1700000000456)},
		Info: &api.FlowInfo{Name: "A"}}
	f := flowStats("a", st, true, statsOptions{full: true, metadata: true}, nil, now).Flow
	d := f.StatsDetails
	if f.TransactionsTotal != 4 || f.ExchangesPending != 2 || d.Status != "started" || d.UptimeMillis != 2000 || d.Uptime != "2s" ||
		d.MeanProcessingTime != 10 || d.MaxProcessingTime != 25 || d.LastProcessingTime != 3 || d.Timeout != 3000 ||
		d.LastCompleted != 1700000000123 || d.LastFailed != 1700000000456 || f.StatsMetadata == nil || f.StatsMetadata.Name != "A" {
		t.Fatalf("started: %+v %+v %+v", f, d, f.StatsMetadata)
	}
	st.State = engine.Paused
	if d := flowStats("a", st, true, statsOptions{full: true}, nil, now).Flow.StatsDetails; d.Status != "suspended" || d.UptimeMillis != 2000 {
		t.Fatalf("paused: %+v", d)
	}
	st.State, st.Since = engine.Stopped, time.Time{}
	if d := flowStats("a", st, true, statsOptions{full: true}, nil, now).Flow.StatsDetails; d.Status != "stopped" || d.UptimeMillis != 0 || d.Uptime != "0" {
		t.Fatalf("stopped: %+v", d)
	}
	f = flowStats("x", FlowState{}, false, statsOptions{full: true, metadata: true}, nil, now).Flow
	if f.StatsDetails.Status != "unconfigured" || f.StatsMetadata != nil || f.TransactionsTotal != 0 || f.StatsDetails.Uptime != "0" {
		t.Fatalf("unconfigured: %+v %+v", f, f.StatsDetails)
	}
	if f := flowStats("a", st, true, statsOptions{}, nil, now).Flow; f.StatsDetails != nil || f.StatsMetadata != nil {
		t.Fatalf("basic: %+v", f)
	}
	steps := []api.NodeInfo{{ID: "in"}, {ID: "block"}, {ID: "inner", Block: "block"}, {ID: "audit", Interceptor: true}, {ID: "out"}}
	list := []FlowState{
		{FlowStatus: engine.FlowStatus{State: engine.Started, Completed: 1, Failed: 2, InFlight: 3}, Info: &api.FlowInfo{Steps: steps}},
		{FlowStatus: engine.FlowStatus{State: engine.Paused, Completed: 10}, Info: &api.FlowInfo{Steps: steps}},
	}
	sum := integrationStats(list, 1500*time.Millisecond, 7, 12.5)
	if sum.StartedFlows != 1 || sum.StartedSteps != 3 || sum.TransactionsTotal != 13 || sum.ExchangesCompleted != 11 || sum.ExchangesPending != 3 ||
		sum.UptimeMillis != 1500 || sum.Uptime != "2s" || sum.TotalThreads != 7 || sum.MemoryUsage != 12.5 || sum.Status != "started" {
		t.Fatalf("integration: %+v", sum)
	}
	// A percentage with at most two decimals, as JSON writes it.
	m := memoryUsage()
	if text := strconv.FormatFloat(m, 'f', -1, 64); m <= 0 || m > 100 || strings.Contains(text, ".") && len(text)-strings.Index(text, ".") > 3 {
		t.Fatalf("memory usage %v", m)
	}
}

func TestGatewayStatsRoutesNeedToken(t *testing.T) {
	a := startFlowAPI(t, nil)
	routes := [][2]string{
		{"GET", flowPath("x", "stats")}, {"GET", "/api/integration/stats/flows"}, {"POST", "/api/integration/statsbyflowids"},
		{"POST", flowPath("x", "stats/reset")}, {"POST", "/api/integration/stats/reset"}, {"GET", "/api/integration/stats"},
	}
	for _, r := range routes {
		if rec := call(a.h, r[0], r[1], "x"); rec.Code != 401 {
			t.Errorf("%s %s without a token: %d", r[0], r[1], rec.Code)
		}
		if rec := a.do(r[0], r[1], "x"); rec.Code != 200 {
			t.Errorf("%s %s with a token: %d %s", r[0], r[1], rec.Code, rec.Body.String())
		}
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayFlowStatsCounts(t *testing.T) {
	a := startFlowAPI(t, nil)
	act, doc := statsFlows(t)
	a.installed(t, "orders", doc("orders"))
	began := time.Now().UnixMilli()
	for _, body := range []any{5 * time.Millisecond, 30 * time.Millisecond, "fail", "fail", time.Millisecond} {
		a.send(t, "orders", body)
	}
	ended := time.Now().UnixMilli()
	flow := a.flowStats(t, "orders", "FullStats", "true")
	keys(t, flow, true)
	counts(t, flow, 3, 2, 0)
	for _, k := range []string{"lastCompleted", "lastFailed"} {
		if v := num(t, flow, k); v < began || v > ended {
			t.Errorf("%s %d not within %d..%d", k, v, began, ended)
		}
	}
	mean, maxTime, last := num(t, flow, "meanProcessingTime"), num(t, flow, "maxProcessingTime"), num(t, flow, "lastProcessingTime")
	if maxTime < 30 || last < 1 || maxTime < last || mean < 0 || mean > maxTime || mean < 7 {
		t.Errorf("processing times: mean %d, max %d, last %d", mean, maxTime, last)
	}
	// The backend's record reads it.
	if c := a.clientStats(t, "orders"); *c.Status != "started" || *c.Timeout != 3000 || *c.TransactionsCompleted != 3 || *c.ExchangesFailed != 2 || *c.UptimeMillis <= 0 {
		t.Errorf("as the backend reads it: %+v", c)
	}

	// A message held in a step is pending until it is released.
	done := a.hold(t, act, "orders")
	counts(t, a.flowStats(t, "orders"), 3, 2, 1)
	close(act.release)
	<-done
	await(t, func() bool { return stateOf(a.f, "orders").Completed == 4 })
	counts(t, a.flowStats(t, "orders"), 4, 2, 0)
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayFlowStatsHeaders(t *testing.T) {
	a := startFlowAPI(t, nil)
	_, doc := statsFlows(t)
	a.installed(t, "orders", withFields(t, doc("orders"), map[string]any{"name": "Orders", "options": map[string]any{"version": 3, "tenant": "acme", "environment": "test"}}))
	a.installed(t, "plain", doc("plain"))
	a.send(t, "orders", time.Millisecond)

	keys(t, a.flowStats(t, "orders"), false)
	keys(t, a.flowStats(t, "orders", "FullStats", "false"), false)
	keys(t, a.flowStats(t, "orders", "FullStats", "yes"), false) // not a boolean: the default
	keys(t, a.flowStats(t, "orders", "FullStats", "TRUE"), true)
	keys(t, a.flowStats(t, "orders", "FullStats", "True", "IncludeSteps", "true", "filter", "_throttling"), true)
	flow := a.flowStats(t, "orders", "FullStats", "true", "IncludeMetaData", "tRuE")
	keys(t, flow, true, "name", "version", "tenant", "environment")
	if flow["name"] != "Orders" || flow["version"] != "3" || flow["tenant"] != "acme" || flow["environment"] != "test" {
		t.Fatalf("metadata: %v", flow)
	}
	keys(t, a.flowStats(t, "orders", "IncludeMetaData", "true"), false, "name", "version", "tenant", "environment")
	// A flow without a name or options has no metadata.
	keys(t, a.flowStats(t, "plain", "IncludeMetaData", "true"), false)
	// Key order as the Assimbly gateway writes them.
	body := a.do("GET", flowPath("orders", "stats"), "", "FullStats", "true", "IncludeMetaData", "true").Body.String()
	at := -1
	for _, k := range append(append(append([]string{}, basicStatsKeys...), fullStatsKeys...), "environment", "name", "tenant", "version") {
		i := strings.Index(body, `"`+k+`":`)
		if i < at {
			t.Fatalf("%s out of order in %s", k, body)
		}
		at = i
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayFlowStatsStates(t *testing.T) {
	a := startFlowAPI(t, nil)
	_, doc := statsFlows(t)
	full := []string{"FullStats", "true"}
	a.installed(t, "orders", doc("orders"))
	a.send(t, "orders", time.Millisecond)
	a.send(t, "orders", "fail")

	flow := a.flowStats(t, "orders", full...)
	first := num(t, flow, "uptimeMillis")
	if flow["status"] != "started" || first < 0 {
		t.Fatalf("started: %v", flow)
	}
	await(t, func() bool { return num(t, a.flowStats(t, "orders", full...), "uptimeMillis") > first })
	if up := a.flowStats(t, "orders", full...)["uptime"]; up == "0" {
		t.Errorf("uptime %v while started", up)
	}

	a.lifecycle(t, "GET", "orders", "pause", 200, "pause")
	flow = a.flowStats(t, "orders", full...)
	if flow["status"] != "suspended" || num(t, flow, "uptimeMillis") <= 0 {
		t.Fatalf("suspended: %v", flow)
	}
	counts(t, flow, 1, 1, 0)
	a.lifecycle(t, "GET", "orders", "resume", 200, "resume")
	counts(t, a.flowStats(t, "orders"), 1, 1, 0)

	a.lifecycle(t, "GET", "orders", "stop", 200, "stop")
	flow = a.flowStats(t, "orders", full...)
	if flow["status"] != "stopped" || num(t, flow, "uptimeMillis") != 0 || flow["uptime"] != "0" {
		t.Fatalf("stopped: %v", flow)
	}
	counts(t, flow, 1, 1, 0)
	a.lifecycle(t, "GET", "orders", "start", 200, "start")
	counts(t, a.flowStats(t, "orders"), 1, 1, 0)
	if c := a.clientStats(t, "orders"); *c.Status != "started" {
		t.Fatalf("started again: %+v", c)
	}

	// An install again is a new runner: its counts start at zero.
	a.installed(t, "orders", doc("orders"))
	counts(t, a.flowStats(t, "orders"), 0, 0, 0)

	// Not installed: zeros and unconfigured, never an error.
	a.lifecycle(t, "DELETE", "orders", "uninstall", 200, "stop")
	for _, id := range []string{"orders", "never"} {
		flow = a.flowStats(t, id, append(full, "IncludeMetaData", "true")...)
		keys(t, flow, true)
		counts(t, flow, 0, 0, 0)
		if flow["status"] != "unconfigured" || num(t, flow, "uptimeMillis") != 0 || num(t, flow, "lastCompleted") != 0 {
			t.Fatalf("not installed: %v", flow)
		}
		if c := a.clientStats(t, id); *c.Status != "unconfigured" {
			t.Fatalf("as the backend reads it: %+v", c)
		}
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayFlowsStats(t *testing.T) {
	a := startFlowAPI(t, nil)
	_, doc := statsFlows(t)
	if rec := a.do("GET", "/api/integration/stats/flows", ""); rec.Body.String() != "[]" {
		t.Fatalf("none installed: %d %s", rec.Code, rec.Body.String())
	}
	for _, id := range []string{"b", "c", "a"} {
		a.installed(t, id, doc(id))
	}
	a.send(t, "b", time.Millisecond)
	a.send(t, "b", "fail")
	a.lifecycle(t, "GET", "c", "stop", 200, "stop")

	list := statsList(t, a.do("GET", "/api/integration/stats/flows", ""))
	if len(list) != 3 || list[0]["id"] != "a" || list[1]["id"] != "b" || list[2]["id"] != "c" {
		t.Fatalf("list: %v", list)
	}
	for _, flow := range list {
		keys(t, flow, true)
	}
	counts(t, list[1], 1, 1, 0)
	if list[0]["status"] != "started" || list[2]["status"] != "stopped" {
		t.Fatalf("states: %v", list)
	}
	for _, flow := range statsList(t, a.do("GET", "/api/integration/stats/flows", "", "FullStats", "False")) {
		keys(t, flow, false)
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayStatsByFlowIDs(t *testing.T) {
	a := startFlowAPI(t, nil)
	_, doc := statsFlows(t)
	for _, id := range []string{"a", "b"} {
		a.installed(t, id, doc(id))
	}
	a.send(t, "b", time.Millisecond)

	list := statsList(t, a.do("POST", "/api/integration/statsbyflowids", " b, ,a,,nope , b", "filter", "_throttling", "Content-Type", "text/plain"))
	if len(list) != 3 || list[0]["id"] != "b" || list[1]["id"] != "a" || list[2]["id"] != "nope" {
		t.Fatalf("list: %v", list)
	}
	for _, flow := range list {
		keys(t, flow, true)
	}
	counts(t, list[0], 1, 0, 0)
	if list[0]["status"] != "started" || list[2]["status"] != "unconfigured" {
		t.Fatalf("states: %v", list)
	}
	counts(t, list[2], 0, 0, 0)
	for _, body := range []string{"", " , "} {
		if rec := a.do("POST", "/api/integration/statsbyflowids", body); rec.Code != 200 || rec.Body.String() != "[]" {
			t.Fatalf("body %q: %d %s", body, rec.Code, rec.Body.String())
		}
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayStatsReset(t *testing.T) {
	logs := &lockedBuffer{}
	a := startFlowAPI(t, logs)
	act, doc := statsFlows(t)
	full := []string{"FullStats", "true"}
	for _, id := range []string{"a", "b"} {
		a.installed(t, id, doc(id))
		a.send(t, id, 2*time.Millisecond)
		a.send(t, id, "fail")
	}
	done := a.hold(t, act, "a")

	rec := a.do("POST", flowPath("a", "stats/reset"), "{}", "Accept", "application/json", "Content-Type", "application/json")
	var env gateway.Envelope
	readJSON(t, rec, &env)
	if env.Status != 200 || env.Message != "success" || env.Path != "/integration/flow/{flowId}/stats/reset" {
		t.Fatalf("reset: %s", rec.Body.String())
	}
	flow := a.flowStats(t, "a", full...)
	counts(t, flow, 0, 0, 1) // the message in flight stays
	for _, k := range []string{"lastCompleted", "lastFailed", "meanProcessingTime", "maxProcessingTime", "lastProcessingTime"} {
		if num(t, flow, k) != 0 {
			t.Errorf("%s after a reset: %v", k, flow)
		}
	}
	if flow["status"] != "started" || num(t, flow, "uptimeMillis") <= 0 {
		t.Errorf("a reset changed the lifecycle: %v", flow)
	}
	counts(t, a.flowStats(t, "b"), 1, 1, 0)
	close(act.release)
	<-done
	await(t, func() bool { return stateOf(a.f, "a").Completed == 1 })
	a.send(t, "a", "fail")
	counts(t, a.flowStats(t, "a"), 1, 1, 0)

	// Without a body, and for an id that is not installed, as the Assimbly gateway.
	for _, id := range []string{"a", "nope"} {
		if rec := a.do("POST", flowPath(id, "stats/reset"), ""); rec.Code != 200 || rec.Body.String() != "success" {
			t.Fatalf("reset %s: %d %s", id, rec.Code, rec.Body.String())
		}
	}
	counts(t, a.flowStats(t, "a"), 0, 0, 0)
	counts(t, a.flowStats(t, "b"), 1, 1, 0)

	if rec := a.do("POST", "/api/integration/stats/reset", "{}"); rec.Code != 200 || rec.Body.String() != "success" {
		t.Fatalf("reset all: %d %s", rec.Code, rec.Body.String())
	}
	for _, flow := range statsList(t, a.do("GET", "/api/integration/stats/flows", "")) {
		counts(t, flow, 0, 0, 0)
	}
	a.send(t, "b", time.Millisecond)
	counts(t, a.flowStats(t, "b"), 1, 0, 0)
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	for _, line := range []string{`"msg":"gateway stats reset","flow_id":"a","user":"admin","installed":true`,
		`"msg":"gateway stats reset","flow_id":"nope","user":"admin","installed":false`,
		`"msg":"gateway stats reset","flows":2,"user":"admin"`} {
		if !strings.Contains(out, line) {
			t.Errorf("not logged: %s\n%s", line, out)
		}
	}
}

func TestGatewayIntegrationStats(t *testing.T) {
	a := startFlowAPI(t, nil)
	_, doc := statsFlows(t)
	read := func() gateway.IntegrationStats {
		t.Helper()
		var s gateway.IntegrationStats
		readJSON(t, a.do("GET", "/api/integration/stats", ""), &s)
		return s
	}
	s := read()
	if s.Status != "started" || s.StartedFlows != 0 || s.StartedSteps != 0 || s.TransactionsTotal != 0 || s.TotalThreads <= 0 ||
		s.MemoryUsage <= 0 || s.MemoryUsage > 100 || s.CPULoadLastMinute != 0 || s.Uptime == "" {
		t.Fatalf("empty: %+v", s)
	}
	await(t, func() bool { return read().UptimeMillis > 0 })
	for _, id := range []string{"a", "b", "c"} {
		a.installed(t, id, doc(id))
	}
	a.send(t, "a", time.Millisecond)
	a.send(t, "b", "fail")
	a.send(t, "c", time.Millisecond)
	if s = read(); s.StartedFlows != 3 || s.StartedSteps != 9 {
		t.Fatalf("three started: %+v", s)
	}
	a.lifecycle(t, "GET", "c", "stop", 200, "stop")
	a.lifecycle(t, "GET", "b", "pause", 200, "pause")
	s = read()
	if s.StartedFlows != 1 || s.StartedSteps != 3 {
		t.Fatalf("one started: %+v", s)
	}
	// The sums are those of the flows, also of those not started.
	var sum gateway.IntegrationStats
	for _, flow := range statsList(t, a.do("GET", "/api/integration/stats/flows", "")) {
		sum.ExchangesCompleted += num(t, flow, "exchangesCompleted")
		sum.ExchangesFailed += num(t, flow, "exchangesFailed")
		sum.TransactionsTotal += num(t, flow, "transactionsTotal")
	}
	if s.ExchangesCompleted != 2 || s.ExchangesFailed != 1 || s.TransactionsTotal != 3 || s.ExchangesTotal != 3 ||
		sum.ExchangesCompleted != s.ExchangesCompleted || sum.ExchangesFailed != s.ExchangesFailed || sum.TransactionsTotal != s.TransactionsTotal {
		t.Fatalf("sums: %+v, flows %+v", s, sum)
	}
	a.lifecycle(t, "DELETE", "a", "uninstall", 200, "stop")
	if s = read(); s.StartedFlows != 0 || s.StartedSteps != 0 || s.TransactionsTotal != 2 {
		t.Fatalf("after an uninstall: %+v", s)
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayFlowsStatsPublic(t *testing.T) {
	a := startFlowAPI(t, nil, "--gateway-public", "GET /api/integration/stats/flows")
	_, doc := statsFlows(t)
	a.installed(t, "orders", doc("orders"))
	// As the Fluxygen backend calls it: no token and no headers.
	list := statsList(t, call(a.h, "GET", "/api/integration/stats/flows", ""))
	if len(list) != 1 || list[0]["id"] != "orders" || list[0]["status"] != "started" {
		t.Fatalf("public list: %v", list)
	}
	for _, r := range [][2]string{{"POST", flowPath("orders", "stats/reset")}, {"POST", "/api/integration/stats/reset"}, {"GET", flowPath("orders", "stats")}} {
		if rec := call(a.h, r[0], r[1], "{}"); rec.Code != 401 {
			t.Errorf("%s %s without a token: %d", r[0], r[1], rec.Code)
		}
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}
