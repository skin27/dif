package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dif/api"
	"dif/internal/history"
	"dif/message"
)

// inspectTestToken is a dummy inspect token of at least 32 bytes.
const inspectTestToken = "inspect-token-for-tests-0123456789abcdef"

// testInspectRoutes returns the inspect routes behind inspectTestToken on
// the history reader returns, logging to logs.
func testInspectRoutes(t *testing.T, logs io.Writer, reader func() *history.Reader) *inspectRoutes {
	t.Helper()
	h, err := newInspectRoutes(inspectTestToken, slog.New(slog.NewJSONHandler(logs, nil)), reader)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// inspectGet sends GET path to h with the bearer token (none when "").
func inspectGet(h http.Handler, token, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = "192.0.2.7:4711"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// inspectState reads an answer of GET /inspect/states/{id}: it must be 200,
// and hold no metadata and no changes.
func inspectState(t *testing.T, h http.Handler, path string) (inspectAnswer, string) {
	t.Helper()
	rec := inspectGet(h, inspectTestToken, path)
	body := rec.Body.String()
	var a inspectAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &a); rec.Code != http.StatusOK || err != nil {
		t.Fatalf("GET %s = %d %s (%v)", path, rec.Code, body, err)
	}
	if strings.Contains(body, "metadata.") || strings.Contains(body, `"changes"`) {
		t.Errorf("GET %s holds metadata or changes: %s", path, body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Content-Type") != "application/json" {
		t.Errorf("GET %s headers = %v", path, rec.Header())
	}
	return a, body
}

// inspectFails checks that GET path answers status with the JSON error code.
func inspectFails(t *testing.T, h http.Handler, path string, status int, code string) {
	t.Helper()
	rec := inspectGet(h, inspectTestToken, path)
	var e struct{ Error, Detail string }
	if err := json.Unmarshal(rec.Body.Bytes(), &e); rec.Code != status || err != nil || e.Error != code || e.Detail == "" {
		t.Errorf("GET %s = %d %s, want %d %q", path, rec.Code, rec.Body.String(), status, code)
	}
}

// TestInspectRoutesNeedTheirToken: without the inspect token the routes do
// not exist; with it, a request without that token is 401 before anything is
// read, and the replay token opens neither the inspect routes nor the other
// way around.
func TestInspectRoutesNeedTheirToken(t *testing.T) {
	s := New(Options{}, io.Discard)
	for _, path := range []string{"/inspect/states/1.10.0", "/inspect/states/1.10.0?parent=true", "/inspect/"} {
		if rec := inspectGet(s.Handler(), inspectTestToken, path); rec.Code != http.StatusNotFound {
			t.Errorf("%s without an inspect token configured = %d, want 404", path, rec.Code)
		}
	}

	logs := &lockedBuffer{}
	s = New(Options{}, logs)
	s.inspectToken, s.replayToken = inspectTestToken, "replay-token"
	h := s.Handler()
	for name, header := range map[string]string{
		"no token": "", "a wrong token": "Bearer " + inspectTestToken[:len(inspectTestToken)-1] + "x", "a longer token": "Bearer " + inspectTestToken + "x",
		"not a bearer token": "Basic " + inspectTestToken, "the bare token": inspectTestToken, "the replay token": "Bearer replay-token",
	} {
		req := httptest.NewRequest(http.MethodGet, "/inspect/states/1.10.0?parent=true", nil)
		req.RemoteAddr = "192.0.2.7:4711"
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != `Bearer realm="dif inspect"` || strings.Contains(rec.Body.String(), inspectTestToken) {
			t.Errorf("%s: %d %v %s", name, rec.Code, rec.Header(), rec.Body.String())
		}
	}
	if rec := inspectGet(h, inspectTestToken, "/views"); rec.Code != http.StatusUnauthorized {
		t.Errorf("GET /views with the inspect token = %d, want 401", rec.Code)
	}
	out := logs.String()
	if strings.Count(out, `"msg":"inspect token refused"`) != 6 || !strings.Contains(out, `"level":"WARN"`) || !strings.Contains(out, `"remote":"192.0.2.7:4711"`) {
		t.Errorf("refused tokens are not logged at WARN with the remote address: %s", out)
	}
	if strings.Contains(out, inspectTestToken) || strings.Contains(out, "replay-token") {
		t.Errorf("the log holds a token: %s", out)
	}

	// With the token, another method is 405 and a service without a history
	// is 404 no-history.
	req := httptest.NewRequest(http.MethodPost, "/inspect/states/1.10.0", nil)
	req.Header.Set("Authorization", "Bearer "+inspectTestToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed || !strings.Contains(rec.Header().Get("Allow"), http.MethodGet) {
		t.Errorf("POST = %d, Allow %q", rec.Code, rec.Header().Get("Allow"))
	}
	inspectFails(t, h, "/inspect/states/1.10.0", http.StatusNotFound, inspectNoHistory)
}

func TestInspectTokenFromTheEnvironment(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "orders.dil")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(replayOrders, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"empty": "  ", "short": "short-but-secret-inspect-value"} {
		t.Setenv(InspectTokenEnv, value)
		_, err := inspectToken()
		// A service does not start with it either, and says why without the value.
		runErr := New(options(t, "--file", path), io.Discard).Run(t.Context())
		for _, err := range []error{err, runErr} {
			if err == nil || !strings.Contains(err.Error(), InspectTokenEnv) || name == "short" && strings.Contains(err.Error(), value) {
				t.Errorf("%s token: %v", name, err)
			}
		}
	}
	t.Setenv(InspectTokenEnv, "  "+inspectTestToken+"\t")
	if token, err := inspectToken(); token != inspectTestToken || err != nil {
		t.Errorf("token = %q, %v", token, err)
	}

	os.Unsetenv(InspectTokenEnv)
	if token, err := inspectToken(); token != "" || err != nil {
		t.Errorf("no token = %q, %v", token, err)
	}
	file := filepath.Join(dir, "token")
	if err := os.WriteFile(file, []byte(inspectTestToken+"\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(InspectTokenEnv+"_FILE", file)
	if token, err := inspectToken(); token != inspectTestToken || err != nil {
		t.Errorf("token of a file = %q, %v", token, err)
	}
	if err := os.WriteFile(file, []byte("too-short\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := inspectToken(); err == nil || strings.Contains(err.Error(), "too-short") {
		t.Errorf("a short token of a file: %v", err)
	}
}

// TestInspectStatesOfTheHistoryExample runs testdata/reliable/history-service.json,
// whose third order fails at "charge", and reads the failed order's states.
func TestInspectStatesOfTheHistoryExample(t *testing.T) {
	root := filepath.Join("..", "..")
	o, err := ParseOptions([]string{"--config", filepath.Join(root, "testdata", "reliable", "history-service.json")}, func(string) string { return "" }, false)
	if err != nil {
		t.Fatal(err)
	}
	for i, path := range o.Files {
		o.Files[i] = filepath.Join(root, path)
	}
	o.Channels.Directory = t.TempDir()
	t.Setenv(InspectTokenEnv, inspectTestToken)
	logs := &lockedBuffer{}
	s := New(o, logs)
	cancel, done := startService(t, s)
	await(t, func() bool {
		_, _, _, flows := s.snapshot()
		return len(flows) == 1 && flows[0].Completed == 3 && flows[0].Failed == 1
	})
	defer func() {
		cancel()
		if err := finish(t, done); err != nil {
			t.Fatal(err)
		}
	}()
	if !strings.Contains(logs.String(), "inspect token set, but the service has no monitoring listener") {
		t.Errorf("no warning for a token without a monitoring listener: %s", logs.String())
	}

	reader := s.inspectHistory()
	failed, err := reader.Last(context.Background(), api.HistoryFilter{Flow: "history-orders", Status: []string{"failed"}}, 1)
	if err != nil || len(failed) != 1 {
		t.Fatalf("failed = %v, %v", failed, err)
	}
	timeline, err := reader.Timeline(context.Background(), api.HistoryFilter{MessageID: failed[0].MessageID})
	if err != nil || len(timeline) != 6 {
		t.Fatalf("timeline = %d transitions, %v", len(timeline), err)
	}
	states := map[string]api.HistoryTransition{}
	for _, tr := range timeline {
		states[tr.Status+" "+tr.Step] = tr
	}
	h := s.Handler()

	// The routes without a token stay without values beside the inspect routes.
	for _, path := range []string{"/history?message=" + failed[0].MessageID, "/analytics", "/errors", "/status"} {
		rec := inspectGet(h, "", path)
		if body := rec.Body.String(); rec.Code != http.StatusOK || strings.Contains(body, "order 3 for customer") || strings.Contains(body, `"changes"`) {
			t.Errorf("GET %s = %d %s", path, rec.Code, body)
		}
	}

	// enrich, with its input: the output of validate.
	enrich := states["completed enrich"]
	a, body := inspectState(t, h, "/inspect/states/"+enrich.ID+"?parent=true")
	if a.State != enrich.ID || a.Transition == nil || a.Transition.Step != "enrich" || a.Transition.Changes != nil {
		t.Errorf("state = %s %+v", a.State, a.Transition)
	}
	m := a.Message
	if m == nil || m.Body != "order 3 for customer order-3" || m.BodyType != bodyString || m.Headers["orderId"] != "order-3" || m.Headers["status"] != "validated" ||
		m.Headers[message.MessageID] != failed[0].MessageID || len(m.Masked) != 0 || len(m.Incomplete) != 0 || len(m.Truncated) != 0 {
		t.Errorf("message at enrich = %+v: %s", m, body)
	}
	if p := a.Parent; p == nil || p.State != enrich.Parent || p.Transition == nil || p.Transition.Step != "validate" || p.Error != "" ||
		p.Message == nil || p.Message.Headers["status"] != "validated" || p.Message.Body == m.Body {
		t.Errorf("parent of enrich = %+v: %s", a.Parent, body)
	}
	// Without parent=true there is no parent.
	if _, body := inspectState(t, h, "/inspect/states/"+enrich.ID); strings.Contains(body, `"parent":null`) || strings.Contains(body, `"parent":{`) {
		t.Errorf("an answer without parent=true has one: %s", body)
	}

	// The step that failed: the message as it failed, and its input, the
	// output of enrich. The end of the exchange: the message of its parent.
	charge := states["failed charge"]
	a, body = inspectState(t, h, "/inspect/states/"+charge.ID+"?parent=true")
	if a.Transition.Status != "failed" || a.Transition.Error == "" || a.Message.Body != "order 3 for customer order-3" || a.Parent == nil || a.Parent.State != enrich.ID {
		t.Errorf("failed charge = %s", body)
	}
	end := states["exchange.failed charge"]
	a, body = inspectState(t, h, "/inspect/states/"+end.ID+"?parent=true")
	if a.Transition.Status != "exchange.failed" || a.Message.Body != "order 3 for customer order-3" || a.Parent == nil || a.Parent.State != end.Parent {
		t.Errorf("exchange.failed = %s", body)
	}
	// A message that came in at the source has no parent.
	received := states["received in"]
	if _, body := inspectState(t, h, "/inspect/states/"+received.ID+"?parent=true"); !strings.Contains(body, `"parent":null`) {
		t.Errorf("received has a parent: %s", body)
	}

	// What is not there, and what is malformed.
	inspectFails(t, h, "/inspect/states/7.10.0", http.StatusNotFound, inspectNotFound)
	inspectFails(t, h, "/inspect/states/nonsense", http.StatusNotFound, inspectNotFound)
	for _, query := range []string{"parent=yes", "valueBytes=1023", "valueBytes=4194305", "valueBytes=x"} {
		inspectFails(t, h, "/inspect/states/"+enrich.ID+"?"+query, http.StatusBadRequest, inspectInvalid)
	}
	if a, _ := inspectState(t, h, "/inspect/states/"+enrich.ID+"?valueBytes=1024&parent=false"); a.Message.Body != "order 3 for customer order-3" {
		t.Errorf("valueBytes=1024: %+v", a.Message)
	}

	// The audit line: route, state, who, status, size and duration; never a
	// value, and never the token.
	var audited int
	for line := range strings.Lines(logs.String()) {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil || rec["msg"] != "inspect" {
			continue
		}
		audited++
		if rec["level"] != "INFO" || rec["remote"] != "192.0.2.7:4711" || rec["route"] == nil || rec["status"] == nil || rec["bytes"] == nil || rec["duration_ms"] == nil {
			t.Errorf("audit line = %s", line)
		}
		if rec["status"] == 200.0 && (rec["route"] != "GET /inspect/states/{id}" || rec["state"] == nil || rec["bytes"].(float64) == 0) {
			t.Errorf("audit line of a state = %s", line)
		}
	}
	if audited != 12 {
		t.Errorf("%d audit lines, want one per request (12)", audited)
	}
	if out := logs.String(); strings.Contains(out, "order 3 for customer") || strings.Contains(out, inspectTestToken) {
		t.Errorf("the log holds a value or the token: %s", out)
	}
}

// credentialsFlow sets a map header with credential keys (the default of a
// store's get, which keeps the type of the JSON body it decodes), replaces
// that body, and sets a dummy Authorization header.
const credentialsFlow = `store creds {}

flow creds(version: 1) {
  timer:creds(period: 10, repeatCount: 1) as in
    -> setbody(language: "constant", expression: "{\"x-api-key\": \"dummy-key-value\", \"user\": \"u1\", \"inner\": {\"X-Auth-Token\": \"dummy-inner-value\"}}") as raw
    -> store:creds(operation: "get", key: "none", headerName: "credentials", default: "${jq(.)}") as creds
    -> setbody(language: "constant", expression: "order") as clear
    -> setheader(name: "Authorization", language: "constant", value: "Bearer dummy-inspect-value") as auth
    -> log as archive
}
`

// TestInspectMasksCredentialsOfAFlow: a credential header is ***, as are the
// credential keys inside a map-valued header, and the answer lists them.
func TestInspectMasksCredentialsOfAFlow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "creds.dil")
	if err := os.WriteFile(path, []byte(credentialsFlow), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(InspectTokenEnv, inspectTestToken)
	o := options(t, "--file", path, "--monitor-address", "127.0.0.1:0")
	o.Channels = &api.ChannelConfig{Directory: filepath.Join(dir, "channels"), History: &api.HistoryConfig{}}
	logs := &lockedBuffer{}
	s := New(o, logs)
	cancel, done := startService(t, s)
	await(t, func() bool {
		_, _, _, flows := s.snapshot()
		return len(flows) == 1 && flows[0].Completed+flows[0].Failed == 1
	})
	defer func() {
		cancel()
		if err := finish(t, done); err != nil {
			t.Fatal(err)
		}
	}()
	if !strings.Contains(logs.String(), "inspect enabled on the monitoring listener") {
		t.Errorf("no INFO line for inspect: %s", logs.String())
	}
	list, err := s.inspectHistory().Last(context.Background(), api.HistoryFilter{Flow: "creds", Step: "auth", Status: []string{"completed"}}, 1)
	if err != nil || len(list) != 1 {
		t.Fatalf("creds = %v, %v (%s)", list, err, logs.String())
	}
	a, body := inspectState(t, s.Handler(), "/inspect/states/"+list[0].ID+"?parent=true")
	m := a.Message
	creds, _ := m.Headers["credentials"].(map[string]any)
	inner, _ := creds["inner"].(map[string]any)
	if m.Headers["Authorization"] != masked || creds["x-api-key"] != masked || creds["user"] != "u1" || inner["X-Auth-Token"] != masked {
		t.Errorf("headers = %v", m.Headers)
	}
	if want := "Authorization credentials.inner.X-Auth-Token credentials.x-api-key"; strings.Join(m.Masked, " ") != want {
		t.Errorf("masked = %v, want %s", m.Masked, want)
	}
	if a.Parent == nil || a.Parent.Message == nil || a.Parent.Message.Body != "order" || a.Parent.Message.Headers["Authorization"] != nil ||
		strings.Join(a.Parent.Message.Masked, " ") != "credentials.inner.X-Auth-Token credentials.x-api-key" {
		t.Errorf("parent = %+v", a.Parent)
	}
	for _, leak := range []string{"dummy-inspect-value", "dummy-key-value", "dummy-inner-value"} {
		if strings.Contains(body, leak) || strings.Contains(logs.String(), leak) {
			t.Errorf("%q left: %s", leak, body)
		}
	}
}

// writtenHistory writes a history of one record per segment, without a
// service:
//
//	seg 1  a0  received, snapshot, "big" omitted
//	seg 2  a1  completed s1, a change of a0
//	seg 3  a2  completed audit, a detached snapshot after a1
//	seg 4  a3  exchange.completed, after a1
//	seg 5  b0  received, snapshot of another message
func writtenHistory(t *testing.T, dir string) (w *history.Writer, ids map[string]string) {
	t.Helper()
	w, err := history.Open(dir, history.Options{SegmentBytes: 1, MaxValueBytes: 64})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	msg0 := message.Message{message.MessageID: "m-a", message.Body: "a", "big": strings.Repeat("x", 200)}
	msg1 := message.Message{message.MessageID: "m-a", message.Body: "a", "big": strings.Repeat("x", 200), "k": "v"}
	ids = map[string]string{}
	ids["a0"] = w.Append(history.Entry{Flow: "f", Step: "in", Kind: "source", Status: history.StatusReceived, Link: -1, Time: now, After: msg0, Full: true})
	ids["a1"] = w.Append(history.Entry{Exec: ids["a0"], Parent: ids["a0"], Flow: "f", Step: "s1", Kind: "action", Status: history.StatusCompleted, Link: -1, Time: now, Before: msg0, After: msg1})
	ids["a2"] = w.Append(history.Entry{Exec: ids["a0"], Parent: ids["a1"], Flow: "f", Step: "audit", Kind: "action", Status: history.StatusCompleted, Link: -1, Time: now, Detached: true, After: msg1, Full: true})
	ids["a3"] = w.Append(history.Entry{Exec: ids["a0"], Parent: ids["a1"], Flow: "f", Status: "exchange.completed", Link: -1, Time: now, MessageID: "m-a", Commit: true})
	ids["b0"] = w.Append(history.Entry{Flow: "f", Step: "in", Kind: "source", Status: history.StatusReceived, Link: -1, Time: now, After: message.Message{message.MessageID: "m-b", message.Body: "b"}, Full: true, Commit: true})
	for name, id := range ids {
		if id == "" {
			t.Fatalf("%s was not recorded", name)
		}
	}
	return w, ids
}

// TestInspectStatesOfAWrittenHistory: an omitted value, a detached chain, the
// end of an exchange, and states and parents that expired.
func TestInspectStatesOfAWrittenHistory(t *testing.T) {
	dir := t.TempDir()
	w, ids := writtenHistory(t, dir)
	reader := w.Reader()
	h := testInspectRoutes(t, io.Discard, func() *history.Reader { return reader })

	a, body := inspectState(t, h, "/inspect/states/"+ids["a1"]+"?parent=true")
	if a.Message.Body != "a" || a.Message.Headers["k"] != "v" || strings.Join(a.Message.Incomplete, ",") != "big" || a.Message.Headers["big"] != nil {
		t.Errorf("a1 = %s", body)
	}
	if a.Parent == nil || a.Parent.State != ids["a0"] || strings.Join(a.Parent.Message.Incomplete, ",") != "big" || a.Parent.Message.Headers["k"] != nil {
		t.Errorf("parent of a1 = %s", body)
	}
	a, body = inspectState(t, h, "/inspect/states/"+ids["a2"]+"?parent=true")
	if !a.Transition.Detached || a.Transition.Exec != ids["a0"] || a.Message.Headers["k"] != "v" || a.Parent == nil || a.Parent.State != ids["a1"] {
		t.Errorf("detached a2 = %s", body)
	}
	a, body = inspectState(t, h, "/inspect/states/"+ids["a3"]+"?parent=true")
	if a.Transition.Status != "exchange.completed" || a.Message.Body != "a" || a.Message.Headers["k"] != "v" || a.Parent == nil || a.Parent.State != ids["a1"] {
		t.Errorf("exchange a3 = %s", body)
	}
	if _, body := inspectState(t, h, "/inspect/states/"+ids["b0"]+"?parent=true"); !strings.Contains(body, `"parent":null`) {
		t.Errorf("b0 has a parent: %s", body)
	}

	// Retention drops the first segment: a0 and a1, which is built from it,
	// expired; a2 is a snapshot of its own, whose parent expired.
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, fmt.Sprintf("%016x.dhl", 1))); err != nil {
		t.Fatal(err)
	}
	reader, err := history.OpenReader(dir)
	if err != nil {
		t.Fatal(err)
	}
	inspectFails(t, h, "/inspect/states/"+ids["a0"], http.StatusGone, inspectExpired)
	inspectFails(t, h, "/inspect/states/"+ids["a1"]+"?parent=true", http.StatusGone, inspectExpired)
	a, body = inspectState(t, h, "/inspect/states/"+ids["a2"]+"?parent=true")
	if a.Message == nil || a.Message.Headers["k"] != "v" || a.Parent == nil || a.Parent.State != ids["a1"] || a.Parent.Error != inspectExpired || a.Parent.Message != nil {
		t.Errorf("a2 after its parent expired = %s", body)
	}
}

// TestInspectBusyAboveTheCap: with every slot taken a request is 503 with
// Retry-After, and logged; once a slot is free it is served.
func TestInspectBusyAboveTheCap(t *testing.T) {
	w, ids := writtenHistory(t, t.TempDir())
	defer w.Close()
	var logs bytes.Buffer
	h := testInspectRoutes(t, &logs, w.Reader)
	for range inspectConcurrent {
		h.slots <- struct{}{}
	}
	path := "/inspect/states/" + ids["a1"]
	rec := inspectGet(h, inspectTestToken, path)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" || !strings.Contains(rec.Body.String(), `"error":"busy"`) {
		t.Errorf("above the cap = %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	if !strings.Contains(logs.String(), `"status":503`) {
		t.Errorf("a busy answer is not logged: %s", logs.String())
	}
	<-h.slots
	if rec := inspectGet(h, inspectTestToken, path); rec.Code != http.StatusOK {
		t.Errorf("with a free slot = %d %s", rec.Code, rec.Body.String())
	}
	if len(h.slots) != inspectConcurrent-1 {
		t.Errorf("a request kept its slot: %d taken", len(h.slots))
	}
}

// TestInspectConcurrentReadsAtTheCap reads a large message from many
// goroutines at once while the history is written: every answer is the
// whole capped message or 503, and no slot is left taken. Run it with -race.
func TestInspectConcurrentReadsAtTheCap(t *testing.T) {
	w, err := history.Open(t.TempDir(), history.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	big := message.Message{message.MessageID: "m-big", message.Body: strings.Repeat("b", 600<<10), "Authorization": "Bearer dummy"}
	for i := range 20 {
		big[fmt.Sprintf("h%02d", i)] = strings.Repeat("h", 4<<10)
	}
	root := w.Append(history.Entry{Flow: "f", Step: "in", Kind: "source", Status: history.StatusReceived, Link: -1, Time: time.Now(), After: big, Full: true})
	next := maps.Clone(big)
	next["step"] = "s1"
	id := w.Append(history.Entry{Exec: root, Parent: root, Flow: "f", Step: "s1", Kind: "action", Status: history.StatusCompleted, Link: -1, Time: time.Now(), Before: big, After: next, Commit: true})
	// The reads in flight, counted where a request that holds a slot starts
	// its read; each holds on a little, so that requests overlap.
	var inflight, most atomic.Int64
	h := testInspectRoutes(t, io.Discard, func() *history.Reader {
		n := inflight.Add(1)
		defer inflight.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(5 * time.Millisecond)
		return w.Reader()
	})

	ctx, stop := context.WithCancel(context.Background())
	var writing sync.WaitGroup
	writing.Go(func() { // the service goes on recording
		for i := 0; ctx.Err() == nil; i++ {
			w.Append(history.Entry{Flow: "g", Step: "in", Kind: "source", Status: history.StatusReceived, Link: -1, Time: time.Now(),
				After: message.Message{message.MessageID: fmt.Sprintf("m-%d", i), message.Body: "x"}, Full: true})
			time.Sleep(time.Millisecond)
		}
	})
	const readers, rounds = 3 * inspectConcurrent, 4
	var mu sync.Mutex
	codes := map[int]int{}
	var wg sync.WaitGroup
	for range readers {
		wg.Go(func() {
			for range rounds {
				rec := inspectGet(h, inspectTestToken, "/inspect/states/"+id+"?parent=true")
				mu.Lock()
				codes[rec.Code]++
				mu.Unlock()
				switch rec.Code {
				case http.StatusOK:
					var a inspectAnswer
					if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil || a.Message == nil || a.Parent == nil || a.Parent.Message == nil {
						t.Errorf("answer = %v %.200s", err, rec.Body.String())
						return
					}
					if len(a.Message.Body.(string)) != inspectValueBytes || a.Message.Headers["step"] != "s1" || a.Message.Headers["Authorization"] != masked ||
						len(a.Parent.Message.Body.(string)) != inspectValueBytes || len(a.Message.Truncated) != 1 {
						t.Errorf("answer = %.300s", rec.Body.String())
					}
				case http.StatusServiceUnavailable:
					if rec.Header().Get("Retry-After") != "1" {
						t.Errorf("503 without Retry-After")
					}
				default:
					t.Errorf("status %d: %s", rec.Code, rec.Body.String())
				}
			}
		})
	}
	wg.Wait()
	stop()
	writing.Wait()
	t.Logf("answers by status: %v; at most %d reads at once", codes, most.Load())
	if most.Load() > inspectConcurrent {
		t.Errorf("%d reads at once, more than the cap of %d", most.Load(), inspectConcurrent)
	}
	if codes[http.StatusOK] == 0 || codes[http.StatusOK]+codes[http.StatusServiceUnavailable] != readers*rounds || len(h.slots) != 0 {
		t.Errorf("answers = %v, %d slots taken", codes, len(h.slots))
	}
}

// TestInspectRoutesRefuseAShortToken: the routes cannot be made behind an
// empty or short token, so that "Bearer " with nothing after it never passes.
func TestInspectRoutesRefuseAShortToken(t *testing.T) {
	for _, token := range []string{"", inspectTestToken[:31]} {
		if h, err := newInspectRoutes(token, slog.New(slog.NewJSONHandler(io.Discard, nil)), func() *history.Reader { return nil }); err == nil || h != nil {
			t.Errorf("a token of %d bytes was taken", len(token))
		}
	}
}

// TestInspectSendsMarkupAsItIs: <, > and & in a value are sent as they are,
// not as six-byte JSON escapes.
func TestInspectSendsMarkupAsItIs(t *testing.T) {
	w, err := history.Open(t.TempDir(), history.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	xml := `<order id="3"><item>a &amp; b</item></order>`
	id := w.Append(history.Entry{Flow: "f", Step: "in", Kind: "source", Status: history.StatusReceived, Link: -1, Time: time.Now(),
		After: message.Message{message.MessageID: "m-x", message.Body: xml, message.ContentType: "application/xml"}, Full: true, Commit: true})
	a, body := inspectState(t, testInspectRoutes(t, io.Discard, w.Reader), "/inspect/states/"+id)
	if a.Message.Body != xml || !strings.Contains(body, `"body":"<order id=\"3\"><item>a &amp; b</item></order>"`) || strings.Contains(body, `\`+"u003c") || strings.Contains(body, `\`+"u0026") {
		t.Errorf("an XML body = %s", body)
	}
}

// inspectTimelineOf reads an answer of GET /inspect/timeline: it must be 200
// and hold no metadata and no changes. It returns "<step> <status>" of each
// transition.
func inspectTimelineOf(t *testing.T, h http.Handler, path string) (inspectTimelineAnswer, []string) {
	t.Helper()
	rec := inspectGet(h, inspectTestToken, path)
	body := rec.Body.String()
	var a inspectTimelineAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &a); rec.Code != http.StatusOK || err != nil || a.Transitions == nil {
		t.Fatalf("GET %s = %d %s (%v)", path, rec.Code, body, err)
	}
	if strings.Contains(body, "metadata.") || strings.Contains(body, `"changes"`) {
		t.Errorf("GET %s holds metadata or changes: %s", path, body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Content-Type") != "application/json" {
		t.Errorf("GET %s headers = %v", path, rec.Header())
	}
	var steps []string
	for _, tr := range a.Transitions {
		steps = append(steps, tr.Step+" "+tr.Status)
	}
	return a, steps
}

// TestInspectTimeline: a timeline by exec and by message, narrowed by flow,
// cut by limit, after its first state expired, and what is refused.
func TestInspectTimeline(t *testing.T) {
	dir := t.TempDir()
	w, ids := writtenHistory(t, dir)
	reader := w.Reader()
	logs := &lockedBuffer{}
	h := testInspectRoutes(t, logs, func() *history.Reader { return reader })

	const whole = "in received, s1 completed, audit completed,  exchange.completed"
	for _, path := range []string{"/inspect/timeline?exec=" + ids["a0"], "/inspect/timeline?message=m-a", "/inspect/timeline?message=m-a&flow=f&limit=4"} {
		a, steps := inspectTimelineOf(t, h, path)
		if strings.Join(steps, ", ") != whole || a.Truncated || !a.Transitions[2].Detached || a.Transitions[3].Exec != ids["a0"] {
			t.Errorf("GET %s = %q, truncated %v", path, steps, a.Truncated)
		}
	}
	if a, steps := inspectTimelineOf(t, h, "/inspect/timeline?message=m-a&limit=2"); strings.Join(steps, ", ") != "in received, s1 completed" || !a.Truncated {
		t.Errorf("limit 2 = %q, truncated %v", steps, a.Truncated)
	}
	for _, path := range []string{"/inspect/timeline?message=m-a&flow=g", "/inspect/timeline?message=nobody", "/inspect/timeline?exec=" + ids["a1"], "/inspect/timeline?exec=7.10.0"} {
		if a, steps := inspectTimelineOf(t, h, path); len(steps) != 0 || a.Truncated {
			t.Errorf("GET %s = %q, want an empty timeline", path, steps)
		}
	}

	for _, query := range []string{"", "exec=nonsense", "exec=1.10", "exec=0.10.0", "exec=" + ids["a0"] + "&message=m-a", "exec=" + ids["a0"] + "&flow=f", "flow=f",
		"message=m-a&limit=0", "message=m-a&limit=10001", "message=m-a&limit=x"} {
		inspectFails(t, h, "/inspect/timeline?"+query, http.StatusBadRequest, inspectInvalid)
	}
	inspectFails(t, testInspectRoutes(t, io.Discard, func() *history.Reader { return nil }), "/inspect/timeline?message=m-a", http.StatusNotFound, inspectNoHistory)

	// A deadline that passed before anything was read.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/inspect/timeline?message=m-a", nil)
	req.Header.Set("Authorization", "Bearer "+inspectTestToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusGatewayTimeout || !strings.Contains(rec.Body.String(), `"error":"timeout"`) {
		t.Errorf("a passed deadline = %d %s", rec.Code, rec.Body.String())
	}

	// The audit line names what was asked for.
	out := logs.String()
	for _, want := range []string{`"route":"GET /inspect/timeline"`, `"exec":"` + ids["a0"] + `"`, `"message_id":"m-a"`} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %s: %s", want, out)
		}
	}

	// Retention drops the first segment, with a0: the execution starts at
	// the oldest retained record, by exec and by message.
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, fmt.Sprintf("%016x.dhl", 1))); err != nil {
		t.Fatal(err)
	}
	reopened, err := history.OpenReader(dir)
	if err != nil {
		t.Fatal(err)
	}
	reader = reopened
	for _, path := range []string{"/inspect/timeline?exec=" + ids["a0"], "/inspect/timeline?message=m-a"} {
		if _, steps := inspectTimelineOf(t, h, path); strings.Join(steps, ", ") != "s1 completed, audit completed,  exchange.completed" {
			t.Errorf("GET %s after a0 expired = %q", path, steps)
		}
	}
}
