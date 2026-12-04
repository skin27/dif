// Package gateway_test replays the Fluxygen app against DIF in gateway mode:
// a client that mirrors GatewayClient.java of the app's backend (see
// client_test.go) talks to a real service over HTTP, and every scenario
// asserts what the Java callers read. It uses only the exported API.
package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"dif/internal/service"
)

// The four calls the app makes without a token, as --gateway-public lines.
var appPublic = []string{
	"GET /api/integration/stats/flows",
	"GET /api/integration/list/flows",
	"POST /api/integration/collectors/add",
	"DELETE /api/integration/collectors/remove",
}

// user is the one user of the users file of the tests. The digest is what the
// app sends verbatim; it is not a real bcrypt digest.
var user = credentials{email: "ops@example.com", digest: "$2a$12$contracttestdigestnotarealhashxxxxxxxxxxxxxxxxxxxxxx"}

// publicArgs are the --gateway-public flags of the app's four calls.
func publicArgs() []string {
	var args []string
	for _, p := range appPublic {
		args = append(args, "--gateway-public", p)
	}
	return args
}

// writeUsers writes the users file of user into dir.
func writeUsers(t *testing.T, dir string) string {
	t.Helper()
	data, _ := json.Marshal(map[string]any{"users": []map[string]any{{"email": user.email, "passwordDigest": user.digest, "disabled": false}}})
	path := filepath.Join(dir, "users.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// clearEnv unsets the gateway's environment variables for the test, so that
// tokens are signed with a random key per process and no API login exists.
func clearEnv(t *testing.T) {
	for _, name := range []string{service.GatewayUsernameEnv, service.GatewayPasswordEnv, service.GatewaySecretEnv} {
		for _, v := range []string{name, name + "_FILE"} {
			t.Setenv(v, "")
			os.Unsetenv(v)
		}
	}
}

// syncBuffer collects the log of a service.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// gw is a service in gateway mode with its management API served over HTTP.
type gw struct {
	s    *service.Service
	srv  *httptest.Server
	logs *syncBuffer
	stop func()
}

// start runs a service in gateway mode with args, waits until it is ready
// and serves its management API.
func start(t *testing.T, args ...string) *gw {
	t.Helper()
	noEnv := func(string) string { return "" }
	o, err := service.ParseOptions(append([]string{"--gateway-address", "127.0.0.1:0", "--shutdown-timeout=3s"}, args...), noEnv, false)
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	s := service.New(o, logs)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	ready := func() bool {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		return rec.Code == http.StatusOK
	}
	for deadline := time.Now().Add(10 * time.Second); !ready(); {
		select {
		case err := <-done:
			cancel()
			t.Fatalf("the service ended before it was ready: %v\n%s", err, logs.String())
		case <-time.After(5 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("the service is not ready\n%s", logs.String())
		}
	}
	srv := httptest.NewServer(s.GatewayHandler())
	g := &gw{s: s, srv: srv, logs: logs}
	var once sync.Once
	g.stop = func() {
		once.Do(func() {
			srv.Close()
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("the service ended with %v\n%s", err, logs.String())
				}
			case <-time.After(15 * time.Second):
				t.Errorf("the service did not stop\n%s", logs.String())
			}
			// Tokens, digests and bodies never reach the log.
			if text := logs.String(); strings.Contains(text, user.digest) || strings.Contains(text, user.basicAuthorization()) {
				t.Errorf("a credential is logged:\n%s", text)
			}
		})
	}
	t.Cleanup(g.stop)
	return g
}

// eventually polls cond until it holds or 10 seconds passed.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("not within 10s: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// timerFlow is a DIL JSON document of the flow id: a timer that produces
// ticks messages, 10 ms apart, by itself, through the action step work to a
// sink.
func timerFlow(id, work string, ticks int) string {
	link := func(id, bound string) map[string]any {
		return map[string]any{"id": id, "bound": bound, "transport": "sync"}
	}
	steps := []map[string]any{
		{"id": id + "-timer", "type": "source", "uri": "timer:tick", "options": map[string]any{"period": 10, "repeatCount": ticks},
			"links": map[string]any{"link": link(work, "out")}},
		{"id": work, "type": "action", "uri": "setbody", "options": map[string]any{"language": "constant", "expression": "tick"},
			"links": map[string]any{"link": []any{link(work, "in"), link(id+"-sink", "out")}}},
		{"id": id + "-sink", "type": "sink", "uri": "passthrough", "links": map[string]any{"link": link(id+"-sink", "in")}},
	}
	doc := map[string]any{"dil": map[string]any{"integrations": map[string]any{"integration": map[string]any{
		"flows": map[string]any{"flow": map[string]any{"id": id, "name": "Contract " + id, "type": "esb",
			"options": map[string]any{"version": 7, "tenant": "acme", "environment": "test"},
			"steps":   map[string]any{"step": steps}}}}}}}
	data, _ := json.Marshal(doc)
	return string(data)
}

// collectors is a body of addCollectors and removeCollectors as
// CollectorsService writes it.
func collectors(flowID string) string {
	return `[{"id":"` + flowID + `_log","flowId":"` + flowID + `","flowVersion":7,"type":"log","events":["org.assimbly","org.camel"],` +
		`"stores":[{"type":"elastic","uri":"http://elasticsearch-test:9200/logs/_doc","usernameEnv":"ELASTICSEARCH_USERNAME","passwordEnv":"ELASTICSEARCH_PASSWORD","expiryInHours":null}],` +
		`"filters":[{"id":null,"filter":"` + flowID + `"}]}]`
}

// installLog is the install report as InstallationService.recordInstallLog
// and stepErrors read it.
type installLog struct {
	Flow struct {
		ID, Name, Event, Message, Time, Status *string
		Installed                              *struct{ Total, Success, Failed *int }
		Steps                                  []struct{ ID, Type, URI, Status, Message *string }
	}
}

func readInstall(t *testing.T, res response) installLog {
	t.Helper()
	var r installLog
	if err := json.Unmarshal([]byte(res.body), &r); err != nil {
		t.Fatalf("install report %d %q: %v", res.status, res.body, err)
	}
	return r
}

func str(p *string) string {
	if p == nil {
		return "<missing>"
	}
	return *p
}

// runtimeStats is InstallationService.RuntimeStats, with the Java types:
// Integer timeout, Long counts and times.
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

// stats reads the stats of flowID as InstallationService.runtimeStats does:
// a 2xx, then body.flow into RuntimeStats. Every field must be there.
func stats(t *testing.T, c *gatewayClient, flowID string) runtimeStats {
	t.Helper()
	res := c.flowStats(user, flowID)
	if !res.successful() {
		t.Fatalf("stats of %s: %d %s", flowID, res.status, res.body)
	}
	var body struct{ Flow runtimeStats }
	if err := json.Unmarshal([]byte(res.body), &body); err != nil {
		t.Fatalf("stats of %s %s: %v", flowID, res.body, err)
	}
	f := body.Flow
	for name, missing := range map[string]bool{"status": f.Status == nil, "timeout": f.Timeout == nil, "uptime": f.Uptime == nil,
		"uptimeMillis": f.UptimeMillis == nil, "lastFailed": f.LastFailed == nil, "lastCompleted": f.LastCompleted == nil,
		"exchangesTotal": f.ExchangesTotal == nil, "exchangesCompleted": f.ExchangesCompleted == nil, "exchangesFailed": f.ExchangesFailed == nil,
		"exchangesPending": f.ExchangesPending == nil, "transactionsTotal": f.TransactionsTotal == nil,
		"transactionsCompleted": f.TransactionsCompleted == nil, "transactionsFailed": f.TransactionsFailed == nil,
		"transactionsPending": f.TransactionsPending == nil, "meanProcessingTime": f.MeanProcessingTime == nil,
		"maxProcessingTime": f.MaxProcessingTime == nil, "lastProcessingTime": f.LastProcessingTime == nil} {
		if missing {
			t.Fatalf("stats of %s have no %s: %s", flowID, name, res.body)
		}
	}
	return f
}

// completed polls the stats of flowID until exchangesCompleted is n.
func completed(t *testing.T, c *gatewayClient, flowID string, n int64) runtimeStats {
	t.Helper()
	var last runtimeStats
	eventually(t, fmt.Sprintf("%s completed %d", flowID, n), func() bool {
		last = stats(t, c, flowID)
		return *last.ExchangesCompleted == n
	})
	return last
}

// status reads flow.status of the info of flowID as FlowService.runtimeState
// does: unconfigured when the call fails or it is missing.
func status(t *testing.T, c *gatewayClient, flowID string) string {
	t.Helper()
	res := c.flowInfo(user, flowID)
	if !res.successful() {
		return "unconfigured"
	}
	var body struct{ Flow struct{ Status *string } }
	if err := json.Unmarshal([]byte(res.body), &body); err != nil {
		t.Fatalf("info of %s %q: %v", flowID, res.body, err)
	}
	if body.Flow.Status == nil || *body.Flow.Status == "" {
		return "unconfigured"
	}
	return *body.Flow.Status
}

// overview reads stats/flows as FlowOverviewCollector.readRuntime does: by
// item.flow.id.
func overview(t *testing.T, c *gatewayClient) map[string]map[string]any {
	t.Helper()
	res := c.flowsStats()
	if !res.successful() {
		t.Fatalf("stats/flows: %d %s", res.status, res.body)
	}
	var items []struct{ Flow map[string]any }
	if err := json.Unmarshal([]byte(res.body), &items); err != nil {
		t.Fatalf("stats/flows %q: %v", res.body, err)
	}
	out := map[string]map[string]any{}
	for _, it := range items {
		if id, ok := it.Flow["id"].(string); ok {
			out[id] = it.Flow
		}
	}
	return out
}

// listed reads list/flows as InstallationService.productionLimitReached
// does: the id of each entry.
func listed(t *testing.T, c *gatewayClient) []string {
	t.Helper()
	res := c.installedFlows()
	if !res.successful() {
		t.Fatalf("list/flows: %d %s", res.status, res.body)
	}
	var items []struct{ ID string }
	if err := json.Unmarshal([]byte(res.body), &items); err != nil {
		t.Fatalf("list/flows %q: %v", res.body, err)
	}
	ids := []string{}
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	return ids
}

// 1. The happy path, in the order the app takes it.
func TestContractHappyPath(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	g := start(t, append([]string{"--gateway-users", writeUsers(t, dir)}, publicArgs()...)...)
	c := newClient(g.srv.URL)

	// GatewayClient.authenticate, as authenticated does before its first call.
	if _, failed := c.authenticate(user); failed != nil {
		t.Fatalf("db/authenticate: %d %s", failed.status, failed.body)
	}

	// InstallationService.deploy: removeStandard, addStandard (answers not
	// read), then CollectorsService.syncTracing: remove must be a 2xx or 404,
	// add a 2xx.
	if res := c.removeCollectors(collectors("orders")); !res.successful() && res.status != 404 {
		t.Fatalf("collectors/remove: %d %s", res.status, res.body)
	}
	if res := c.addCollectors(collectors("orders")); !res.successful() {
		t.Fatalf("collectors/add: %d %s", res.status, res.body)
	}

	// InstallationService.deploy then recordInstallLog: a 2xx, and the
	// report's flow.
	res := c.install(user, "orders", timerFlow("orders", "work", 3), false)
	if res.status != 200 {
		t.Fatalf("install: %d %s", res.status, res.body)
	}
	r := readInstall(t, res)
	if str(r.Flow.ID) != "orders" || str(r.Flow.Name) == "<missing>" || str(r.Flow.Event) != "start" ||
		str(r.Flow.Message) != "Started flow successfully" || !strings.HasSuffix(str(r.Flow.Time), " milliseconds") || str(r.Flow.Status) != "success" {
		t.Fatalf("install report: %s", res.body)
	}
	if in := r.Flow.Installed; in == nil || in.Total == nil || in.Success == nil || in.Failed == nil || *in.Total != 3 || *in.Success != 3 || *in.Failed != 0 {
		t.Fatalf("install report counts: %s", res.body)
	}
	want := [][3]string{{"orders-timer", "source", "timer:tick"}, {"work", "action", "setbody"}, {"orders-sink", "sink", "passthrough"}}
	if len(r.Flow.Steps) != len(want) {
		t.Fatalf("install report steps: %s", res.body)
	}
	for i, s := range r.Flow.Steps {
		if [3]string{str(s.ID), str(s.Type), str(s.URI)} != want[i] || str(s.Status) != "success" {
			t.Errorf("step %d: %s", i, res.body)
		}
	}

	// FlowService.runtimeState
	if st := status(t, c, "orders"); st != "started" {
		t.Fatalf("info after install: %s", st)
	}
	// InstallationService.runtimeStats: the three ticks.
	s := completed(t, c, "orders", 3)
	if str(s.Status) != "started" || *s.Timeout != 3000 || *s.ExchangesTotal != 3 || *s.ExchangesFailed != 0 || *s.LastCompleted == 0 || *s.UptimeMillis <= 0 {
		t.Fatalf("stats after three ticks: %+v", s)
	}

	// PassthroughController.suspend and resume relay the answer; a 2xx
	// refreshes the overview with flowStats.
	if res := c.suspend(user, "orders"); res.status != 200 {
		t.Fatalf("pause: %d %s", res.status, res.body)
	}
	if st := status(t, c, "orders"); st != "suspended" {
		t.Fatalf("info after pause: %s", st)
	}
	if res := c.resume(user, "orders"); res.status != 200 {
		t.Fatalf("resume: %d %s", res.status, res.body)
	}
	if st := status(t, c, "orders"); st != "started" {
		t.Fatalf("info after resume: %s", st)
	}

	// PassthroughController.resetStats relays the answer.
	if res := c.resetStats(user, "orders"); res.status != 200 {
		t.Fatalf("stats/reset: %d %s", res.status, res.body)
	}
	s = stats(t, c, "orders")
	if *s.ExchangesTotal != 0 || *s.ExchangesCompleted != 0 || *s.TransactionsTotal != 0 || *s.LastCompleted != 0 || *s.MaxProcessingTime != 0 {
		t.Fatalf("stats after reset: %+v", s)
	}

	// ResourcesController: a 200 with a JSON body, relayed.
	if res := c.resources(user); res.status != 200 || !strings.HasPrefix(res.contentType, "application/json") || !strings.Contains(res.body, `"startedFlows":1`) {
		t.Fatalf("resources: %d %s %s", res.status, res.contentType, res.body)
	}

	// FlowOverviewCollector.readRuntime and reported(JsonNode), no token.
	o := overview(t, c)
	f, ok := o["orders"]
	if !ok || len(o) != 1 || f["status"] != "started" || f["exchangesCompleted"] != 0.0 || f["timeout"] != 3000.0 {
		t.Fatalf("stats/flows: %v", o)
	}
	if _, ok := f["uptimeMillis"].(float64); !ok {
		t.Fatalf("stats/flows uptimeMillis is not a number: %v", f)
	}
	for _, k := range []string{"exchangesPending", "exchangesFailed", "exchangesTotal", "lastCompleted", "lastFailed"} {
		if _, ok := f[k].(float64); !ok {
			t.Errorf("stats/flows %s: %v", k, f[k])
		}
	}
	if _, ok := f["uptime"].(string); !ok {
		t.Errorf("stats/flows uptime: %v", f["uptime"])
	}
	// InstallationService.productionLimitReached, no token.
	if ids := listed(t, c); len(ids) != 1 || ids[0] != "orders" {
		t.Fatalf("list/flows: %v", ids)
	}

	// InstallationService.stop: uninstall, and on a 2xx removeStandard.
	if res := c.uninstall(user, "orders", true); res.status != 200 {
		t.Fatalf("uninstall: %d %s", res.status, res.body)
	}
	if res := c.removeCollectors(collectors("orders")); !res.successful() {
		t.Fatalf("collectors/remove after uninstall: %d %s", res.status, res.body)
	}
	if st := status(t, c, "orders"); st != "unconfigured" {
		t.Fatalf("info after uninstall: %s", st)
	}
	if ids := listed(t, c); len(ids) != 0 {
		t.Fatalf("list/flows after uninstall: %v", ids)
	}
	if c.logins != 1 {
		t.Errorf("logged in %d times, want 1", c.logins)
	}
	g.stop()
	if text := g.logs.String(); strings.Count(text, "gateway collectors call ignored") != 3 || strings.Contains(text, "elasticsearch-test") {
		t.Errorf("collectors log:\n%s", text)
	}
}

// 2. A rejected install: a step that cannot be built.
func TestContractRejectedInstall(t *testing.T) {
	clearEnv(t)
	g := start(t, append([]string{"--gateway-users", writeUsers(t, t.TempDir())}, publicArgs()...)...)
	c := newClient(g.srv.URL)
	doc := strings.Replace(timerFlow("broken", "work", 1), `"uri":"setbody"`, `"uri":"nosuchstep"`, 1)
	res := c.install(user, "broken", doc, false)
	// InstallationService.deploy: a 400 with flow.message is InstallRejected,
	// and stepErrors lists the steps with status "error".
	if res.status != 400 {
		t.Fatalf("install: %d %s", res.status, res.body)
	}
	r := readInstall(t, res)
	if r.Flow.Message == nil || *r.Flow.Message == "" || str(r.Flow.Status) != "failed" || str(r.Flow.ID) != "broken" {
		t.Fatalf("report: %s", res.body)
	}
	var failed []string
	for _, s := range r.Flow.Steps {
		if str(s.Status) == "error" {
			if s.Message == nil || *s.Message == "" {
				t.Errorf("step %s without a message: %s", str(s.ID), res.body)
			}
			failed = append(failed, str(s.ID))
		}
	}
	if len(failed) != 1 || failed[0] != "work" {
		t.Fatalf("failed steps %v: %s", failed, res.body)
	}
	if in := r.Flow.Installed; in == nil || in.Failed == nil || *in.Failed != 1 {
		t.Errorf("installed counts: %s", res.body)
	}
	if st := status(t, c, "broken"); st != "unconfigured" {
		t.Errorf("info: %s", st)
	}
	if ids := listed(t, c); len(ids) != 0 {
		t.Errorf("list/flows: %v", ids)
	}
}

// 3. A token the gateway no longer accepts, after a restart with a new
// signing key: the client logs in once more and the call succeeds. Wrong
// credentials are refused.
func TestContractTokenRestart(t *testing.T) {
	clearEnv(t) // no DIF_GATEWAY_SECRET: a random key per process
	users := writeUsers(t, t.TempDir())
	first := start(t, "--gateway-users", users)
	c := newClient(first.srv.URL)
	if st := status(t, c, "none"); st != "unconfigured" || c.logins != 1 {
		t.Fatalf("first: %s after %d logins", st, c.logins)
	}
	first.stop()

	second := start(t, "--gateway-users", users)
	c.base = second.srv.URL // the same gateway.hosts entry, a new process
	stale := c.tokens[user]
	if res := c.attempt(http.MethodGet, flow("none", "info"), stale, nil, nil); res.status != 401 {
		t.Fatalf("stale token: %d %s", res.status, res.body)
	}
	// GatewayClient.authenticated: 401, authenticate, retry.
	res := c.flowInfo(user, "none")
	if res.status != 200 || c.logins != 2 || c.tokens[user] == stale {
		t.Fatalf("retried: %d %s after %d logins", res.status, res.body, c.logins)
	}
	// And the fresh token is used from then on.
	if res := c.flowInfo(user, "none"); res.status != 200 || c.logins != 2 {
		t.Fatalf("again: %d after %d logins", res.status, c.logins)
	}

	// GatewayClient.authenticate throws on anything but a 2xx.
	for _, wrong := range []credentials{{user.email, user.digest + "x"}, {"nobody@example.com", user.digest}} {
		token, failed := c.authenticate(wrong)
		if failed == nil || failed.status != 401 || failed.body != "Invalid authentication" || token != "" {
			t.Errorf("wrong credentials %s: %+v", wrong.email, failed)
		}
	}
	// The retry gives up after one more login, with what that login said.
	bad := credentials{user.email, "wrong"}
	c.tokens[bad] = stale
	if res := c.flowInfo(bad, "none"); res.status != 401 || res.body != "Invalid authentication" {
		t.Errorf("retry with wrong credentials: %d %q", res.status, res.body)
	}
}

// 4. Secure by default: the app's four calls without a token are closed
// unless listed in --gateway-public.
func TestContractPublicCalls(t *testing.T) {
	clearEnv(t)
	users := writeUsers(t, t.TempDir())
	calls := func(c *gatewayClient) map[string]response {
		return map[string]response{
			"flowsStats":       c.flowsStats(),
			"installedFlows":   c.installedFlows(),
			"addCollectors":    c.addCollectors(collectors("x")),
			"removeCollectors": c.removeCollectors(collectors("x")),
		}
	}
	closed := start(t, "--gateway-users", users)
	for name, res := range calls(newClient(closed.srv.URL)) {
		if res.status != 401 {
			t.Errorf("%s without --gateway-public: %d %s", name, res.status, res.body)
		}
	}
	closed.stop()

	open := start(t, append([]string{"--gateway-users", users}, publicArgs()...)...)
	c := newClient(open.srv.URL)
	for name, res := range calls(c) {
		if !res.successful() {
			t.Errorf("%s with --gateway-public: %d %s", name, res.status, res.body)
		}
	}
	// Every other call still needs a token.
	for _, call := range [][2]string{
		{"GET", flow("x", "info")}, {"GET", flow("x", "stats")}, {"POST", flow("x", "install")}, {"GET", "/api/integration/stats"},
		{"POST", "/api/integration/stats/flows"}, {"GET", "/api/integration/list/flows/details"}, {"GET", "/api/integration/collectors/add"},
		{"GET", "/api/account"}, {"GET", "/api/cache/installed-flows"},
	} {
		if res := c.exchange(call[0], call[1], nil, nil); res.status != 401 {
			t.Errorf("%s %s without a token: %d", call[0], call[1], res.status)
		}
	}
}

// 5. Installing an installed id again replaces its flow: the new document
// runs and its counts start at zero.
func TestContractReplace(t *testing.T) {
	clearEnv(t)
	g := start(t, append([]string{"--gateway-users", writeUsers(t, t.TempDir())}, publicArgs()...)...)
	c := newClient(g.srv.URL)
	if res := c.install(user, "orders", timerFlow("orders", "work", 3), false); res.status != 200 {
		t.Fatalf("install: %d %s", res.status, res.body)
	}
	completed(t, c, "orders", 3)

	res := c.install(user, "orders", timerFlow("orders", "work-v2", 2), false)
	if res.status != 200 {
		t.Fatalf("replace: %d %s", res.status, res.body)
	}
	r := readInstall(t, res)
	if len(r.Flow.Steps) != 3 || str(r.Flow.Steps[1].ID) != "work-v2" {
		t.Fatalf("replace report: %s", res.body)
	}
	// Counted from zero: never more than the two ticks of the new document.
	if s := stats(t, c, "orders"); *s.ExchangesTotal > 2 {
		t.Fatalf("counts carried over: %+v", s)
	}
	completed(t, c, "orders", 2)
	if st := status(t, c, "orders"); st != "started" {
		t.Errorf("info: %s", st)
	}
	if ids := listed(t, c); len(ids) != 1 {
		t.Errorf("list/flows: %v", ids)
	}
}

// 6. With an install directory a flow outlives the process.
func TestContractPersistence(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	args := append([]string{"--gateway-users", writeUsers(t, dir), "--install-dir", filepath.Join(dir, "installed")}, publicArgs()...)
	first := start(t, args...)
	c := newClient(first.srv.URL)
	if res := c.install(user, "orders", timerFlow("orders", "work", 3), false); res.status != 200 {
		t.Fatalf("install: %d %s", res.status, res.body)
	}
	completed(t, c, "orders", 3)
	first.stop()

	second := start(t, args...)
	c.base = second.srv.URL
	if ids := listed(t, c); len(ids) != 1 || ids[0] != "orders" {
		t.Fatalf("list/flows after restart: %v", ids)
	}
	if st := status(t, c, "orders"); st != "started" || c.logins != 2 {
		t.Fatalf("info after restart: %s after %d logins", st, c.logins)
	}
	// Counted from zero, and the timer ticks again.
	completed(t, c, "orders", 3)
}

// 7. The calls of GatewayClient that DIF does not serve answer 404 or 405
// with a valid token, never a 500 or a hang; those the app sends without a
// token are closed (401) unless listed in --gateway-public, and then 404.
func TestContractNotServed(t *testing.T) {
	clearEnv(t)
	g := start(t, append([]string{"--gateway-users", writeUsers(t, t.TempDir())}, publicArgs()...)...)
	c := newClient(g.srv.URL)
	q := map[string]string{"expression": escape("0 0 * * * ?")}
	for _, tc := range []struct {
		name  string
		call  func() response
		token bool
	}{
		{"validateTwoFactorCode", func() response { return c.validateTwoFactorCode(user.email, "123456") }, false},
		{"sendEmail", func() response { return c.sendEmail(`{"to":"a@example.com","subject":"s"}`) }, false},
		{"removeAuthenticator", func() response { return c.removeAuthenticator(user) }, true},
		{"registerAuthenticator", func() response { return c.registerAuthenticator(user, "app.example.com") }, true},
		{"installedFlowsByEndpoint", func() response { return c.installedFlowsByEndpoint(user, "orders", "https", "acme") }, true},
		{"cachedInstalledFlows", func() response { return c.cachedInstalledFlows(user) }, true},
		{"invalidateCache", func() response { return c.invalidateCache(user) }, true},
		{"errors", func() response { return c.errors(user) }, true},
		{"flowErrors", func() response { return c.flowErrors(user, "orders") }, true},
		{"errorDetails", func() response { return c.errorDetails(user, "orders", "work", "1") }, true},
		{"validateXslt", func() response { return c.validateXslt(user, `{}`) }, true},
		{"validateFtp", func() response { return c.validateFtp(user, `{}`) }, true},
		{"validateRegex", func() response { return c.validateRegex(user, `{}`) }, true},
		{"validateExpressions", func() response { return c.validateExpressions(user, `[]`, "true") }, true},
		{"evaluateScript", func() response { return c.evaluateScript(user, `{}`) }, true},
		{"soapActions", func() response { return c.soapActions(user, `{}`) }, true},
		{"validateUrl", func() response {
			return c.validateURL(user, map[string]string{"httpUrl": escape("https://example.com")})
		}, true},
		{"validateCertificate", func() response {
			return c.validateCertificate(user, map[string]string{"httpsUrl": escape("https://example.com")})
		}, true},
		{"validateCron", func() response { return c.validateCron(user, q) }, true},
		{"validateJdbc", func() response { return c.validateJdbc(user, map[string]string{"connectionString": escape("jdbc:x")}) }, true},
		{"catalogSchema", func() response { return c.catalogSchema(user, "component", "file") }, true},
		{"oauth2TokenInfo", func() response { return c.oauth2TokenInfo(user, map[string]string{"id": "x"}) }, true},
	} {
		res := tc.call()
		switch {
		case tc.token && res.status != 404 && res.status != 405:
			t.Errorf("%s: %d %s", tc.name, res.status, res.body)
		case !tc.token && res.status != 401:
			t.Errorf("%s without a token: %d %s", tc.name, res.status, res.body)
		}
	}
	if c.logins != 1 {
		t.Errorf("logged in %d times: a 404 must not look like an expired token", c.logins)
	}
	// Listed as public, the token-less ones are not found either.
	g.stop()
	g = start(t, "--gateway-users", writeUsers(t, t.TempDir()),
		"--gateway-public", "POST /api/authentication/validate", "--gateway-public", "POST /api/email/send")
	c = newClient(g.srv.URL)
	for name, res := range map[string]response{
		"validateTwoFactorCode": c.validateTwoFactorCode(user.email, "123456"),
		"sendEmail":             c.sendEmail(`{}`),
	} {
		if res.status != 404 && res.status != 405 {
			t.Errorf("%s listed as public: %d %s", name, res.status, res.body)
		}
	}
	// The gateway still answers after all of them.
	if res := c.flowInfo(user, "x"); res.status != 200 {
		t.Errorf("info afterwards: %d", res.status)
	}
}

// The example configuration of deploy/ is a gateway the app can use: it
// opens exactly the app's four calls.
func TestContractDeployExample(t *testing.T) {
	o, err := service.ParseOptions([]string{"--config", "../../deploy/gateway.json"}, func(string) string { return "" }, false)
	if err != nil {
		t.Fatal(err)
	}
	if o.GatewayAddress == "" || o.InstallDir == "" || o.GatewayUsers == "" || strings.Join(o.GatewayPublic, "|") != strings.Join(appPublic, "|") {
		t.Errorf("deploy/gateway.json: %+v", o)
	}
	if err := o.Validate(); err != nil {
		t.Error(err)
	}
}
