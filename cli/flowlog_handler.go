package cli

import (
	"context"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// flowLogTime is the timestamp of a line of a flow's log, as the files have
// had it from the start (log.LstdFlags|log.Lmicroseconds).
const flowLogTime = "2006/01/02 15:04:05.000000"

// lineHandler is the slog.Handler of a flow's log: one line per record, for
// a person to read. A line is the time, the level unless it is INFO, the
// message, then the attributes as key=value in order; a value with a space,
// a quote, an equals sign or a control character is quoted. The keys of a
// group are prefixed with its name and a dot. It is safe for concurrent use:
// each record is one Write.
type lineHandler struct {
	mu     *sync.Mutex // shared by the handlers derived from one another
	w      io.Writer
	pre    []byte // the attributes of WithAttrs, formatted
	prefix string // the open groups, each followed by a dot
}

func newLineHandler(w io.Writer) *lineHandler {
	return &lineHandler{mu: &sync.Mutex{}, w: w}
}

// Enabled reports true at every level: the log of a flow is all it logs.
func (h *lineHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *lineHandler) Handle(_ context.Context, r slog.Record) error {
	buf := make([]byte, 0, 128)
	if !r.Time.IsZero() {
		buf = r.Time.Round(0).AppendFormat(buf, flowLogTime)
		buf = append(buf, ' ')
	}
	if r.Level != slog.LevelInfo {
		buf = append(buf, r.Level.String()...)
		buf = append(buf, ' ')
	}
	buf = append(buf, oneLine(r.Message)...)
	buf = append(buf, h.pre...)
	r.Attrs(func(a slog.Attr) bool {
		buf = appendAttr(buf, h.prefix, a)
		return true
	})
	buf = append(buf, '\n')
	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := h.w.Write(buf)
	return err
}

func (h *lineHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	n := *h
	n.pre = append([]byte(nil), h.pre...)
	for _, a := range attrs {
		n.pre = appendAttr(n.pre, h.prefix, a)
	}
	return &n
}

func (h *lineHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	n := *h
	n.prefix = h.prefix + name + "."
	return &n
}

// appendAttr appends " key=value" for a, with the group prefix; a group
// appends its attributes, and an empty attribute or group nothing.
func appendAttr(buf []byte, prefix string, a slog.Attr) []byte {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return buf
	}
	if a.Value.Kind() == slog.KindGroup {
		if a.Key != "" {
			prefix += a.Key + "."
		}
		for _, g := range a.Value.Group() {
			buf = appendAttr(buf, prefix, g)
		}
		return buf
	}
	buf = append(buf, ' ')
	buf = append(buf, quoted(prefix+a.Key)...)
	buf = append(buf, '=')
	var v string
	switch a.Value.Kind() {
	case slog.KindTime:
		v = a.Value.Time().Round(0).Format(time.RFC3339Nano)
	default:
		v = a.Value.String()
	}
	return append(buf, quoted(v)...)
}

// quoted returns s, quoted when it is empty or has a space, a quote, an
// equals sign or a character that is not printable.
func quoted(s string) string {
	if s == "" || strings.IndexFunc(s, func(r rune) bool {
		return r == ' ' || r == '"' || r == '=' || !unicode.IsPrint(r)
	}) >= 0 {
		return strconv.Quote(s)
	}
	return s
}

// oneLine returns msg with its line breaks escaped, so that a record stays
// one line.
func oneLine(msg string) string {
	if !strings.ContainsAny(msg, "\r\n") {
		return msg
	}
	return strings.NewReplacer("\r", `\r`, "\n", `\n`).Replace(msg)
}
