package gateway

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func marshal(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestReportOfLifecycleCall(t *testing.T) {
	r := NewReport("orders", EventPause, MessagePaused, "", 12*time.Millisecond+400*time.Microsecond)
	want := `{"flow":{"id":"orders","name":"orders","event":"pause","time":"12 milliseconds","message":"Paused flow successfully","status":"success"}}`
	if got := marshal(t, r); got != want || r.HTTPStatus() != 200 {
		t.Fatalf("got %s (%d)", got, r.HTTPStatus())
	}
	r = NewReport("orders", EventStart, MessageStarted, MessageNotInstalled, 0)
	want = `{"flow":{"id":"orders","name":"orders","event":"start","time":"0 milliseconds","message":"Flow is not installed","status":"failed"}}`
	if got := marshal(t, r); got != want || r.HTTPStatus() != 400 {
		t.Fatalf("got %s (%d)", got, r.HTTPStatus())
	}
}

func TestReportOfInstall(t *testing.T) {
	r := NewReport("orders", EventStart, MessageStarted, "", time.Second)
	r.Flow.Version = "3"
	r.SetSteps(2, []ReportStep{{ID: "in", URI: "timer:tick", Type: "source", Status: StepSuccess}, {ID: "out", Type: "sink", Status: StepSuccess}})
	r.Flow.Warnings = []string{"careful"}
	want := `{"flow":{"id":"orders","name":"orders","version":"3","event":"start","time":"1000 milliseconds","message":"Started flow successfully","status":"success",` +
		`"installed":{"total":2,"success":2,"failed":0},` +
		`"steps":[{"id":"in","uri":"timer:tick","type":"source","status":"success"},{"id":"out","type":"sink","status":"success"}],"warnings":["careful"]}}`
	if got := marshal(t, r); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}

	r = NewReport("orders", EventStart, MessageStarted, "step out: broken\nreally", 0)
	r.SetSteps(4, []ReportStep{{ID: "out", Type: "sink", Status: StepError, Message: "broken"}})
	want = `{"flow":{"id":"orders","name":"orders","event":"start","time":"0 milliseconds","message":"step out: broken really","status":"failed",` +
		`"installed":{"total":4,"success":0,"failed":1},"steps":[{"id":"out","type":"sink","status":"error","message":"broken"}]}}`
	if got := marshal(t, r); got != want || r.HTTPStatus() != 400 {
		t.Fatalf("got  %s\nwant %s", got, want)
	}

	// Unknown steps: the counts are there, no steps are.
	r = NewReport("orders", EventStart, MessageStarted, "not DIL", 0)
	r.SetSteps(0, nil)
	if got := marshal(t, r); !strings.Contains(got, `"installed":{"total":0,"success":0,"failed":0}}}`) {
		t.Fatalf("got %s", got)
	}
}

func TestWriteReportIsJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteReport(rec, 0, NewReport("x", EventStop, MessageStopped, "nope", 0))
	if rec.Code != 400 || rec.Header().Get("Content-Type") != "application/json" || !strings.HasPrefix(rec.Body.String(), `{"flow":`) {
		t.Fatalf("%d %q %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	rec = httptest.NewRecorder()
	WriteReport(rec, 503, NewReport("x", EventStop, MessageStopped, "stopping", 0))
	if rec.Code != 503 {
		t.Fatalf("status %d", rec.Code)
	}
}

func TestOneLine(t *testing.T) {
	if got := OneLine(" a\r\nb\n\tc  d "); got != "a b c d" {
		t.Fatalf("got %q", got)
	}
	long := strings.Repeat("é", MessageMax)
	got := OneLine(long)
	if len(got) > MessageMax || !strings.HasSuffix(got, "...") || !strings.HasPrefix(got, "é") {
		t.Fatalf("cut to %d bytes: %q...", len(got), got[:10])
	}
	if !json.Valid([]byte(marshal(t, got))) || strings.ContainsRune(got, '�') {
		t.Fatal("cut inside a character")
	}
}

func TestInfoShapes(t *testing.T) {
	installed := FlowInfo{Flow: InfoFlow{ID: "a", Name: "A", IsRunning: true, Status: StatusStarted, Version: "1", Environment: "test", Tenant: "t", Uptime: Uptime(62*time.Second + 300*time.Millisecond)}}
	want := `{"flow":{"id":"a","name":"A","isRunning":true,"status":"started","version":"1","environment":"test","tenant":"t","uptime":"1m2s"}}`
	if got := marshal(t, installed); got != want {
		t.Fatalf("got %s", got)
	}
	stopped := FlowInfo{Flow: InfoFlow{ID: "a", Status: StatusStopped, Uptime: Uptime(0), Failure: "source failed"}}
	want = `{"flow":{"id":"a","isRunning":false,"status":"stopped","uptime":"0","failure":"source failed"}}`
	if got := marshal(t, stopped); got != want {
		t.Fatalf("got %s", got)
	}
	none := FlowInfo{Flow: InfoFlow{ID: "b", Status: StatusUnconfigured}}
	want = `{"flow":{"id":"b","isRunning":false,"status":"unconfigured"}}`
	if got := marshal(t, none); got != want {
		t.Fatalf("got %s", got)
	}
	if got := marshal(t, []ListedFlow{{"a"}, {"b"}}); got != `[{"id":"a"},{"id":"b"}]` {
		t.Fatalf("got %s", got)
	}
}
