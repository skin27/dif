package definition

import (
	"context"
	"log/slog"
	"time"

	"dif/message"
)

// The attribute keys of a log record about a flow. A record has a constant
// message; what varies goes into attributes under these keys. A record never
// holds a message body, a header value or a secret, unless a step whose
// purpose is to log them (the log step) was asked to by its flow.
const (
	LogFlow      = "flow"        // the flow id; the runner adds it to the logger of a run
	LogStep      = "step"        // the step id
	LogMessageID = "message_id"  // message.MessageID of the message concerned
	LogTraceID   = "trace_id"    // message.TraceID of the message concerned
	LogDuration  = "duration_ms" // how long something took, in milliseconds
	LogError     = "error"       // the text of an error
)

type loggerKey struct{}

// WithLogger returns ctx carrying the flow's logger, for processors to log to.
func WithLogger(ctx context.Context, l *slog.Logger) context.Context {
	return context.WithValue(ctx, loggerKey{}, l)
}

// Logger returns the flow's logger from ctx, or slog.Default() if it has none.
func Logger(ctx context.Context) *slog.Logger {
	if l, ok := ctx.Value(loggerKey{}).(*slog.Logger); ok && l != nil {
		return l
	}
	return slog.Default()
}

// MessageAttrs returns the attributes that identify m in a log record:
// message_id and trace_id, those of the two m has.
func MessageAttrs(m message.Message) []any {
	var attrs []any
	if id, ok := m[message.MessageID].(string); ok && id != "" {
		attrs = append(attrs, LogMessageID, id)
	}
	if id, ok := m[message.TraceID].(string); ok && id != "" {
		attrs = append(attrs, LogTraceID, id)
	}
	return attrs
}

// ErrorAttr returns err as the attribute error, its text.
func ErrorAttr(err error) slog.Attr {
	if err == nil {
		return slog.String(LogError, "")
	}
	return slog.String(LogError, err.Error())
}

// Millis returns d as the attribute key in whole milliseconds, the unit of
// every duration in a log record (duration_ms, delay_ms, timeout_ms).
func Millis(key string, d time.Duration) slog.Attr {
	return slog.Int64(key, d.Milliseconds())
}
