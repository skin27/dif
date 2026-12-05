package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// blockingTool is a test-only tool that blocks until released or cancelled.
type blockingTool struct {
	started   chan struct{}
	release   chan struct{}
	cancelled chan struct{}
}

const blockingToolName = "test_block"

func registerBlockingTool(t *testing.T, s *Server) *blockingTool {
	t.Helper()
	b := &blockingTool{started: make(chan struct{}, 64), release: make(chan struct{}), cancelled: make(chan struct{}, 64)}
	def := Tool{
		Name: blockingToolName, Title: "Block", Description: "Blocks until released.",
		InputSchema: map[string]any{"type": "object", "additionalProperties": false},
		Annotations: readOnlyLocal(),
	}
	err := s.registerTool(def, func(ctx context.Context, _ json.RawMessage) (any, error) {
		b.started <- struct{}{}
		select {
		case <-b.release:
			return map[string]any{"released": true}, nil
		case <-ctx.Done():
			b.cancelled <- struct{}{}
			return nil, ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// waitFor receives from ch or fails the test after a generous timeout.
func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// eventually polls cond until it holds or fails the test.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// postOver sends one handshake-era message to srv and returns the status.
func postOver(ctx context.Context, srv *httptest.Server, body []byte) (int, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, resp.Header, nil
}

// callBlocking starts n blocking tool calls; their statuses arrive on the
// returned channel, which is closed when all have finished.
func callBlocking(t *testing.T, ctx context.Context, srv *httptest.Server, n int) <-chan string {
	body := rpcMessage(t, 1, methodToolsCall, map[string]any{"name": blockingToolName})
	results := make(chan string, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, _, err := postOver(ctx, srv, body)
			if err != nil {
				results <- err.Error()
				return
			}
			results <- fmt.Sprint(status)
		}()
	}
	go func() {
		wg.Wait()
		close(results)
	}()
	return results
}

func TestHTTPConcurrentCallsUnderTheCap(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	b := registerBlockingTool(t, s)
	const n = 4
	srv := httptest.NewServer(newTestHTTPHandler(t, s, func(c *HTTPConfig) { c.MaxConcurrent = n }))
	defer srv.Close()

	results := callBlocking(t, context.Background(), srv, n)
	for i := range n {
		waitFor(t, b.started, fmt.Sprintf("call %d to start", i))
	}
	close(b.release) // all n run at once, then finish
	for got := range results {
		if got != "200" {
			t.Errorf("call answered %s, want 200", got)
		}
	}
}

func TestHTTPConcurrencyCap(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	b := registerBlockingTool(t, s)
	srv := httptest.NewServer(newTestHTTPHandler(t, s, func(c *HTTPConfig) { c.MaxConcurrent = 2 }))
	defer srv.Close()
	list := rpcMessage(t, 9, methodToolsList, nil)

	results := callBlocking(t, context.Background(), srv, 2)
	waitFor(t, b.started, "the first call")
	waitFor(t, b.started, "the second call")

	status, hdr, err := postOver(context.Background(), srv, list)
	if err != nil || status != http.StatusServiceUnavailable || hdr.Get("Retry-After") != "1" {
		t.Fatalf("over the cap: status %d, Retry-After %q, err %v; want 503 and 1", status, hdr.Get("Retry-After"), err)
	}

	b.release <- struct{}{}
	if got := <-results; got != "200" {
		t.Errorf("released call answered %s", got)
	}
	eventually(t, "a slot to free", func() bool {
		status, _, err := postOver(context.Background(), srv, list)
		return err == nil && status == http.StatusOK
	})

	close(b.release)
	for got := range results {
		if got != "200" {
			t.Errorf("call answered %s", got)
		}
	}
}

func TestHTTPDisconnectCancelsTheTool(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	b := registerBlockingTool(t, s)
	srv := httptest.NewServer(newTestHTTPHandler(t, s, func(c *HTTPConfig) { c.MaxConcurrent = 1 }))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := callBlocking(t, ctx, srv, 1)
	waitFor(t, b.started, "the call to start")
	cancel()
	waitFor(t, b.cancelled, "the tool to see its context cancelled")
	if got := <-results; got == "200" {
		t.Errorf("the cancelled call answered 200")
	}

	list := rpcMessage(t, 2, methodToolsList, nil)
	eventually(t, "the slot of the cancelled call to free", func() bool {
		status, _, err := postOver(context.Background(), srv, list)
		return err == nil && status == http.StatusOK
	})
}

// lockedBuffer is a log sink safe for the handler's goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func TestHTTPLogging(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := newTestHTTPHandler(t, newTestServer(t), func(c *HTTPConfig) { c.Logger = logger })

	const secret = "ARGSECRET"
	wrongToken := "WRONGTOKEN" + strings.Repeat("y", 30)
	send := func(body []byte, mutate func(*http.Request)) {
		t.Helper()
		serveHTTP(h, postRequest(bytes.NewReader(body), mutate))
	}
	send(rpcMessage(t, 1, methodToolsCall, map[string]any{"name": "dif_explain", "arguments": map[string]any{}}), nil)
	send(rpcMessage(t, 2, methodToolsCall, map[string]any{"name": "dif_explain", "arguments": map[string]any{"code": secret + "-1"}}), nil)
	send(rpcMessage(t, 3, methodToolsCall, map[string]any{"name": secret + "_tool\nforged line"}), nil)
	send(rpcMessage(t, 4, methodToolsList, nil), func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+wrongToken) })
	send(rpcMessage(t, 5, methodToolsCall, withMeta(map[string]any{"name": "dif_explain"}, statelessMeta())),
		statelessHeaders(methodToolsCall, secret))

	out := logs.String()
	for _, banned := range []string{testToken, "WRONGTOKEN", secret, `"arguments"`} {
		if strings.Contains(out, banned) {
			t.Errorf("the log contains %q:\n%s", banned, out)
		}
	}

	type line struct {
		Level    string `json:"level"`
		Msg      string `json:"msg"`
		Tool     string `json:"tool"`
		Outcome  string `json:"outcome"`
		Duration *int64 `json:"duration_ms"`
		Status   int    `json:"status"`
		Remote   string `json:"remote"`
	}
	var calls []string
	var authRefused bool
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		var l line
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			t.Fatalf("log line %q: %v", sc.Text(), err)
		}
		switch l.Msg {
		case "mcp tool call":
			if l.Duration == nil {
				t.Errorf("tool call line without duration_ms: %s", sc.Text())
			}
			calls = append(calls, l.Tool+"/"+l.Outcome)
		case "mcp request refused":
			if l.Status == http.StatusUnauthorized {
				authRefused = l.Level == "WARN" && l.Remote != ""
			}
		}
	}
	want := []string{"dif_explain/ok", "dif_explain/tool_error", "unknown/protocol_error", "dif_explain/protocol_error"}
	if strings.Join(calls, ",") != strings.Join(want, ",") {
		t.Errorf("tool call lines %v, want %v", calls, want)
	}
	if !authRefused {
		t.Errorf("no Warn line with the remote address for the refused credential:\n%s", out)
	}
}
