package definition_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"dif/message"
	stepdef "dif/steps/definition"
)

// TestLogger: without a logger in the context a step logs to slog.Default();
// with one, to that one.
func TestLogger(t *testing.T) {
	if got := stepdef.Logger(context.Background()); got != slog.Default() {
		t.Errorf("Logger without one = %p, want slog.Default()", got)
	}
	if got := stepdef.Logger(stepdef.WithLogger(context.Background(), nil)); got != slog.Default() {
		t.Errorf("Logger with nil = %p, want slog.Default()", got)
	}
	var buf bytes.Buffer
	l := slog.New(slog.NewTextHandler(&buf, nil))
	ctx := stepdef.WithLogger(context.Background(), l)
	if got := stepdef.Logger(ctx); got != l {
		t.Fatalf("Logger = %p, want the logger of WithLogger %p", got, l)
	}
	stepdef.Logger(ctx).Info("hello")
	if buf.Len() == 0 {
		t.Error("the logger of the context wrote nothing")
	}
}

// TestMessageAttrs: the ids a message has, under their keys, and nothing for
// the ones it has not.
func TestMessageAttrs(t *testing.T) {
	tests := []struct {
		name string
		m    message.Message
		want []any
	}{
		{"none", message.Message{message.Body: "secret"}, nil},
		{"both", message.Message{message.MessageID: "m1", message.TraceID: "t1", message.Body: "secret"}, []any{"message_id", "m1", "trace_id", "t1"}},
		{"message id only", message.Message{message.MessageID: "m1"}, []any{"message_id", "m1"}},
		{"trace id only", message.Message{message.TraceID: "t1"}, []any{"trace_id", "t1"}},
		{"empty ids", message.Message{message.MessageID: "", message.TraceID: ""}, nil},
		{"nil message", nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := stepdef.MessageAttrs(tt.m); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("MessageAttrs = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestErrorAttrAndMillis(t *testing.T) {
	if got := stepdef.ErrorAttr(errors.New("boom")); got.Key != "error" || got.Value.String() != "boom" {
		t.Errorf("ErrorAttr = %v", got)
	}
	if got := stepdef.ErrorAttr(nil); got.Key != "error" || got.Value.String() != "" {
		t.Errorf("ErrorAttr(nil) = %v", got)
	}
	if got := stepdef.Millis("delay_ms", 1500*time.Microsecond); got.Key != "delay_ms" || got.Value.Kind() != slog.KindInt64 || got.Value.Int64() != 1 {
		t.Errorf("Millis = %v (%v)", got, got.Value.Kind())
	}
}
