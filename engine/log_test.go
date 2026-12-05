package engine

import (
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

// logRun runs f under a capturing logger: it starts the flow, sends m to it
// when m is not nil and waits for its result, then stops the flow.
func logRun(t *testing.T, f *flowdef.Flow, m message.Message) *logCapture {
	t.Helper()
	logger, logged := newLogCapture()
	results := make(chan result, 1)
	r := NewRunner(f, func(res *Result, err error) { results <- result{res, err} })
	r.SetLogger(logger)
	must(t, r.Start())
	if m != nil {
		must(t, r.Send(m))
		next(t, results)
	}
	must(t, r.Stop())
	_ = r.Wait() // a source that failed reports it here; the log is what is tested
	return logged
}

func identified(body string) message.Message {
	m := message.New(body)
	m[message.MessageID], m[message.TraceID] = "m-1", "t-1"
	return m
}

// TestLogRecords: the engine's records have a constant message, the level of
// what happened and the attributes of the flow, the step and the message.
func TestLogRecords(t *testing.T) {
	failingStop := func() *flowdef.Flow {
		act := &flowdef.Node{ID: "pool", Kind: flowdef.Action, Processor: &stopper{err: errors.New("close: broken pipe")}}
		return &flowdef.Flow{Source: &flowdef.Node{ID: "s", Kind: flowdef.Source, Next: []*flowdef.Node{act}}}
	}
	scriptedFlow := func(redeliveries int, errs ...error) *flowdef.Flow {
		var ran []string
		calls := 0
		f := withError(&ran, scripted{&calls, errs}, redeliveries)
		f.Error.RedeliveryDelay = time.Millisecond
		return f
	}
	tests := []struct {
		name  string
		flow  *flowdef.Flow
		msg   message.Message
		level slog.Level
		text  string
		attrs []any // key-value pairs the record has
	}{
		{"redelivery", scriptedFlow(1, errors.New("down")), identified("-"), slog.LevelWarn, "step failed, redelivering",
			[]any{"step", "x", "message_id", "m-1", "trace_id", "t-1", "error", "down", "redelivery", 1, "redeliveries", 1, "delay_ms", 1}},
		{"permanent failure", scriptedFlow(3, stepdef.Permanent(errors.New("bad input"))), identified("-"), slog.LevelWarn, "failed permanently, not redelivered",
			[]any{"step", "x", "message_id", "m-1", "trace_id", "t-1", "error", "bad input"}},
		{"failing stop hook", failingStop(), nil, slog.LevelWarn, "step did not stop cleanly",
			[]any{"step", "pool", "error", "close: broken pipe"}},
		{"source stops with an error", flow(failingSource{}), nil, slog.LevelError, "source stopped",
			[]any{"error", "port in use"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.flow.ID = "logged"
			logged := logRun(t, tt.flow, tt.msg)
			if _, ok := logged.Find(tt.level, tt.text, append([]any{"flow", "logged"}, tt.attrs...)...); !ok {
				t.Errorf("no %s record %q with %v in:\n%s", tt.level, tt.text, tt.attrs, logged)
			}
			for _, r := range logged.Records() {
				if v, ok := r.Attr("flow"); !ok || v != "logged" {
					t.Errorf("record without the flow: %s", r)
				}
			}
		})
	}
}

// TestLogLeavesOutPayload: whatever fails, no record of the flow holds the
// body or a header value of the message.
func TestLogLeavesOutPayload(t *testing.T) {
	const body, header = "BODY-MARKER-7f3a", "HEADER-MARKER-9c1e"
	calls := 0
	x := &flowdef.Node{ID: "x", Kind: flowdef.Action, Processor: scripted{&calls, []error{errors.New("down")}}}
	f := &flowdef.Flow{ID: "leak", Source: &flowdef.Node{ID: "a", Kind: flowdef.Source, Next: []*flowdef.Node{x}},
		Error: &flowdef.ErrorHandler{ID: "h", Redeliveries: 2, RedeliveryDelay: time.Millisecond,
			Route: &flowdef.Node{ID: "z", Kind: flowdef.Action, Processor: scripted{&calls, []error{stepdef.Permanent(errors.New("dead letter refused"))}}}}}
	m := identified(body)
	m["X-Secret"] = header
	m["Authorization"] = "Bearer " + header
	logged := logRun(t, f, m)
	recs := logged.Records()
	if len(recs) == 0 {
		t.Fatal("the failing flow logged nothing")
	}
	for _, r := range recs {
		if s := r.String(); strings.Contains(s, body) || strings.Contains(s, header) {
			t.Errorf("record holds message content: %s", s)
		}
	}
}
