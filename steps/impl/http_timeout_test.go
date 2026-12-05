package impl

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dif/message"
	stepdef "dif/steps/definition"
)

// TestHTTPStepsReportOneTimeout: the steps on the shared HTTP client report
// running out of socketTimeout with one error, whichever of the client's two
// timers notices first: no response when the server stalls before its
// headers, response not read when it stalls in the body. The error wraps
// context.DeadlineExceeded and is transient. The caller's own deadline is
// not reported as socketTimeout.
func TestHTTPStepsReportOneTimeout(t *testing.T) {
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // so that the server notices when the client hangs up
		if strings.HasSuffix(r.URL.Path, "/body") {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
		}
		select { // until the client gives up, or the test ends
		case <-r.Context().Done():
		case <-done:
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(done) }) // runs first

	steps := []struct {
		uri  string
		opts func(path string) map[string]any
		body string
	}{
		{"rest", func(path string) map[string]any {
			return map[string]any{"host": srv.URL, "path": path, "trustStoreFile": ""}
		}, "x"},
		{"soap", func(path string) map[string]any { return map[string]any{"path": srv.URL + path, "action": "op"} }, "<op/>"},
		{"graphql", func(path string) map[string]any { return map[string]any{"url": srv.URL + path, "query": "{ x }"} }, ""},
	}
	stalls := []struct {
		name, path string
		timeout    int
		ctxTimeout time.Duration
		want       string
	}{
		{"headers", "/headers", 50, 0, "no response within socketTimeout 50ms"},
		{"body", "/body", 500, 0, "response not read within socketTimeout 500ms"},
		{"caller deadline", "/headers", 5000, 50 * time.Millisecond, "context deadline exceeded"},
	}
	for _, s := range steps {
		for _, c := range stalls {
			t.Run(s.uri+"/"+c.name, func(t *testing.T) {
				opts := s.opts(c.path)
				opts["socketTimeout"] = c.timeout
				p := mustProcessor(t, stepdef.Action, s.uri, opts).(stepdef.ActionProcessor)
				ctx := context.Background()
				if c.ctxTimeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, c.ctxTimeout)
					defer cancel()
				}
				_, err := p.Process(ctx, message.New(s.body))
				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), c.want) {
					t.Errorf("err = %v, want %q wrapping context.DeadlineExceeded", err, c.want)
				}
				if c.ctxTimeout > 0 && strings.Contains(err.Error(), "socketTimeout") {
					t.Errorf("err = %v, want the caller's deadline, not socketTimeout", err)
				}
				if stepdef.IsPermanent(err) {
					t.Errorf("err = %v is permanent; a timeout is transient", err)
				}
			})
		}
	}
}
