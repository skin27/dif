package engine

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
)

// logRecord is a record a captureHandler kept: its level, message and
// attributes (those of the logger first), with group names as key prefixes.
type logRecord struct {
	Level slog.Level
	Msg   string
	Attrs []slog.Attr
}

// Attr returns the value of attribute key as text, and whether the record has it.
func (r logRecord) Attr(key string) (string, bool) {
	for _, a := range r.Attrs {
		if a.Key == key {
			return a.Value.String(), true
		}
	}
	return "", false
}

func (r logRecord) String() string {
	var b strings.Builder
	b.WriteString(r.Level.String() + " " + r.Msg)
	for _, a := range r.Attrs {
		fmt.Fprintf(&b, " %s=%s", a.Key, a.Value)
	}
	return b.String()
}

// logCapture keeps the records of the loggers of newLogCapture, for a test to
// inspect.
type logCapture struct {
	mu      sync.Mutex
	records []logRecord
}

// newLogCapture returns a logger whose records c keeps.
func newLogCapture() (*slog.Logger, *logCapture) {
	c := &logCapture{}
	return slog.New(&captureHandler{c: c}), c
}

func (c *logCapture) Records() []logRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]logRecord(nil), c.records...)
}

// Find returns the first record with level and msg whose attributes include
// the key-value pairs kv (compared as text), and whether there is one.
func (c *logCapture) Find(level slog.Level, msg string, kv ...any) (logRecord, bool) {
next:
	for _, r := range c.Records() {
		if r.Level != level || r.Msg != msg {
			continue
		}
		for i := 0; i+1 < len(kv); i += 2 {
			if v, ok := r.Attr(fmt.Sprint(kv[i])); !ok || v != fmt.Sprint(kv[i+1]) {
				continue next
			}
		}
		return r, true
	}
	return logRecord{}, false
}

func (c *logCapture) String() string {
	var b strings.Builder
	for _, r := range c.Records() {
		b.WriteString(r.String() + "\n")
	}
	return b.String()
}

type captureHandler struct {
	c      *logCapture
	attrs  []slog.Attr
	prefix string // the open groups, each followed by a dot
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	rec := logRecord{Level: r.Level, Msg: r.Message, Attrs: append([]slog.Attr(nil), h.attrs...)}
	r.Attrs(func(a slog.Attr) bool {
		rec.Attrs = append(rec.Attrs, slog.Attr{Key: h.prefix + a.Key, Value: a.Value.Resolve()})
		return true
	})
	h.c.mu.Lock()
	h.c.records = append(h.c.records, rec)
	h.c.mu.Unlock()
	return nil
}

func (h *captureHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	n := &captureHandler{c: h.c, prefix: h.prefix, attrs: append([]slog.Attr(nil), h.attrs...)}
	for _, a := range attrs {
		n.attrs = append(n.attrs, slog.Attr{Key: h.prefix + a.Key, Value: a.Value.Resolve()})
	}
	return n
}

func (h *captureHandler) WithGroup(name string) slog.Handler {
	return &captureHandler{c: h.c, attrs: h.attrs, prefix: h.prefix + name + "."}
}
