package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dif/api"
)

// replayOrders is a flow of three orders that all fail at "approve", after
// "charge" counted them.
const replayOrders = `flow orders(version: %d) {
  timer:orders(period: 10, repeatCount: 3) as in
    -> setheader(name: "orderId", value: "order-${body}") as key
    -> setheader(name: "charged", value: "yes") as charge
    -> simplevalidator(expression: "${header.approved} == 'yes'") as approve
    -> log(showBody: true) as archive
}
`

// replayService runs replayOrders as a service with a history and the replay
// token "s3cret", and waits until its three orders failed.
func replayService(t *testing.T, logs io.Writer, args ...string) (*Service, func()) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "orders.dil")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(replayOrders, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(ReplayTokenEnv, "s3cret")
	o := options(t, append([]string{"--file", path}, args...)...)
	o.Channels = &api.ChannelConfig{Directory: filepath.Join(dir, "channels"), History: &api.HistoryConfig{}}
	s := New(o, logs)
	cancel, done := startService(t, s)
	await(t, func() bool {
		_, _, _, flows := s.snapshot()
		return len(flows) == 1 && flows[0].Failed == 3
	})
	return s, func() {
		t.Helper()
		cancel()
		if err := finish(t, done); err != nil {
			t.Fatal(err)
		}
	}
}

// post sends a replay request to the handler of s.
func post(s *Service, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/replay", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func report(t *testing.T, rec *httptest.ResponseRecorder) api.ReplayReport {
	t.Helper()
	var r api.ReplayReport
	if err := json.Unmarshal(rec.Body.Bytes(), &r); rec.Code != http.StatusOK || err != nil {
		t.Fatalf("response %d %s (%v)", rec.Code, rec.Body.String(), err)
	}
	return r
}

// TestMonitorHasNoReplayWithoutAToken: without a replay token the route does
// not exist, whatever is sent to it: the monitor is read-only.
func TestMonitorHasNoReplayWithoutAToken(t *testing.T) {
	s := New(Options{}, &bytes.Buffer{})
	for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodPut, http.MethodDelete} {
		req := httptest.NewRequest(method, "/replay", strings.NewReader(`{"flow":"orders","status":"failed"}`))
		req.Header.Set("Authorization", "Bearer ")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s /replay without a token configured = %d, want 404", method, rec.Code)
		}
	}

	// A running service without the variable: the same.
	dir := t.TempDir()
	path := filepath.Join(dir, "orders.dil")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(replayOrders, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	o := options(t, "--file", path)
	o.Channels = &api.ChannelConfig{Directory: filepath.Join(dir, "channels"), History: &api.HistoryConfig{}}
	s = New(o, io.Discard)
	cancel, done := startService(t, s)
	await(t, func() bool { _, started, _, _ := s.snapshot(); return started })
	if rec := post(s, "Bearer s3cret", `{"flow":"orders","status":"failed"}`); rec.Code != http.StatusNotFound {
		t.Errorf("POST /replay on a service without a token = %d, want 404", rec.Code)
	}
	cancel()
	if err := finish(t, done); err != nil {
		t.Fatal(err)
	}
}

func TestReplayTokenFromTheEnvironment(t *testing.T) {
	t.Setenv(ReplayTokenEnv, "  ")
	if _, err := replayToken(); err == nil || !strings.Contains(err.Error(), "is set but empty") {
		t.Errorf("an empty token: %v", err)
	}
	// A service does not start with it.
	dir := t.TempDir()
	path := filepath.Join(dir, "orders.dil")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(replayOrders, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := New(options(t, "--file", path), io.Discard).Run(t.Context()); err == nil || !strings.Contains(err.Error(), ReplayTokenEnv) {
		t.Errorf("a service with an empty replay token: %v", err)
	}

	os.Unsetenv(ReplayTokenEnv)
	if token, err := replayToken(); token != "" || err != nil {
		t.Errorf("no token = %q, %v", token, err)
	}
	file := filepath.Join(dir, "token")
	if err := os.WriteFile(file, []byte("  from-a-file\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(ReplayTokenEnv+"_FILE", file)
	if token, err := replayToken(); token != "from-a-file" || err != nil {
		t.Errorf("token of a file = %q, %v", token, err)
	}
	if err := os.WriteFile(file, []byte("\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := replayToken(); err == nil {
		t.Error("an empty token file was accepted")
	}
	t.Setenv(ReplayTokenEnv+"_FILE", filepath.Join(dir, "missing"))
	if _, err := replayToken(); err == nil {
		t.Error("a token file that does not exist was accepted")
	}
}

func TestReplayEndpoint(t *testing.T) {
	logs := &lockedBuffer{}
	s, stop := replayService(t, logs)
	const bearer = "Bearer s3cret"
	set := `{"flow":"orders","status":"failed","step":"approve","set":{"approved":"yes"}`

	// Who may.
	for name, token := range map[string]string{"no token": "", "a wrong token": "Bearer s3cres", "a longer token": "Bearer s3cret1", "not a bearer token": "Basic s3cret", "the bare token": "s3cret"} {
		rec := post(s, token, set+"}")
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") == "" || strings.Contains(rec.Body.String(), "s3cret") {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		req := httptest.NewRequest(method, "/replay", nil)
		req.Header.Set("Authorization", bearer)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
			t.Errorf("%s /replay = %d (Allow %q), want 405", method, rec.Code, rec.Header().Get("Allow"))
		}
	}

	// What is asked.
	for name, body := range map[string]string{
		"not JSON":             `flow=orders`,
		"an unknown field":     `{"flow":"orders","status":"failed","token":"x"}`,
		"two requests":         `{"flow":"orders","status":"failed"} {"flow":"orders","status":"failed"}`,
		"nothing selected":     `{}`,
		"a wrong status":       `{"flow":"orders","status":"completed"}`,
		"a flow that is not":   `{"flow":"ordres","status":"failed"}`,
		"metadata as a header": `{"flow":"orders","status":"failed","set":{"metadata.state":"1.14.0"}}`,
		"a state that is not":  `{"state":"7.77.0"}`,
	} {
		if rec := post(s, bearer, body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, rec.Code, rec.Body.String())
		}
	}
	if rec := post(s, bearer, `{"flow":"`+strings.Repeat("x", replayBodyMax)+`"}`); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("a request larger than the limit: %d", rec.Code)
	}
	if rec := post(s, bearer, `{"flow":"ordres","status":"failed"}`); !strings.Contains(rec.Body.String(), "Do you mean: orders?") {
		t.Errorf("an unknown flow: %s", rec.Body.String())
	}

	// A dry run: the three orders, and nothing ran.
	rec := post(s, bearer, set+`,"dryRun":true}`)
	plan := report(t, rec)
	if !plan.DryRun || len(plan.Items) != 3 || plan.More || rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("dry run = %+v, headers %v", plan, rec.Header())
	}
	for _, it := range plan.Items {
		if it.Flow != "orders" || it.FailedAt != "approve" || it.Step != "approve" || it.After || it.Outcome != "" || it.Skipped != "" || it.Error != "" {
			t.Errorf("planned item = %+v", it)
		}
	}
	if _, _, _, flows := s.snapshot(); flows[0].Completed != 0 || flows[0].Failed != 3 {
		t.Errorf("a dry run changed the flow: %+v", flows[0])
	}

	// For real, limited to two of them; then the rest.
	done := report(t, post(s, bearer, set+`,"limit":2}`))
	if len(done.Items) != 2 || !done.More || done.Items[0].Outcome != api.ReplayCompleted || done.Items[1].Outcome != api.ReplayCompleted || done.Items[0].Steps != 2 {
		t.Fatalf("replay of two = %+v", done)
	}
	done = report(t, post(s, bearer, set+"}"))
	if len(done.Items) != 1 || done.More || done.Items[0].Outcome != api.ReplayCompleted || done.Items[0].MessageID != plan.Items[2].MessageID {
		t.Fatalf("replay of the rest = %+v", done)
	}
	if _, _, _, flows := s.snapshot(); flows[0].Completed != 3 || flows[0].Failed != 3 {
		t.Errorf("flow after the replays = %+v, want 3 completed beside the 3 that failed", flows[0])
	}
	if again := report(t, post(s, bearer, set+"}")); len(again.Items) != 0 {
		t.Errorf("a second replay = %+v, want nothing left", again)
	}
	one := report(t, post(s, bearer, `{"messageId":"`+plan.Items[0].MessageID+`"}`))
	if len(one.Items) != 1 || one.Items[0].Skipped != "it was replayed already, and that completed" {
		t.Errorf("the replay of one message again = %+v", one)
	}

	// The history shows the replay, on the route that only reads.
	hist := httptest.NewRecorder()
	s.Handler().ServeHTTP(hist, httptest.NewRequest(http.MethodGet, "/history?status=replayed", nil))
	var replayed []api.HistoryTransition
	if err := json.Unmarshal(hist.Body.Bytes(), &replayed); err != nil || len(replayed) != 3 || replayed[0].Step != "approve" || !strings.Contains(replayed[0].Note, "set approved") {
		t.Errorf("/history?status=replayed = %s (%v)", hist.Body.String(), err)
	}

	// The log: what was asked and what came of it, no value and no token.
	text := logs.String()
	for _, want := range []string{`"msg":"replay"`, `"flow":"orders"`, `"set":"approved"`, `"dry_run":true`, `"completed":2`, `"planned":3`, `"msg":"replay refused"`} {
		if !strings.Contains(text, want) {
			t.Errorf("the log lacks %s", want)
		}
	}
	if strings.Contains(text, "s3cret") || strings.Contains(text, `"yes"`) {
		t.Errorf("the log holds the token or a header value:\n%s", text)
	}

	// While the service replaces its flows, and when it stops: not now.
	s.mu.Lock()
	s.swapping = true
	s.mu.Unlock()
	if rec := post(s, bearer, set+"}"); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "reloading") {
		t.Errorf("during a reload: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := s.replayRunner("orders"); err == nil {
		t.Error("a runner was handed out during a reload")
	}
	s.mu.Lock()
	s.swapping = false
	s.mu.Unlock()
	if r, err := s.replayRunner("orders"); err != nil || r.ID() != "orders" {
		t.Errorf("replayRunner = %v, %v", r, err)
	}
	stop()
	if rec := post(s, bearer, set+"}"); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "stopping") {
		t.Errorf("after the service stopped: %d %s", rec.Code, rec.Body.String())
	}
}

// TestReplayOverTheMonitorListener: the route as a client reaches it, with
// the token read from the environment at start.
func TestReplayOverTheMonitorListener(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := ln.Addr().String()
	ln.Close()
	logs := &lockedBuffer{}
	_, stop := replayService(t, logs, "--monitor-address", address)
	defer stop()
	if !strings.Contains(logs.String(), `"msg":"replay enabled on the monitoring listener"`) {
		t.Errorf("the log does not say that replay is enabled:\n%s", logs.String())
	}
	call := func(token, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, "http://"+address+"/replay", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(data)
	}
	if code, _ := call("wrong", `{"flow":"orders","status":"failed"}`); code != http.StatusUnauthorized {
		t.Errorf("a wrong token = %d", code)
	}
	code, body := call("s3cret", `{"flow":"orders","status":"failed","set":{"approved":"yes"}}`)
	var r api.ReplayReport
	if err := json.Unmarshal([]byte(body), &r); code != http.StatusOK || err != nil || len(r.Items) != 3 || r.Items[2].Outcome != api.ReplayCompleted {
		t.Errorf("replay over the listener = %d %s (%v)", code, body, err)
	}
}

// TestReplayWithoutAHistory: a token, but nothing to replay from.
func TestReplayWithoutAHistory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "orders.dil")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(replayOrders, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(ReplayTokenEnv, "s3cret")
	logs := &lockedBuffer{}
	s := New(options(t, "--file", path), logs)
	cancel, done := startService(t, s)
	await(t, func() bool { _, started, _, _ := s.snapshot(); return started })
	rec := post(s, "Bearer s3cret", `{"flow":"orders","status":"failed"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "channels.history") {
		t.Errorf("replay without a history = %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(logs.String(), "replay token set, but the service has no monitoring listener") {
		t.Errorf("no warning about a token without a listener:\n%s", logs.String())
	}
	cancel()
	if err := finish(t, done); err != nil {
		t.Fatal(err)
	}
}

// TestReplayAfterAReload: a watching service replaced its flows; a replay
// enters the flow as it is now, and says that it changed.
func TestReplayAfterAReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "orders.dil")
	publish(t, path, []byte(fmt.Sprintf(replayOrders, 1)))
	t.Setenv(ReplayTokenEnv, "s3cret")
	w := startWatching(t, &api.ChannelConfig{Directory: filepath.Join(t.TempDir(), "channels"), History: &api.HistoryConfig{}}, "--dir", dir)
	w.await("the three orders failed", func() bool { f := w.flows(); return len(f) == 1 && f[0].Failed == 3 })

	// The second version takes no new orders (its timer first fires in an hour).
	next := strings.Replace(fmt.Sprintf(replayOrders, 2), "period: 10, repeatCount: 3", "period: 3600000, repeatCount: 1", 1)
	publish(t, path, []byte(next))
	w.awaitReload(2, reloadOK)

	r := report(t, post(w.s, "Bearer s3cret", `{"flow":"orders","status":"failed","set":{"approved":"yes"}}`))
	if len(r.Items) != 3 {
		t.Fatalf("replay after the reload = %+v", r)
	}
	for _, it := range r.Items {
		if it.Outcome != api.ReplayCompleted || len(it.Warnings) != 1 || it.Warnings[0] != "flow version 1 -> 2" {
			t.Errorf("item = %+v", it)
		}
	}
	if f := w.flows(); len(f) != 1 || f[0].Completed != 3 {
		t.Errorf("the flows of the second generation = %+v, want the three replays", f)
	}
	w.stop()
}

// TestReplayExample runs testdata/reliable/replay-service.json as its README
// walks through it: three orders are charged and then fail at "approve",
// twice each, the second delivery resuming after "charge". A replay with the
// header corrected completes them, and no order was charged a second time.
func TestReplayExample(t *testing.T) {
	root := filepath.Join("..", "..")
	t.Setenv(ReplayTokenEnv, "s3cret")
	o, err := ParseOptions([]string{"--config", filepath.Join(root, "testdata", "reliable", "replay-service.json")}, func(string) string { return "" }, false)
	if err != nil {
		t.Fatal(err)
	}
	for i, path := range o.Files {
		o.Files[i] = filepath.Join(root, path)
	}
	dir := t.TempDir()
	o.Channels.Directory = dir
	o.MonitorAddress = "" // the handler is called directly: no port to share with a service that runs
	queue := o.Channels.Queues["orders"]
	queue.RetryDelayMS = 20
	o.Channels.Queues["orders"] = queue
	logs := &lockedBuffer{}
	s := New(o, logs)
	cancel, done := startService(t, s)
	orders := func() (completed, failed int64) {
		_, _, _, flows := s.snapshot()
		for _, f := range flows {
			if f.ID == "replay-orders" {
				return f.Completed, f.Failed
			}
		}
		return -1, -1
	}
	await(t, func() bool { _, failed := orders(); return failed == 6 }) // three orders, two deliveries each
	if n := strings.Count(logs.String(), `"msg":"delivery resumes after a step","flow":"replay-orders"`); n != 3 {
		t.Errorf("%d deliveries resumed after charge, want the second of each order:\n%s", n, logs.String())
	}

	const bearer = "Bearer s3cret"
	request := `{"flow":"replay-orders","status":"failed","step":"approve","set":{"approved":"yes"}`
	plan := report(t, post(s, bearer, request+`,"dryRun":true}`))
	if len(plan.Items) != 3 {
		t.Fatalf("dry run = %+v", plan)
	}
	for _, it := range plan.Items {
		if it.Step != "approve" || it.After || it.FailedAt != "approve" || len(it.Warnings) != 0 || it.Skipped != "" || it.Error != "" {
			t.Errorf("planned item = %+v", it)
		}
	}
	replayed := report(t, post(s, bearer, request+"}"))
	if len(replayed.Items) != 3 {
		t.Fatalf("replay = %+v", replayed)
	}
	for _, it := range replayed.Items {
		if it.Outcome != api.ReplayCompleted || it.Steps != 2 {
			t.Errorf("replayed item = %+v", it)
		}
	}
	if completed, failed := orders(); completed != 3 || failed != 6 {
		t.Errorf("replay-orders: %d completed, %d failed; want the 3 replays completed", completed, failed)
	}
	cancel()
	if err := finish(t, done); err != nil {
		t.Fatal(err)
	}

	// The history: "charge" ran once per order, in its first delivery only,
	// and every order ended as charged once.
	h, err := api.OpenHistory(dir)
	if err != nil {
		t.Fatal(err)
	}
	charges, err := h.Last(t.Context(), api.HistoryFilter{Flow: "replay-orders", Step: "charge", Status: []string{"completed"}}, 0)
	if err != nil || len(charges) != 3 {
		t.Errorf("charge completed %d times (%v), want once per order", len(charges), err)
	}
	for _, it := range replayed.Items {
		st, err := h.Message(it.NewState)
		if err != nil || fmt.Sprint(st.Message["charges"]) != "1" || st.Message["approved"] != "yes" {
			t.Errorf("order %s after its replay: %v (%v)", it.MessageID, st.Message, err)
		}
		timeline, err := h.Timeline(t.Context(), api.HistoryFilter{MessageID: it.MessageID, Flow: "replay-orders"})
		var firsts []string
		for _, tr := range timeline {
			if tr.Flow == "replay-orders" && tr.ID == tr.Exec {
				firsts = append(firsts, tr.Status)
			}
		}
		if err != nil || strings.Join(firsts, " ") != "received resumed replayed" {
			t.Errorf("order %s: its executions start as %v (%v); want received, resumed, replayed", it.MessageID, firsts, err)
		}
	}
}
