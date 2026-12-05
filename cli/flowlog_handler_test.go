package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/slogtest"
	"time"
)

// parseLine reads a line of lineHandler back into the map slogtest wants:
// time, level (INFO when the line has none), msg, and the attributes, a group
// as a map. It reads keys and values as the handler writes them; a message is
// what comes before the first key=value.
func parseLine(t *testing.T, line string) map[string]any {
	t.Helper()
	m := map[string]any{}
	rest := line
	if ts := regexp.MustCompile(`^\d{4}/\d\d/\d\d \d\d:\d\d:\d\d\.\d{6} `).FindString(rest); ts != "" {
		m[slog.TimeKey] = strings.TrimSpace(ts)
		rest = rest[len(ts):]
	}
	m[slog.LevelKey] = "INFO"
	if lv, after, ok := strings.Cut(rest, " "); ok && regexp.MustCompile(`^(DEBUG|WARN|ERROR)([+-]\d+)?$|^INFO[+-]\d+$`).MatchString(lv) {
		m[slog.LevelKey], rest = lv, after
	}
	attr := regexp.MustCompile(` ("(?:\\.|[^"\\])*"|[^ ="]+)=("(?:\\.|[^"\\])*"|[^ "]*)`)
	first := attr.FindStringIndex(rest)
	msg := rest
	if first != nil {
		msg = rest[:first[0]]
	}
	m[slog.MessageKey] = msg
	if first == nil {
		return m
	}
	for _, kv := range attr.FindAllStringSubmatch(rest[first[0]:], -1) {
		key, val := unquote(t, kv[1]), unquote(t, kv[2])
		dst := m
		parts := strings.Split(key, ".")
		for _, g := range parts[:len(parts)-1] {
			sub, ok := dst[g].(map[string]any)
			if !ok {
				sub = map[string]any{}
				dst[g] = sub
			}
			dst = sub
		}
		dst[parts[len(parts)-1]] = val
	}
	return m
}

func unquote(t *testing.T, s string) string {
	t.Helper()
	if !strings.HasPrefix(s, `"`) {
		return s
	}
	u, err := strconv.Unquote(s)
	if err != nil {
		t.Fatalf("unquote %s: %v", s, err)
	}
	return u
}

// TestLineHandlerSlogtest runs the conformance tests of testing/slogtest; the
// line format writes every value as text.
func TestLineHandlerSlogtest(t *testing.T) {
	var buf bytes.Buffer
	slogtest.Run(t, func(*testing.T) slog.Handler {
		buf.Reset()
		return newLineHandler(&buf)
	}, func(t *testing.T) map[string]any {
		line := strings.TrimSuffix(buf.String(), "\n")
		if strings.Contains(line, "\n") {
			t.Fatalf("more than one line: %q", buf.String())
		}
		return parseLine(t, line)
	})
}

func TestLineHandler(t *testing.T) {
	at := time.Date(2026, 12, 5, 10, 4, 5, 123456789, time.Local)
	tests := []struct {
		name  string
		log   func(*slog.Logger)
		level slog.Level
		want  string
	}{
		{"info has no level", func(l *slog.Logger) { l.Info("flow loaded", "flow", "hello", "from", "a.dil") }, slog.LevelInfo,
			"2026/12/05 10:04:05.123456 flow loaded flow=hello from=a.dil\n"},
		{"other levels have one", func(l *slog.Logger) { l.Warn("step failed, redelivering", "step", "x", "delay_ms", 5) }, slog.LevelWarn,
			"2026/12/05 10:04:05.123456 WARN step failed, redelivering step=x delay_ms=5\n"},
		{"quotes", func(l *slog.Logger) {
			l.Error("source stopped", "error", `open "a b": denied`, "empty", "", "eq", "a=b", "nl", "x\ny")
		}, slog.LevelError,
			`2026/12/05 10:04:05.123456 ERROR source stopped error="open \"a b\": denied" empty="" eq="a=b" nl="x\ny"` + "\n"},
		{"attrs and groups in order", func(l *slog.Logger) {
			l.With("flow", "f").WithGroup("g").With("a", 1).Info("m", slog.Group("h", "b", true), "c", errors.New("boom"))
		}, slog.LevelInfo,
			"2026/12/05 10:04:05.123456 m flow=f g.a=1 g.h.b=true g.c=boom\n"},
		{"a message stays one line", func(l *slog.Logger) { l.Info("two\nlines") }, slog.LevelInfo,
			`2026/12/05 10:04:05.123456 two\nlines` + "\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			h := newLineHandler(&buf)
			// A record at a fixed time, built as the logger would build it.
			tt.log(slog.New(fixedTime{h, at}))
			if got := buf.String(); got != tt.want {
				t.Errorf("line = %q\nwant   %q", got, tt.want)
			}
		})
	}
}

// fixedTime gives every record of its handler the same time.
type fixedTime struct {
	slog.Handler
	at time.Time
}

func (f fixedTime) Handle(ctx context.Context, r slog.Record) error {
	r.Time = f.at
	return f.Handler.Handle(ctx, r)
}
func (f fixedTime) WithAttrs(a []slog.Attr) slog.Handler {
	return fixedTime{f.Handler.WithAttrs(a), f.at}
}
func (f fixedTime) WithGroup(n string) slog.Handler { return fixedTime{f.Handler.WithGroup(n), f.at} }

// TestLineHandlerConcurrent: records logged at once from many goroutines are
// whole lines, none interleaved with another.
func TestLineHandlerConcurrent(t *testing.T) {
	var buf bytes.Buffer
	l := slog.New(newLineHandler(&buf)).With("flow", "f")
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 50 {
				l.Info("message processed", "seq", fmt.Sprintf("%d-%d", i, j), "text", "a b c")
			}
		}()
	}
	wg.Wait()
	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 1000 {
		t.Fatalf("%d lines, want 1000", len(lines))
	}
	whole := regexp.MustCompile(`^\S+ \S+ message processed flow=f seq=\d+-\d+ text="a b c"$`)
	for _, line := range lines {
		if !whole.MatchString(line) {
			t.Fatalf("line %q is not one whole record", line)
		}
	}
}
