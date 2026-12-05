package impl

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"reflect"
	"strings"
	"testing"

	"dif/message"
	stepdef "dif/steps/definition"
)

// logRecords runs the log step with opts on m under a JSON logger and
// returns the records it wrote, decoded, and the output as it was.
func logRecords(t *testing.T, opts map[string]any, m message.Message) ([]map[string]any, string) {
	t.Helper()
	var buf bytes.Buffer
	ctx := stepdef.WithLogger(context.Background(), slog.New(slog.NewJSONHandler(&buf, nil)))
	p := mustProcessor(t, stepdef.Action, "log", opts).(stepdef.ActionProcessor)
	out, err := p.Process(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out, m) {
		t.Errorf("message = %v, want it passed on", out)
	}
	var recs []map[string]any
	dec := json.NewDecoder(bytes.NewReader(buf.Bytes()))
	for dec.More() {
		var r map[string]any
		if err := dec.Decode(&r); err != nil {
			t.Fatalf("record %q: %v", buf.String(), err)
		}
		recs = append(recs, r)
	}
	return recs, buf.String()
}

func TestLog(t *testing.T) {
	headers := map[string]any{"greeting": "hello", "metadata.timestamp": "now", "n": "42"}
	tests := []struct {
		name    string
		opts    map[string]any
		headers any // nil: no headers attribute
		body    any // nil: no body attribute
	}{
		{"defaults", nil, nil, nil},
		{"headers", map[string]any{"showHeaders": true}, headers, nil},
		{"body", map[string]any{"showBody": "true"}, nil, "hi"},
		{"both", map[string]any{"showHeaders": true, "showBody": true, "showException": true}, headers, "hi"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := message.Message{message.TraceID: "abc", message.Timestamp: "now", message.Body: "hi", message.OriginalBody: "hi", "greeting": "hello", "n": 42}
			want := maps.Clone(in)
			recs, out := logRecords(t, tt.opts, in)
			if !reflect.DeepEqual(in, want) {
				t.Errorf("message = %v, want it unchanged: %v", in, want)
			}
			if len(recs) != 1 {
				t.Fatalf("records = %q, want one", out)
			}
			r := recs[0]
			if r["level"] != "INFO" || r["msg"] != "message" || r["step"] != "test-step" || r["trace_id"] != "abc" {
				t.Errorf("record = %v, want INFO message of step test-step with trace_id abc", r)
			}
			if !reflect.DeepEqual(r["headers"], tt.headers) {
				t.Errorf("headers = %v, want %v", r["headers"], tt.headers)
			}
			if !reflect.DeepEqual(r["body"], tt.body) {
				t.Errorf("body = %v, want %v", r["body"], tt.body)
			}
		})
	}
}

// TestLogMasksCredentials: with showHeaders the log step shows the names of
// credential headers but not their values, nor the inbound record that
// repeats them.
func TestLogMasksCredentials(t *testing.T) {
	in := message.Message{message.TraceID: "abc", message.Body: "hi", "Authorization": "Bearer s3cret", "cookie": "session=s3cret",
		"Set-Cookie": "id=s3cret", "Proxy-Authorization": "Basic s3cret", "X-Api-Key": "s3cret", "X-Request-Id": "req-1"}
	in.RecordInbound()
	recs, out := logRecords(t, map[string]any{"showHeaders": true}, in)
	if strings.Contains(out, "s3cret") || strings.Contains(out, message.Inbound) {
		t.Errorf("log = %q, shows a credential", out)
	}
	if len(recs) != 1 {
		t.Fatalf("records = %q, want one", out)
	}
	got, _ := recs[0]["headers"].(map[string]any)
	want := map[string]any{"Authorization": "***", "cookie": "***", "Set-Cookie": "***", "Proxy-Authorization": "***", "X-Api-Key": "***", "X-Request-Id": "req-1"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("headers = %v, want %v", got, want)
	}
}

func TestLogInvalid(t *testing.T) {
	wantInvalid(t, stepdef.Action, "log", map[string]any{"showBody": "yes"}, `option showBody: want boolean, got "yes"`)
	wantInvalid(t, stepdef.Action, "log", map[string]any{"level": "INFO"}, "unknown option level")
}

func TestLogUsesFlowLogger(t *testing.T) {
	global := captureLog(t)
	var flow bytes.Buffer
	ctx := stepdef.WithLogger(context.Background(), slog.New(slog.NewTextHandler(&flow, &slog.HandlerOptions{ReplaceAttr: dropTime})))

	p := mustProcessor(t, stepdef.Action, "log", map[string]any{"showBody": true}).(stepdef.ActionProcessor)
	if _, err := p.Process(ctx, message.Message{message.TraceID: "abc", message.Body: "hi"}); err != nil {
		t.Fatal(err)
	}
	if want := "level=INFO msg=message step=test-step trace_id=abc body=hi\n"; flow.String() != want {
		t.Errorf("flow log = %q, want %q", flow.String(), want)
	}
	if global.Len() != 0 {
		t.Errorf("default log = %q, want nothing", global.String())
	}
}
