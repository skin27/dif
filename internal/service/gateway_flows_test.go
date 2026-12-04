package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dif/api"
	"dif/internal/dilformat"
	"dif/internal/gateway"
	stepdef "dif/steps/definition"
)

// flowAPI is a service in gateway mode, its management API and a token of
// its API login.
type flowAPI struct {
	s     *Service
	f     *flows
	h     http.Handler
	token string
	stop  func() error
}

// startFlowAPI runs a service in gateway mode until the test ends, with the
// API login's password set; args are more options.
func startFlowAPI(t *testing.T, logs io.Writer, args ...string) *flowAPI {
	t.Helper()
	gatewayEnv(t, map[string]string{GatewayPasswordEnv: testPassword})
	s, f, stop := startGateway(t, logs, nil, args...)
	h := s.GatewayHandler()
	return &flowAPI{s: s, f: f, h: h, token: apiLogin(t, h, false), stop: stop}
}

// do answers a request with the token; headers are name, value pairs.
func (a *flowAPI) do(method, path, body string, headers ...string) *httptest.ResponseRecorder {
	return call(a.h, method, path, body, append([]string{"Authorization", "Bearer " + a.token}, headers...)...)
}

// flowPath is the path of a call of the flow id.
func flowPath(id, call string) string {
	return "/api/integration/flow/" + url.PathEscape(id) + "/" + call
}

// flowReport is a flow report as a client reads it.
type flowReport struct {
	Flow struct {
		ID, Name, Version, Event, Message, Time, Status string
		Installed                                       *struct{ Total, Success, Failed int }
		Steps                                           []struct{ ID, Type, URI, Status, Message string }
		Warnings                                        []string
	}
}

// readReport decodes a flow report, which is always JSON.
func readReport(t *testing.T, rec *httptest.ResponseRecorder) flowReport {
	t.Helper()
	var r flowReport
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("report as %q: %d %s", ct, rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatalf("report %s: %v", rec.Body.String(), err)
	}
	return r
}

// lifecycle calls the flow id and checks the report: code, event and, for a
// success, the message.
func (a *flowAPI) lifecycle(t *testing.T, method, id, op string, code int, event string, headers ...string) flowReport {
	t.Helper()
	rec := a.do(method, flowPath(id, op), "", headers...)
	r := readReport(t, rec)
	if rec.Code != code || r.Flow.Event != event || r.Flow.ID != id || r.Flow.Name != id || !strings.HasSuffix(r.Flow.Time, " milliseconds") {
		t.Fatalf("%s %s: %d %s", op, id, rec.Code, rec.Body.String())
	}
	want := map[string]string{"start": gateway.MessageStarted, "restart": gateway.MessageStarted, "stop": gateway.MessageStopped,
		"uninstall": gateway.MessageStopped, "pause": gateway.MessagePaused, "resume": gateway.MessageResumed}[op]
	if code == 200 && (r.Flow.Status != "success" || r.Flow.Message != want) || code != 200 && (r.Flow.Status != "failed" || r.Flow.Message == "") {
		t.Fatalf("%s %s: %s", op, id, rec.Body.String())
	}
	if r.Flow.Installed != nil || r.Flow.Steps != nil {
		t.Fatalf("%s reports steps: %s", op, rec.Body.String())
	}
	return r
}

// install posts doc as the flow id.
func (a *flowAPI) install(t *testing.T, id string, doc []byte, headers ...string) (*httptest.ResponseRecorder, flowReport) {
	t.Helper()
	rec := a.do("POST", flowPath(id, "install"), string(doc), append([]string{"Content-Type", "application/json"}, headers...)...)
	return rec, readReport(t, rec)
}

// info returns the info of the flow id, checking it is 200 JSON.
func (a *flowAPI) info(t *testing.T, id string) map[string]any {
	t.Helper()
	rec := a.do("GET", flowPath(id, "info"), "")
	var info struct{ Flow map[string]any }
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/json" || json.Unmarshal(rec.Body.Bytes(), &info) != nil || info.Flow == nil {
		t.Fatalf("info %s: %d %s", id, rec.Code, rec.Body.String())
	}
	return info.Flow
}

// state checks the status word of the flow id through info, status and
// isstarted.
func (a *flowAPI) state(t *testing.T, id, word string) {
	t.Helper()
	info := a.info(t, id)
	if info["status"] != word || info["isRunning"] != (word == "started") || info["id"] != id {
		t.Fatalf("info of %s: %v, want %s", id, info, word)
	}
	if rec := a.do("GET", flowPath(id, "status"), ""); rec.Code != 200 || rec.Body.String() != word {
		t.Fatalf("status of %s: %d %s, want %s", id, rec.Code, rec.Body.String(), word)
	}
	if rec := a.do("GET", flowPath(id, "isstarted"), ""); rec.Code != 200 || rec.Body.String() != fmt.Sprint(word == "started") {
		t.Fatalf("isstarted of %s: %d %s", id, rec.Code, rec.Body.String())
	}
}

// list returns the ids of list/flows with query.
func (a *flowAPI) list(t *testing.T, query string) string {
	t.Helper()
	rec := a.do("GET", "/api/integration/list/flows"+query, "")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// withFields sets fields of the flow of a JSON document of flowDoc.
func withFields(t *testing.T, doc []byte, fields map[string]any) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(doc, &m); err != nil {
		t.Fatal(err)
	}
	flow := m["dil"].(map[string]any)["integrations"].(map[string]any)["integration"].(map[string]any)["flows"].(map[string]any)["flow"].(map[string]any)
	for k, v := range fields {
		flow[k] = v
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestGatewayFlowRoutesNeedToken(t *testing.T) {
	a := startFlowAPI(t, nil, "--gateway-users", usersFile(t, "", testUsers))
	routes := [][2]string{
		{"POST", flowPath("x", "install")}, {"DELETE", flowPath("x", "uninstall")},
		{"GET", flowPath("x", "start")}, {"GET", flowPath("x", "stop")}, {"GET", flowPath("x", "restart")},
		{"GET", flowPath("x", "pause")}, {"GET", flowPath("x", "resume")}, {"GET", flowPath("x", "info")},
		{"GET", flowPath("x", "status")}, {"GET", flowPath("x", "isstarted")},
		{"GET", "/api/integration/list/flows"}, {"GET", "/api/integration/list/flows/details"},
	}
	db := dbLogin(t, a.h, "a@b.c", digestA)
	for _, r := range routes {
		if rec := call(a.h, r[0], r[1], ""); rec.Code != 401 {
			t.Errorf("%s %s without a token: %d", r[0], r[1], rec.Code)
		}
		for _, token := range []string{a.token, db} {
			rec := call(a.h, r[0], r[1], "", "Authorization", "Bearer "+token)
			// Without a body an install fails, and x is not installed.
			if want := map[bool]int{true: 400, false: 200}[r[0] != "GET" || strings.HasSuffix(r[1], "start") && !strings.HasSuffix(r[1], "isstarted") ||
				strings.HasSuffix(r[1], "stop") || strings.HasSuffix(r[1], "pause") || strings.HasSuffix(r[1], "resume")]; rec.Code != want {
				t.Errorf("%s %s with a token: %d %s", r[0], r[1], rec.Code, rec.Body.String())
			}
		}
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayInstallReportsSteps(t *testing.T) {
	logs := &lockedBuffer{}
	a := startFlowAPI(t, logs)
	secretURI := register(t, stepdef.Action, countAction{count: new(atomic.Int64)})
	doc := withFields(t, flowDoc(t, 0, "orders", "message:manual", nil, []map[string]any{step("convert", secretURI, nil)}),
		map[string]any{"name": "Orders", "options": map[string]any{"version": 3, "tenant": "acme", "environment": "test"}})
	rec := a.do("POST", flowPath("orders", "install"), string(doc), "Content-Type", "application/json", "Accept", "application/xml")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("install: %d %s", rec.Code, rec.Body.String())
	}
	// Every key the Fluxygen backend reads, with its type.
	var raw struct{ Flow map[string]any }
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"id", "name", "event", "message", "time", "status", "version"} {
		if _, ok := raw.Flow[key].(string); !ok {
			t.Errorf("flow.%s is %T", key, raw.Flow[key])
		}
	}
	counts, _ := raw.Flow["installed"].(map[string]any)
	for _, key := range []string{"total", "success", "failed"} {
		if _, ok := counts[key].(float64); !ok {
			t.Errorf("flow.installed.%s is %T", key, counts[key])
		}
	}
	r := readReport(t, rec)
	want := []struct{ id, typ, uri string }{{"source", "source", "message:manual"}, {"convert", "action", secretURI}, {"sink", "sink", "passthrough"}}
	if r.Flow.Event != "start" || r.Flow.Message != gateway.MessageStarted || r.Flow.Status != "success" || r.Flow.Version != "3" ||
		len(r.Flow.Steps) != len(want) || *r.Flow.Installed != (struct{ Total, Success, Failed int }{3, 3, 0}) {
		t.Fatalf("report: %s", rec.Body.String())
	}
	for i, w := range want {
		if s := r.Flow.Steps[i]; s.ID != w.id || s.Type != w.typ || s.URI != w.uri || s.Status != "success" || s.Message != "" {
			t.Errorf("step %d: %+v, want %+v", i, s, w)
		}
	}
	a.state(t, "orders", "started")
	info := a.info(t, "orders")
	if info["name"] != "Orders" || info["version"] != "3" || info["tenant"] != "acme" || info["environment"] != "test" || info["uptime"] == "" || info["uptime"] == nil {
		t.Fatalf("info: %v", info)
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	if strings.Count(out, `"msg":"gateway flow call","action":"install","flow_id":"orders","user":"admin","outcome":"success"`) != 1 {
		t.Errorf("install not logged once:\n%s", out)
	}
	if strings.Contains(out, secretURI) || strings.Contains(out, "acme") {
		t.Errorf("the log holds a step uri or an option:\n%s", out)
	}
	noSecrets(t, out, testPassword, a.token)
}

func TestGatewayInstallAsXMLAndYAML(t *testing.T) {
	a := startFlowAPI(t, nil)
	for _, format := range []dilformat.Format{dilformat.FormatXML, dilformat.FormatYAML, dilformat.FormatDIL} {
		id := "as-" + string(format)
		doc, err := dilformat.FromJSON(flowDoc(t, 0, id, "message:manual", nil, []map[string]any{step("convert", "passthrough", nil)}), format)
		if err != nil {
			t.Fatal(err)
		}
		rec, r := a.install(t, id, doc, "Content-Type", "text/plain")
		if rec.Code != 200 || len(r.Flow.Steps) != 3 || r.Flow.Steps[1].URI != "passthrough" || r.Flow.Steps[0].URI != "message:manual" {
			t.Fatalf("%s: %d %s", format, rec.Code, rec.Body.String())
		}
		a.state(t, id, "started")
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayInstallFailures(t *testing.T) {
	a := startFlowAPI(t, nil)
	strict := register(t, stepdef.Action, countAction{count: new(atomic.Int64)})
	failing := register(t, stepdef.Source, controlledSource{startupError: true})
	broken := fmt.Sprintf("brokenconstructor%d", processorID.Add(1))
	if err := api.RegisterStep(stepdef.Definition{Name: broken, Kind: stepdef.Action, Schema: []byte(`{"type":"object"}`), New: func(string, stepdef.Params) (stepdef.Processor, error) {
		return nil, errors.New("cannot construct")
	}}); err != nil {
		t.Fatal(err)
	}
	plain := string(flowDoc(t, 0, "broken", "message:manual", nil, []map[string]any{step("mid", "passthrough", nil)}))
	badBound := []byte(strings.Replace(plain, `"bound":"out"`, `"bound":"sideways"`, 1))
	duplicate := []byte(strings.Replace(plain, `"id":"sink"`, `"id":"mid"`, 1))
	for _, tc := range []struct {
		name string
		doc  []byte
		step string // the step that failed; "" for a failure of no step
		in   string // in the message of that step, or else of the flow
	}{
		{"unknown step", flowDoc(t, 0, "broken", "message:manual", nil, []map[string]any{step("bad", "nosuchstep", nil)}), "bad", "nosuchstep"},
		{"bad option", flowDoc(t, 0, "broken", "message:manual", nil, []map[string]any{step("bad", strict, map[string]any{"bogus": true})}), "bad", "bogus"},
		{"start failure", flowDoc(t, 0, "broken", failing, nil, nil), "source", "initialization failed"},
		// The builder's errors are text, "step <id>: ...".
		{"constructor", flowDoc(t, 0, "broken", "message:manual", nil, []map[string]any{step("bad", broken, nil)}), "bad", "cannot construct"},
		{"bad bound", badBound, "source", "sideways"},
		{"duplicate step id", duplicate, "", "duplicated"},
		{"wrong id", flowDoc(t, 0, "other", "message:manual", nil, nil), "", `does not match flow id "other"`},
		{"two flows", []byte("flow broken {\n  message as in\n    -> passthrough as out\n}\n\nflow two {\n  message as in\n    -> passthrough as out\n}\n"), "", "2 flows"},
		{"empty body", nil, "", "DIL document"},
		{"not DIL", []byte("{not dil"), "", "static validation failed"},
	} {
		rec, r := a.install(t, "broken", tc.doc)
		if rec.Code != 400 || r.Flow.Status != "failed" || r.Flow.Message == "" || r.Flow.Event != "start" || r.Flow.Installed == nil {
			t.Fatalf("%s: %d %s", tc.name, rec.Code, rec.Body.String())
		}
		if tc.step == "" {
			if len(r.Flow.Steps) != 0 || r.Flow.Installed.Failed != 0 || !strings.Contains(r.Flow.Message, tc.in) {
				t.Errorf("%s: %s", tc.name, rec.Body.String())
			}
		} else if len(r.Flow.Steps) != 1 || r.Flow.Steps[0].ID != tc.step || r.Flow.Steps[0].Status != "error" || !strings.Contains(r.Flow.Steps[0].Message, tc.in) ||
			r.Flow.Steps[0].Type == "" || r.Flow.Installed.Failed != 1 || r.Flow.Installed.Success != 0 || r.Flow.Installed.Total < 2 {
			t.Errorf("%s: %s", tc.name, rec.Body.String())
		}
		a.state(t, "broken", "unconfigured")
	}
	if list := a.list(t, ""); list != "[]" {
		t.Fatalf("installed: %s", list)
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayInstallOutsidePolicy(t *testing.T) {
	a := startFlowAPI(t, nil, "--sandbox")
	out := filepath.Join(t.TempDir(), "outbox")
	rec, r := a.install(t, "writer", flowDoc(t, 0, "writer", "message:manual", nil, []map[string]any{step("write", "file:"+out, nil)}))
	if rec.Code != 400 || len(r.Flow.Steps) != 1 || r.Flow.Steps[0].ID != "write" || r.Flow.Steps[0].Status != "error" || !strings.Contains(r.Flow.Steps[0].Message, "not granted") {
		t.Fatalf("outside the policy: %d %s", rec.Code, rec.Body.String())
	}
	a.state(t, "writer", "unconfigured")
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayInstallReplaces(t *testing.T) {
	a := startFlowAPI(t, nil)
	if rec, _ := a.install(t, "swapped", flowDoc(t, 0, "swapped", "message:manual", nil, []map[string]any{step("first", "passthrough", nil)})); rec.Code != 200 {
		t.Fatalf("first: %d %s", rec.Code, rec.Body.String())
	}
	old, _ := a.f.runner("swapped")
	rec, r := a.install(t, "swapped", flowDoc(t, 1, "swapped", "message:manual", nil, []map[string]any{step("second", "passthrough", nil)}))
	if rec.Code != 200 || r.Flow.Steps[1].ID != "second" {
		t.Fatalf("second: %d %s", rec.Code, rec.Body.String())
	}
	if next, _ := a.f.runner("swapped"); next == old || stateOf(a.f, "swapped").Info.Steps[1].ID != "second" {
		t.Fatal("the new version does not run")
	}
	a.state(t, "swapped", "started")
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayInstallRequestLimits(t *testing.T) {
	a := startFlowAPI(t, nil, "--max-bytes", "2048")
	doc := flowDoc(t, 0, "big", "message:manual", nil, []map[string]any{step("convert", "passthrough", map[string]any{"padding": strings.Repeat("x", 4096)})})
	if rec, r := a.install(t, "big", doc); rec.Code != 413 || r.Flow.Status != "failed" || !strings.Contains(r.Flow.Message, "2048") {
		t.Fatalf("oversized: %d %s", rec.Code, rec.Body.String())
	}
	small := flowDoc(t, 0, "small", "message:manual", nil, nil)
	for _, timeout := range []string{"soon", "-1", "1.5"} {
		if rec, r := a.install(t, "small", small, "timeout", timeout); rec.Code != 400 || !strings.Contains(r.Flow.Message, "timeout") {
			t.Fatalf("timeout %q: %d %s", timeout, rec.Code, rec.Body.String())
		}
		for _, op := range [][2]string{{"DELETE", "uninstall"}, {"GET", "stop"}, {"GET", "restart"}} {
			if rec := a.do(op[0], flowPath("small", op[1]), "", "timeout", timeout); rec.Code != 400 || !strings.Contains(rec.Body.String(), "timeout") {
				t.Fatalf("%s with timeout %q: %d %s", op[1], timeout, rec.Code, rec.Body.String())
			}
		}
	}
	if rec, _ := a.install(t, "small", small, "timeout", "0"); rec.Code != 200 {
		t.Fatalf("timeout 0: %d %s", rec.Code, rec.Body.String())
	}
	a.state(t, "big", "unconfigured")
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayFlowLifecycle(t *testing.T) {
	a := startFlowAPI(t, nil)
	ticks := register(t, stepdef.Source, tickSource{})
	if rec, _ := a.install(t, "ticking", flowDoc(t, 0, "ticking", ticks, nil, nil)); rec.Code != 200 {
		t.Fatalf("install: %d %s", rec.Code, rec.Body.String())
	}
	a.lifecycle(t, "GET", "ticking", "pause", 200, "pause")
	a.state(t, "ticking", "suspended")
	a.lifecycle(t, "GET", "ticking", "resume", 200, "resume")
	a.state(t, "ticking", "started")
	a.lifecycle(t, "GET", "ticking", "stop", 200, "stop")
	a.state(t, "ticking", "stopped")
	if info := a.info(t, "ticking"); info["uptime"] != "0" {
		t.Fatalf("uptime of a stopped flow: %v", info)
	}
	a.lifecycle(t, "GET", "ticking", "stop", 200, "stop") // idempotent
	if r := a.lifecycle(t, "GET", "ticking", "pause", 400, "pause"); r.Flow.Message == gateway.MessageNotInstalled {
		t.Fatalf("pause of a stopped flow: %+v", r)
	}
	a.lifecycle(t, "GET", "ticking", "resume", 400, "resume")
	a.lifecycle(t, "GET", "ticking", "start", 200, "start")
	a.state(t, "ticking", "started")
	a.lifecycle(t, "GET", "ticking", "start", 200, "start") // idempotent
	a.lifecycle(t, "GET", "ticking", "restart", 200, "start", "timeout", "1")
	a.state(t, "ticking", "started")
	a.lifecycle(t, "GET", "ticking", "pause", 200, "pause")
	a.lifecycle(t, "GET", "ticking", "start", 200, "start") // resumes
	a.state(t, "ticking", "started")
	for _, op := range [][3]string{{"GET", "start", "start"}, {"GET", "stop", "stop"}, {"GET", "restart", "start"}, {"GET", "pause", "pause"},
		{"GET", "resume", "resume"}, {"DELETE", "uninstall", "stop"}} {
		if r := a.lifecycle(t, op[0], "nothing", op[1], 400, op[2]); r.Flow.Message != gateway.MessageNotInstalled {
			t.Errorf("%s of nothing: %+v", op[1], r)
		}
	}
	a.state(t, "nothing", "unconfigured")
	if info := a.info(t, "nothing"); len(info) != 3 {
		t.Errorf("info of nothing: %v", info)
	}
	a.lifecycle(t, "DELETE", "ticking", "uninstall", 200, "stop")
	a.state(t, "ticking", "unconfigured")
	if list := a.list(t, ""); list != "[]" {
		t.Fatalf("list after uninstall: %s", list)
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayForcedUninstallIsPrompt(t *testing.T) {
	a := startFlowAPI(t, nil)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	defer close(release)
	counter := register(t, stepdef.Action, countAction{new(atomic.Int64), entered, release})
	doc := flowDoc(t, 0, "blocked", register(t, stepdef.Source, burstSource(1)), nil, []map[string]any{action(counter, nil)})
	if rec, _ := a.install(t, "blocked", doc); rec.Code != 200 {
		t.Fatalf("install: %d %s", rec.Code, rec.Body.String())
	}
	<-entered
	began := time.Now()
	a.lifecycle(t, "DELETE", "blocked", "uninstall", 200, "stop", "timeout", "1")
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("a forced uninstall took %v", took)
	}
	a.state(t, "blocked", "unconfigured")
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayFlowLists(t *testing.T) {
	a := startFlowAPI(t, nil)
	if list := a.list(t, ""); list != "[]" {
		t.Fatalf("empty list: %s", list)
	}
	if rec := a.do("GET", "/api/integration/list/flows/details", ""); rec.Code != 200 || rec.Body.String() != "[]" {
		t.Fatalf("empty details: %d %s", rec.Code, rec.Body.String())
	}
	for _, id := range []string{"b", "a", "c"} {
		if rec, _ := a.install(t, id, flowDoc(t, 0, id, "message:manual", nil, nil)); rec.Code != 200 {
			t.Fatalf("install %s: %d %s", id, rec.Code, rec.Body.String())
		}
	}
	a.lifecycle(t, "GET", "b", "pause", 200, "pause")
	a.lifecycle(t, "GET", "c", "stop", 200, "stop")
	for query, want := range map[string]string{
		"":                             `[{"id":"a"},{"id":"b"},{"id":"c"}]`,
		"?filterByStatus=started":      `[{"id":"a"}]`,
		"?filterByStatus=SUSPENDED":    `[{"id":"b"}]`,
		"?filterByStatus=stopped":      `[{"id":"c"}]`,
		"?filterByStatus=unconfigured": `[]`,
		"?filterByStatus=":             `[{"id":"a"},{"id":"b"},{"id":"c"}]`,
	} {
		if got := a.list(t, query); got != want {
			t.Errorf("list%s: %s, want %s", query, got, want)
		}
	}
	rec := a.do("GET", "/api/integration/list/flows/details?filterByStatus=suspended", "")
	var details []struct{ Flow map[string]any }
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &details) != nil || len(details) != 1 ||
		details[0].Flow["id"] != "b" || details[0].Flow["status"] != "suspended" || details[0].Flow["isRunning"] != false {
		t.Fatalf("details: %d %s", rec.Code, rec.Body.String())
	}
	rec = a.do("GET", "/api/integration/list/flows/details", "")
	if json.Unmarshal(rec.Body.Bytes(), &details) != nil || len(details) != 3 || details[0].Flow["id"] != "a" || details[0].Flow["status"] != "started" {
		t.Fatalf("all details: %s", rec.Body.String())
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayStatusEnvelopes(t *testing.T) {
	a := startFlowAPI(t, nil)
	if rec, _ := a.install(t, "env", flowDoc(t, 0, "env", "message:manual", nil, nil)); rec.Code != 200 {
		t.Fatalf("install: %d", rec.Code)
	}
	for _, tc := range []struct{ call, path, message string }{
		{"status", "/integration/flow/{flowId}/status", "started"},
		{"isstarted", "/integration/flow/{flowId}/isstarted", "true"},
	} {
		rec := a.do("GET", flowPath("env", tc.call), "", "Accept", "application/json")
		var e gateway.Envelope
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/json" || json.Unmarshal(rec.Body.Bytes(), &e) != nil ||
			e.Message != tc.message || e.Path != tc.path || e.Status != 200 || e.ID != "1" || e.Details != gateway.DetailsSuccess {
			t.Errorf("%s as JSON: %d %s", tc.call, rec.Code, rec.Body.String())
		}
		rec = a.do("GET", flowPath("env", tc.call), "", "Accept", "text/plain")
		if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") || rec.Body.String() != tc.message {
			t.Errorf("%s as text: %d %s", tc.call, rec.Code, rec.Body.String())
		}
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayEscapedFlowIDs(t *testing.T) {
	a := startFlowAPI(t, nil)
	for _, id := range []string{"with space", "with/slash", "ünïcødé"} {
		rec, r := a.install(t, id, flowDoc(t, 0, id, "message:manual", nil, nil))
		if rec.Code != 200 || r.Flow.ID != id {
			t.Fatalf("install %q: %d %s", id, rec.Code, rec.Body.String())
		}
		a.state(t, id, "started")
		a.lifecycle(t, "GET", id, "stop", 200, "stop")
		a.lifecycle(t, "DELETE", id, "uninstall", 200, "stop")
		a.state(t, id, "unconfigured")
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayPublicFlowList(t *testing.T) {
	a := startFlowAPI(t, nil, "--gateway-public", "GET /api/integration/list/flows")
	if rec := call(a.h, "GET", "/api/integration/list/flows", ""); rec.Code != 200 || rec.Body.String() != "[]" {
		t.Fatalf("public list: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(a.h, "POST", flowPath("x", "install"), string(flowDoc(t, 0, "x", "message:manual", nil, nil))); rec.Code != 401 {
		t.Fatalf("install without a token: %d", rec.Code)
	}
	if rec := call(a.h, "GET", "/api/integration/list/flows/details", ""); rec.Code != 401 {
		t.Fatalf("details without a token: %d", rec.Code)
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayFlowCallsWhileStopping(t *testing.T) {
	a := startFlowAPI(t, nil)
	if rec, _ := a.install(t, "x", flowDoc(t, 0, "x", "message:manual", nil, nil)); rec.Code != 200 {
		t.Fatalf("install: %d", rec.Code)
	}
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
	for _, r := range [][2]string{{"GET", flowPath("x", "stop")}, {"POST", flowPath("x", "install")}, {"GET", flowPath("x", "info")}} {
		if rec := a.do(r[0], r[1], ""); rec.Code != 503 {
			t.Errorf("%s %s while stopping: %d", r[0], r[1], rec.Code)
		}
	}
	// Once the registry is closed it answers ErrStopping: 503 too.
	rep := a.f.Install("y", flowDoc(t, 0, "y", "message:manual", nil, nil), time.Second)
	rec := httptest.NewRecorder()
	gateway.WriteReport(rec, reportStatus(rep.Err), installReport("y", nil, rep, 0))
	if rec.Code != 503 {
		t.Errorf("install after close: %d %s", rec.Code, rec.Body.String())
	}
}

func TestReadFlowDocument(t *testing.T) {
	doc := []byte(`{"dil":{"integrations":{"integration":[{"tenant":"t0","environment":"e0","flows":{"flow":[
		{"id":"other","steps":{"step":{"id":"o","type":"source","uri":"x"}}},
		{"id":"me","options":{"version":"2.1","environment":"e1"},"steps":{"step":[{"id":"s","type":"source","uri":"timer:t"},{"id":"k","type":"sink"}]}}]}}]}}}`)
	d := readFlowDocument("me", doc)
	if d.version != "2.1" || d.tenant != "t0" || d.environment != "e1" || len(d.steps) != 2 || d.steps[0] != (documentStep{"s", "source", "timer:t"}) || d.steps[1] != (documentStep{"k", "sink", ""}) {
		t.Fatalf("%+v", d)
	}
	if d := readFlowDocument("other", doc); len(d.steps) != 1 || d.steps[0].id != "o" {
		t.Fatalf("%+v", d)
	}
	for _, bad := range []string{"", "{", `{"dil":{}}`, "flow me {"} {
		if d := readFlowDocument("me", []byte(bad)); len(d.steps) != 0 || d.version != "" {
			t.Errorf("%q: %+v", bad, d)
		}
	}
}
