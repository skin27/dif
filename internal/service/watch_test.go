package service

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dif/api"
	"dif/engine"
	"dif/message"
	stepdef "dif/steps/definition"
)

// tickSource emits a message every few milliseconds until it is stopped.
type tickSource struct{}

func (s tickSource) Run(ctx context.Context, emit stepdef.Emit) error {
	return s.RunReady(ctx, emit, func() {})
}
func (tickSource) RunReady(ctx context.Context, emit stepdef.Emit, ready func()) error {
	ready()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if emit(message.New(nil), nil) != nil {
				return nil
			}
		}
	}
}

// flowDoc is the document writeFlow writes; version makes its size differ, so
// that a watcher sees an edit whatever the resolution of the file times.
func flowDoc(t *testing.T, version int, id, source string, sourceOptions map[string]any, actions []map[string]any) []byte {
	t.Helper()
	data, err := os.ReadFile(writeFlow(t, t.TempDir(), "flow.json", id, source, sourceOptions, actions))
	if err != nil {
		t.Fatal(err)
	}
	return append(data, bytes.Repeat([]byte("\n"), version)...)
}

// publish saves a file as an editor or a deployment does: complete, by a
// rename. On Windows a rename fails while a reader has the target open.
func publish(t *testing.T, path string, data []byte) {
	t.Helper()
	hidden := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp")
	if err := os.WriteFile(hidden, data, 0600); err != nil {
		t.Fatal(err)
	}
	retry(t, func() error { return os.Rename(hidden, path) })
}

func retry(t *testing.T, f func() error) {
	t.Helper()
	var err error
	for range 400 {
		if err = f(); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(err)
}

// watching is a running service that watches its files.
type watching struct {
	t      *testing.T
	s      *Service
	logs   *lockedBuffer
	cancel context.CancelFunc
	done   <-chan error
}

// startWatching runs a service with --watch at a short interval and waits
// until it is ready.
func startWatching(t *testing.T, channels *api.ChannelConfig, args ...string) *watching {
	t.Helper()
	o := options(t, append([]string{"--watch", "--watch-interval=20ms", "--shutdown-timeout=5s"}, args...)...)
	o.Channels = channels
	w := &watching{t: t, logs: &lockedBuffer{}}
	w.s = New(o, w.logs)
	w.cancel, w.done = startService(t, w.s)
	w.await("the service is ready", w.ready)
	return w
}

func (w *watching) await(what string, condition func() bool) {
	w.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			w.t.Fatalf("timed out waiting until %s; reload %+v; logs:\n%s", what, w.reload(), w.logs.String())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// awaitLog waits for a log record: the service writes it just before or after
// the state it is about changes.
func (w *watching) awaitLog(text string) {
	w.t.Helper()
	w.await("the log has "+text, func() bool { return strings.Contains(w.logs.String(), text) })
}

func (w *watching) ready() bool { ready, _, _, _ := w.s.snapshot(); return ready }

func (w *watching) flows() []engine.FlowStatus { _, _, _, flows := w.s.snapshot(); return flows }

func (w *watching) reload() reloadStatus {
	if r := w.s.reloadStatus(); r != nil {
		return *r
	}
	return reloadStatus{}
}

// awaitReload waits for the last reload to have this result with this
// generation running, and for the service to be ready with it.
func (w *watching) awaitReload(generation int, result string) reloadStatus {
	w.t.Helper()
	w.await(fmt.Sprintf("generation %d is %s", generation, result), func() bool {
		r := w.reload()
		return r.Generation == generation && r.Result == result && w.ready()
	})
	return w.reload()
}

func (w *watching) status() string {
	response := httptest.NewRecorder()
	w.s.Handler().ServeHTTP(response, httptest.NewRequest("GET", "/status", nil))
	return response.Body.String()
}

// stop terminates the service and checks that it drained everything.
func (w *watching) stop() {
	w.t.Helper()
	w.cancel()
	if err := finish(w.t, w.done); err != nil {
		w.t.Fatalf("shutdown: %v; logs:\n%s", err, w.logs.String())
	}
	if active, queued := w.s.work.Counts(); active != 0 || queued != 0 {
		w.t.Fatalf("work leaked: %d active, %d queued", active, queued)
	}
}

// frozen reports that a counter does not move any more.
func frozen(count *atomic.Int64) bool {
	n := count.Load()
	time.Sleep(60 * time.Millisecond)
	return count.Load() == n
}

// TestWatchAddsAndRemovesFlows: a watching service runs what its directory
// holds, also when that is nothing, or only a document without flows.
func TestWatchAddsAndRemovesFlows(t *testing.T) {
	for _, library := range []bool{false, true} {
		t.Run(fmt.Sprint("library=", library), func(t *testing.T) { testWatchAddsAndRemovesFlows(t, library) })
	}
}

func testWatchAddsAndRemovesFlows(t *testing.T, library bool) {
	dir := t.TempDir()
	if library {
		publish(t, filepath.Join(dir, "library.dil"), []byte("resource Note { content: `shared` }\n"))
	}
	var count atomic.Int64
	counter := register(t, stepdef.Action, countAction{count: &count})
	source := register(t, stepdef.Source, tickSource{})
	w := startWatching(t, nil, "--dir", dir)
	if r := w.reload(); len(w.flows()) != 0 || r.Generation != 1 || r.Result != reloadOK {
		t.Fatalf("empty directory: %d flows, reload %+v", len(w.flows()), r)
	}
	w.awaitLog(`"msg":"service ready","flows":0,"generation":1`)

	path := filepath.Join(dir, "ticker.json")
	publish(t, path, flowDoc(t, 1, "ticker", source, nil, []map[string]any{action(counter, nil)}))
	w.awaitReload(2, reloadOK)
	w.await("the added flow runs", func() bool { return count.Load() > 0 })
	if flows := w.flows(); len(flows) != 1 || flows[0].ID != "ticker" {
		t.Fatal(flows)
	}
	w.awaitLog(`"msg":"reload completed","generation":2,"flows":1,"added":1,"removed":0,"kept":0`)

	retry(t, func() error { return os.Remove(path) })
	w.awaitReload(3, reloadOK)
	if len(w.flows()) != 0 || !frozen(&count) {
		t.Fatalf("deleted file: %d flows", len(w.flows()))
	}
	w.awaitLog(`"msg":"reload completed","generation":3,"flows":0,"added":0,"removed":1,"kept":0`)
	if status := w.status(); !strings.Contains(status, `"ready":true`) || !strings.Contains(status, `"reload":{"generation":3,`) {
		t.Fatal(status)
	}
	w.stop()
}

func TestWatchEditReplacesFlowInSameService(t *testing.T) {
	dir := t.TempDir()
	var first, second atomic.Int64
	counterA := register(t, stepdef.Action, countAction{count: &first})
	counterB := register(t, stepdef.Action, countAction{count: &second})
	source := register(t, stepdef.Source, tickSource{})
	path := filepath.Join(dir, "ticker.json")
	publish(t, path, flowDoc(t, 1, "ticker", source, nil, []map[string]any{action(counterA, nil)}))
	w := startWatching(t, nil, "--dir", dir)
	service := w.s
	w.await("the first version runs", func() bool { return first.Load() > 0 })

	publish(t, path, flowDoc(t, 2, "ticker", source, nil, []map[string]any{action(counterB, nil)}))
	r := w.awaitReload(2, reloadOK)
	w.await("the second version runs", func() bool { return second.Load() > 0 })
	if !frozen(&first) {
		t.Fatal("the first version still runs")
	}
	if w.s != service || r.Error != "" || r.Time == "" {
		t.Fatalf("reload %+v", r)
	}
	status := w.status()
	if !strings.Contains(status, `"reload":{"generation":2,"time":"`) || !strings.HasSuffix(strings.TrimSpace(status), `"result":"ok"}}`) {
		t.Fatalf("reload is not the last field of /status: %s", status)
	}
	w.awaitLog(`"msg":"reload completed","generation":2,"flows":1,"added":0,"removed":0,"kept":1`)
	w.stop()
}

func TestWatchRejectsBrokenEditAndKeepsRunning(t *testing.T) {
	dir := t.TempDir()
	var first, second atomic.Int64
	counterA := register(t, stepdef.Action, countAction{count: &first})
	counterB := register(t, stepdef.Action, countAction{count: &second})
	source := register(t, stepdef.Source, tickSource{})
	path := filepath.Join(dir, "ticker.json")
	publish(t, path, flowDoc(t, 1, "ticker", source, nil, []map[string]any{action(counterA, nil)}))
	w := startWatching(t, nil, "--dir", dir)
	w.await("the first version runs", func() bool { return first.Load() > 0 })
	since := w.flows()[0].Since

	rejected := func(what, code string) {
		t.Helper()
		w.await(what+" is rejected", func() bool {
			r := w.reload()
			return r.Result == reloadRejected && strings.Contains(r.Error, code)
		})
		n := first.Load()
		w.await("the first version keeps running", func() bool { return first.Load() > n })
		status := w.status()
		if r := w.reload(); r.Generation != 1 || !w.ready() || !w.flows()[0].Since.Equal(since) || strings.Contains(status, "MARKER") {
			t.Fatalf("%s: reload %+v, status %s", what, r, status)
		}
	}

	// A file that is cut off: the status says what failed, not what it holds.
	publish(t, path, []byte(`{"dil": {"description": "MARKER-4711", "integrations": {`))
	rejected("a truncated file", "static validation failed")
	w.awaitLog(`"msg":"reload rejected"`)

	// A step with a wrong option: code, flow, step and the name of the option.
	wrong := flowDoc(t, 3, "ticker", source, nil, []map[string]any{action("setheader", map[string]any{"name": "x", "value": "MARKER-4712", "bogus": "MARKER-4713"})})
	publish(t, path, wrong)
	rejected("an unknown option", "unknown-option: flow ticker, step action, option bogus")

	publish(t, path, flowDoc(t, 4, "ticker", source, nil, []map[string]any{action(counterB, nil)}))
	if r := w.awaitReload(2, reloadOK); r.Error != "" {
		t.Fatalf("reload %+v", r)
	}
	w.await("the completed version runs", func() bool { return second.Load() > 0 })
	if !frozen(&first) {
		t.Fatal("the first version still runs")
	}
	w.stop()
}

func connectSTOMP(t *testing.T, s *Service) *stompClient {
	t.Helper()
	conn, err := net.Dial("tcp", s.stomp.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	c := &stompClient{t: t, conn: conn, r: bufio.NewReader(conn)}
	c.send("CONNECT", "", "accept-version", "1.2", "host", "dif", "login", "orders-app", "passcode", "test-passcode")
	c.expect("CONNECTED")
	return c
}

// TestWatchQueuedMessagesSurviveReload: the channels live across generations.
// A message that waits in a memory queue without a consumer is processed by
// the flow a reload adds, and messages sent while a reload replaces the
// consumer are each processed once.
func TestWatchQueuedMessagesSurviveReload(t *testing.T) {
	t.Setenv(STOMPPasswordEnv, "test-passcode")
	dir := t.TempDir()
	var first, second atomic.Int64
	counterA := register(t, stepdef.Action, countAction{count: &first})
	counterB := register(t, stepdef.Action, countAction{count: &second})
	w := startWatching(t, stompConfig(), "--dir", dir)
	c := connectSTOMP(t, w.s)
	sent := 0
	send := func() {
		t.Helper()
		sent++
		c.send("SEND", fmt.Sprint("order-", sent), "destination", "/queue/orders", "receipt", fmt.Sprint(sent))
		c.expect("RECEIPT")
	}
	total := func() int64 { return first.Load() + second.Load() }

	send() // nothing consumes the queue yet
	path := filepath.Join(dir, "consumer.json")
	publish(t, path, flowDoc(t, 1, "consumer", "queue:orders", nil, []map[string]any{action(counterA, nil)}))
	w.awaitReload(2, reloadOK)
	w.await("the waiting message is processed", func() bool { return first.Load() == 1 })

	send()
	send()
	publish(t, path, flowDoc(t, 2, "consumer", "queue:orders", nil, []map[string]any{action(counterB, nil)}))
	for range 20 { // while the reload happens
		send()
		time.Sleep(3 * time.Millisecond)
	}
	w.awaitReload(3, reloadOK)
	send()
	w.await("every message is processed", func() bool { return total() == int64(sent) })
	time.Sleep(60 * time.Millisecond)
	if total() != int64(sent) || second.Load() == 0 {
		t.Fatalf("%d messages sent, %d + %d processed", sent, first.Load(), second.Load())
	}
	w.stop()
}

func TestWatchRejectsEditOutsidePolicy(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(t.TempDir(), "outbox")
	path := filepath.Join(dir, "writer.json")
	publish(t, path, flowDoc(t, 1, "writer", "message:manual", nil, nil))
	w := startWatching(t, nil, "--dir", dir, "--sandbox")
	since := w.flows()[0].Since

	publish(t, path, flowDoc(t, 2, "writer", "message:manual", nil, []map[string]any{action("file:"+out, nil)}))
	w.await("the edit is rejected", func() bool { return w.reload().Result == reloadRejected })
	r := w.reload()
	if r.Generation != 1 || !strings.Contains(r.Error, "not-permitted: flow writer, step action") || strings.Contains(w.status(), "outbox") {
		t.Fatalf("reload %+v", r)
	}
	// The flows that run were never stopped, so the service never left ready.
	if !w.ready() || !w.flows()[0].Since.Equal(since) {
		t.Fatal("the running flow was restarted")
	}
	w.awaitLog("fs.write") // the log has the error itself
	if logs := w.logs.String(); strings.Contains(logs, "reload completed") || strings.Contains(logs, "reload drain") {
		t.Fatal(logs)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("the rejected program created its directory", err)
	}
	w.stop()
}

func TestWatchRollsBackWhenNewFlowsDoNotStart(t *testing.T) {
	dir := t.TempDir()
	var first, second atomic.Int64
	counterA := register(t, stepdef.Action, countAction{count: &first})
	counterB := register(t, stepdef.Action, countAction{count: &second})
	source := register(t, stepdef.Source, tickSource{})
	failing := register(t, stepdef.Source, controlledSource{startupError: true})
	path := filepath.Join(dir, "ticker.json")
	publish(t, path, flowDoc(t, 1, "ticker", source, nil, []map[string]any{action(counterA, nil)}))
	w := startWatching(t, nil, "--dir", dir)
	w.await("the first version runs", func() bool { return first.Load() > 0 })

	publish(t, path, flowDoc(t, 2, "ticker", failing, nil, []map[string]any{action(counterB, nil)}))
	r := w.awaitReload(1, reloadRolledBack)
	if r.Error != "start failed" {
		t.Fatalf("reload %+v", r)
	}
	w.awaitLog(`"msg":"reload rolled back"`)
	n := first.Load()
	w.await("the first version runs again", func() bool { return first.Load() > n })
	if second.Load() != 0 {
		t.Fatal("the failed version processed messages")
	}

	// The service is as it was: a later edit loads.
	publish(t, path, flowDoc(t, 3, "ticker", source, nil, []map[string]any{action(counterB, nil)}))
	w.awaitReload(2, reloadOK)
	w.await("the third version runs", func() bool { return second.Load() > 0 })
	w.stop()
}

// onceSource starts once: a second start fails, as a source does whose
// resource is gone.
type onceSource struct{ starts *atomic.Int64 }

func (s onceSource) Run(ctx context.Context, emit stepdef.Emit) error {
	return s.RunReady(ctx, emit, func() {})
}
func (s onceSource) RunReady(ctx context.Context, _ stepdef.Emit, ready func()) error {
	if s.starts.Add(1) > 1 {
		return errors.New("cannot start again")
	}
	ready()
	<-ctx.Done()
	return nil
}

// TestWatchExitsWhenRollbackFails: when neither the new flows nor the previous
// ones start, nothing runs, and the service exits as for a failed start.
func TestWatchExitsWhenRollbackFails(t *testing.T) {
	dir := t.TempDir()
	var starts atomic.Int64
	once := register(t, stepdef.Source, onceSource{&starts})
	failing := register(t, stepdef.Source, controlledSource{startupError: true})
	path := filepath.Join(dir, "flow.json")
	publish(t, path, flowDoc(t, 1, "flow", once, nil, nil))
	w := startWatching(t, nil, "--dir", dir)

	publish(t, path, flowDoc(t, 2, "flow", failing, nil, nil))
	err := finish(t, w.done)
	if err == nil || !strings.Contains(err.Error(), "the previous flows did not start again") {
		t.Fatalf("exit: %v; logs:\n%s", err, w.logs.String())
	}
	if logs := w.logs.String(); !strings.Contains(logs, `"msg":"reload failed"`) || !strings.Contains(logs, `"msg":"service stopped"`) {
		t.Fatal(logs)
	}
	if w.ready() || w.reload().Generation != 1 {
		t.Fatalf("ready after a failed reload: %+v", w.reload())
	}
	for _, f := range w.flows() {
		if f.State != api.Stopped {
			t.Fatal(f)
		}
	}
}

// TestWatchForcedDrainContinuesReload: a message that does not finish within
// the shutdown budget is cancelled, as on shutdown, and the new flows start.
func TestWatchForcedDrainContinuesReload(t *testing.T) {
	dir := t.TempDir()
	var first, second atomic.Int64
	entered := make(chan struct{}, 1)
	blocked := register(t, stepdef.Action, countAction{&first, entered, make(chan struct{})})
	counter := register(t, stepdef.Action, countAction{count: &second})
	source := register(t, stepdef.Source, burstSource(1))
	path := filepath.Join(dir, "flow.json")
	publish(t, path, flowDoc(t, 1, "flow", source, nil, []map[string]any{action(blocked, nil)}))
	w := startWatching(t, nil, "--dir", dir, "--shutdown-timeout=100ms")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("message did not start")
	}
	publish(t, path, flowDoc(t, 2, "flow", source, nil, []map[string]any{action(counter, nil)}))
	w.awaitReload(2, reloadOK)
	w.awaitLog(`"level":"ERROR","msg":"reload drain forced"`)
	w.await("the new flow runs", func() bool { return second.Load() == 1 })
	if first.Load() != 0 {
		t.Fatal("the cancelled message completed")
	}
	w.stop()
}

func TestWatchTerminationDuringReload(t *testing.T) {
	dir := t.TempDir()
	var count atomic.Int64
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	blocked := register(t, stepdef.Action, countAction{&count, entered, release})
	source := register(t, stepdef.Source, burstSource(1))
	path := filepath.Join(dir, "slow.json")
	publish(t, path, flowDoc(t, 1, "slow", source, nil, []map[string]any{action(blocked, nil)}))
	w := startWatching(t, nil, "--dir", dir)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("message did not start")
	}
	// The reload waits for the message of the running flow, which waits for us.
	publish(t, path, flowDoc(t, 2, "slow", source, nil, []map[string]any{action(blocked, nil)}))
	w.await("the reload drains the running flows", func() bool { return !w.ready() })
	w.cancel()
	select {
	case err := <-w.done:
		t.Fatalf("exited before the accepted message was done: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	w.stop()
	logs := w.logs.String()
	if count.Load() != 1 || strings.Contains(logs, "reload completed") || strings.Contains(logs, "reload rolled back") || !strings.Contains(logs, "service stopped") {
		t.Fatalf("%d messages; logs:\n%s", count.Load(), logs)
	}
}

// TestWatchBoundsCandidatePreparation: a candidate whose constructor hangs is
// rejected at the startup budget, and termination does not wait for it.
func TestWatchBoundsCandidatePreparation(t *testing.T) {
	dir := t.TempDir()
	var count atomic.Int64
	counter := register(t, stepdef.Action, countAction{count: &count})
	source := register(t, stepdef.Source, tickSource{})
	entered, release := make(chan struct{}, 8), make(chan struct{})
	slow := fmt.Sprintf("slowconstructor%d", processorID.Add(1))
	if err := api.RegisterStep(stepdef.Definition{Name: slow, Kind: stepdef.Source, Schema: []byte(`{"type":"object"}`), New: func(string, stepdef.Params) (stepdef.Processor, error) {
		entered <- struct{}{}
		<-release
		return burstSource(0), nil
	}}); err != nil {
		t.Fatal(err)
	}
	defer close(release)
	path := filepath.Join(dir, "ticker.json")
	publish(t, path, flowDoc(t, 1, "ticker", source, nil, []map[string]any{action(counter, nil)}))
	w := startWatching(t, nil, "--dir", dir, "--startup-timeout=3s")
	w.await("the first version runs", func() bool { return count.Load() > 0 })

	publish(t, path, flowDoc(t, 2, "ticker", slow, nil, nil))
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("constructor did not start")
	}
	if !w.ready() {
		t.Fatal("not ready while a candidate is prepared")
	}
	w.await("the candidate is rejected", func() bool { return w.reload().Result == reloadRejected })
	if r := w.reload(); r.Generation != 1 || r.Error != "preparation timed out" || !w.ready() {
		t.Fatalf("reload %+v", r)
	}
	n := count.Load()
	w.await("the first version keeps running", func() bool { return count.Load() > n })

	// Termination while the next candidate hangs in its constructor.
	publish(t, path, flowDoc(t, 3, "ticker", slow, nil, nil))
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("constructor did not start again")
	}
	w.stop()
}

// TestWatchFollowsProjectedSymlinks: Kubernetes changes a mounted ConfigMap by
// pointing the symlink ..data at a new directory; the files keep their names.
func TestWatchFollowsProjectedSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a ConfigMap projection needs symbolic links that a rename replaces")
	}
	dir := t.TempDir()
	var first, second atomic.Int64
	counterA := register(t, stepdef.Action, countAction{count: &first})
	counterB := register(t, stepdef.Action, countAction{count: &second})
	source := register(t, stepdef.Source, tickSource{})
	// Both versions have the same size and time: only the target differs.
	stamped := time.Now().Add(-time.Hour)
	docs := map[string][]byte{}
	for version, counter := range map[string]string{"v1": counterA, "v2": counterB} {
		docs[version] = flowDoc(t, 0, "ticker", source, nil, []map[string]any{action(counter, nil)})
	}
	for version, data := range docs {
		docs[version] = append(data, bytes.Repeat([]byte(" "), max(len(docs["v1"]), len(docs["v2"]))-len(data))...)
	}
	project := func(version string) {
		t.Helper()
		target := filepath.Join(dir, ".."+version)
		file := filepath.Join(target, "ticker.json")
		if err := os.Mkdir(target, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, docs[version], 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, stamped, stamped); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(".."+version, filepath.Join(dir, "..data_tmp")); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(dir, "..data_tmp"), filepath.Join(dir, "..data")); err != nil {
			t.Fatal(err)
		}
	}
	project("v1")
	if err := os.Symlink(filepath.Join("..data", "ticker.json"), filepath.Join(dir, "ticker.json")); err != nil {
		t.Fatal(err)
	}
	w := startWatching(t, nil, "--dir", dir)
	w.await("the first version runs", func() bool { return first.Load() > 0 })

	project("v2")
	w.awaitReload(2, reloadOK)
	w.await("the second version runs", func() bool { return second.Load() > 0 })
	if !frozen(&first) {
		t.Fatal("the first version still runs")
	}
	w.stop()
}

func TestWatchReloadsOnImportedDocument(t *testing.T) {
	dir := t.TempDir()
	var first, second atomic.Int64
	counterA := register(t, stepdef.Action, countAction{count: &first})
	counterB := register(t, stepdef.Action, countAction{count: &second})
	source := register(t, stepdef.Source, tickSource{})
	library := func(counter string) []byte {
		return []byte("flow ticker {\n  " + source + " as in\n    -> " + counter + " as count\n    -> passthrough as out\n}\n")
	}
	if err := os.Mkdir(filepath.Join(dir, "lib"), 0700); err != nil {
		t.Fatal(err)
	}
	// Only main.dil is an input; the watcher finds the documents it imports.
	main, lib := filepath.Join(dir, "main.dil"), filepath.Join(dir, "lib", "flows.dil")
	publish(t, lib, library(counterA))
	publish(t, main, []byte("import \"lib/flows.dil\" as lib\n"))
	w := startWatching(t, nil, "--file", main)
	w.await("the imported flow runs", func() bool { return first.Load() > 0 })

	publish(t, lib, library(counterB))
	w.awaitReload(2, reloadOK)
	w.await("the edited import runs", func() bool { return second.Load() > 0 })
	if !frozen(&first) {
		t.Fatal("the first version still runs")
	}

	// An import that is not there yet: put off, then rejected, and loaded
	// once it is, although the watcher does not know that file.
	extra := filepath.Join(dir, "lib", "later.dil")
	deferred := strings.Count(w.logs.String(), `"msg":"reload deferred"`)
	publish(t, main, []byte("import \"lib/flows.dil\" as lib\nimport \"lib/later.dil\" as later\n"))
	w.await("the missing import is rejected", func() bool { return w.reload().Result == reloadRejected })
	if r := w.reload(); r.Generation != 2 || !w.ready() {
		t.Fatalf("reload %+v", r)
	}
	w.awaitLog(`"msg":"reload rejected"`)
	if logs := w.logs.String(); strings.Count(logs, `"msg":"reload deferred"`) != deferred+1 || strings.Count(logs, `"msg":"reload rejected"`) != 1 {
		t.Fatal(logs)
	}
	time.Sleep(300 * time.Millisecond) // more than one retry of the same files
	if logs := w.logs.String(); strings.Count(logs, `"msg":"reload rejected"`) != 1 {
		t.Fatalf("the same rejection was logged again:\n%s", logs)
	}
	publish(t, extra, []byte("flow later {\n  "+source+" as in\n    -> "+counterA+" as count\n    -> passthrough as out\n}\n"))
	w.awaitReload(3, reloadOK)
	if len(w.flows()) != 2 {
		t.Fatal(w.flows())
	}
	w.stop()
}

// TestResolveInputsForWatching: what a watching service resolves differently.
func TestResolveInputsForWatching(t *testing.T) {
	dir, empty := t.TempDir(), t.TempDir()
	flow := writeFlow(t, dir, "a.json", "a", "message:a", nil, nil)
	gone := filepath.Join(dir, "gone.json")
	ctx := context.Background()
	unused := roundTripper(func() { t.Error("a URL was fetched again") })

	// An empty directory, and no documents at all.
	o := Options{Dirs: []string{empty}, MaxBytes: 1 << 20, FetchTimeout: "1s"}
	if docs, err := resolveInputs(ctx, o, unused, resolveMode{allowEmpty: true}); err != nil || len(docs) != 0 {
		t.Fatalf("empty directory: %v %v", docs, err)
	}
	if _, err := resolveInputs(ctx, o, unused, resolveMode{skipMissing: true}); err == nil {
		t.Fatal("empty directory accepted without allowEmpty")
	}
	// A file that is gone when it is opened.
	o = Options{Files: []string{gone, flow}, MaxBytes: 1 << 20, FetchTimeout: "1s"}
	if docs, err := resolveInputs(ctx, o, unused, resolveMode{skipMissing: true}); err != nil || len(docs) != 1 || docs[0].Info.ID != "a" {
		t.Fatalf("missing file: %v %v", docs, err)
	}
	if _, err := resolveInputs(ctx, o, unused, resolveMode{allowEmpty: true}); err == nil {
		t.Fatal("missing file accepted without skipMissing")
	}
	// The URL documents of the start are used again.
	data, err := os.ReadFile(writeFlow(t, t.TempDir(), "b.json", "b", "message:b", nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	o = Options{Files: []string{flow}, URLs: []string{"https://example.invalid/b.json"}, MaxBytes: 1 << 20, FetchTimeout: "1s"}
	docs, err := resolveInputs(ctx, o, unused, resolveMode{remote: []Document{{Name: "URL #1", Data: data}}})
	if err != nil || len(docs) != 2 || docs[1].Name != "URL #1" || docs[1].Info.ID != "b" || len(docs[0].Program.Info().Flows) != 2 {
		t.Fatalf("remote documents: %v %v", docs, err)
	}
}

type roundTripper func()

func (f roundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	f()
	return nil, errors.New("unexpected fetch")
}

func TestWithoutWatchFilesAreReadOnce(t *testing.T) {
	dir := t.TempDir()
	var first, second atomic.Int64
	counterA := register(t, stepdef.Action, countAction{count: &first})
	counterB := register(t, stepdef.Action, countAction{count: &second})
	source := register(t, stepdef.Source, tickSource{})
	path := filepath.Join(dir, "ticker.json")
	publish(t, path, flowDoc(t, 1, "ticker", source, nil, []map[string]any{action(counterA, nil)}))
	logs := &lockedBuffer{}
	s := New(options(t, "--dir", dir, "--shutdown-timeout=5s"), logs)
	cancel, done := startService(t, s)
	await(t, func() bool { return first.Load() > 0 })
	_, _, _, flows := s.snapshot()
	since := flows[0].Since

	publish(t, path, flowDoc(t, 2, "ticker", source, nil, []map[string]any{action(counterB, nil)}))
	time.Sleep(200 * time.Millisecond)
	status := httptest.NewRecorder()
	s.Handler().ServeHTTP(status, httptest.NewRequest("GET", "/status", nil))
	_, _, _, flows = s.snapshot()
	if strings.Contains(status.Body.String(), "reload") || second.Load() != 0 || !flows[0].Since.Equal(since) || s.reloadStatus() != nil {
		t.Fatalf("a service without --watch reloaded: %s", status.Body.String())
	}
	cancel()
	if err := finish(t, done); err != nil {
		t.Fatal(err)
	}
	if text := logs.String(); strings.Contains(text, "reload") || strings.Contains(text, "generation") || !strings.Contains(text, `"msg":"service ready","flows":1}`) {
		t.Fatal(text)
	}
}

// fakeScans answers the scans of a watcher from a list, repeating the last.
type fakeScans struct {
	next []stamps // nil: unreadable
	n    int
}

func (f *fakeScans) scan(Options, []string) (stamps, bool) {
	s := f.next[min(f.n, len(f.next)-1)]
	f.n++
	return s, s != nil
}

func signalled(w *watcher) bool {
	select {
	case <-w.changes:
		return true
	default:
		return false
	}
}

func TestWatcherSignalsStableChangesOnly(t *testing.T) {
	a, b, c := stamps{{path: "f", size: 1}}, stamps{{path: "f", size: 2}}, stamps{{path: "f", size: 3}}
	logs := &lockedBuffer{}
	scans := &fakeScans{}
	w := newWatcher(Options{WatchInterval: "1s"}, slog.New(slog.NewTextHandler(logs, nil)))
	w.scan = scans.scan
	w.loaded(nil, a, true)
	ticks := func(want bool, what string, next ...stamps) {
		t.Helper()
		for i, s := range next {
			scans.next, scans.n = []stamps{s}, 0
			w.tick()
			if got := signalled(w); got != (want && i == len(next)-1) {
				t.Fatalf("%s: scan %d signalled %v", what, i+1, got)
			}
		}
	}
	ticks(false, "nothing changed", a, a, a)
	// A change is signalled when the next scan sees the same: a file that is
	// still being written changes again.
	ticks(false, "a file being written", b, c)
	ticks(true, "a change that is complete", c)
	if fp, again, ok := w.begin(); !ok || again || !slices.Equal(fp, c) {
		t.Fatalf("begin: %v %v %v", fp, again, ok)
	}
	ticks(false, "the change is being loaded", c, c)
	if _, _, ok := w.begin(); ok {
		t.Fatal("a signal that is out of date started a reload")
	}

	// A scan that cannot read says nothing: no reload, no rejection, one log
	// record, and what follows must be stable again.
	ticks(false, "unreadable", nil, nil, nil, b)
	if strings.Count(logs.String(), "watch unreadable") != 1 {
		t.Fatal(logs.String())
	}
	ticks(true, "readable again and changed", b)
	w.begin()
	ticks(false, "unreadable again", nil)
	if strings.Count(logs.String(), "watch unreadable") != 2 {
		t.Fatal(logs.String())
	}

	// A rejected program is tried again now and then, not at every scan.
	w.reject(true)
	for i := 0; i < retryScans; i++ {
		ticks(false, "rejected", b)
	}
	ticks(true, "rejected, tried again", b)
	if _, again, ok := w.begin(); !ok || !again {
		t.Fatalf("begin: again %v, ok %v", again, ok)
	}
	w.reject(false)
	for i := 0; i < 2*retryScans; i++ {
		ticks(false, "rejected for good", b)
	}

	// After a deferral the next stable scan is loaded, whatever it is.
	w.retry()
	ticks(true, "deferred", b)

	// A reload changes the documents that are scanned: a scan of the old ones
	// is not compared with what the new program was built from.
	w.begin()
	w.loaded([]string{"import"}, c, true)
	ticks(false, "documents changed", c, c)
	ticks(false, "then edited", a)
	ticks(true, "and stable", a)
}

func TestWatcherRunStopsWithContext(t *testing.T) {
	scans := &fakeScans{next: []stamps{{{path: "f"}}}}
	w := newWatcher(Options{WatchInterval: "1ms"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var mu sync.Mutex
	w.scan = func(o Options, extra []string) (stamps, bool) {
		mu.Lock()
		defer mu.Unlock()
		return scans.scan(o, extra)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.run(ctx) }()
	select {
	case <-w.changes: // two equal scans of files nothing was loaded from
	case <-time.After(5 * time.Second):
		t.Fatal("no signal")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not stop")
	}
}

func TestScanInputs(t *testing.T) {
	dir := t.TempDir()
	flow := filepath.Join(dir, "a.json")
	explicit := filepath.Join(t.TempDir(), "explicit")
	for path, data := range map[string]string{flow: "{}", filepath.Join(dir, ".hidden.json"): "{}", filepath.Join(dir, "notes.txt"): "x", filepath.Join(dir, "b.dil"): ""} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "sub.json"), 0700); err != nil {
		t.Fatal(err)
	}
	imported := filepath.Join(t.TempDir(), "lib.dil")
	o := Options{Dirs: []string{dir}, Files: []string{explicit, flow}}
	first, ok := scanInputs(o, []string{imported, flow})
	if !ok || len(first) != 5 {
		t.Fatalf("scan: %v %+v", ok, first)
	}
	byPath := map[string]stamp{}
	for _, s := range first {
		byPath[s.path] = s
	}
	// A missing explicit file (named as it is loaded) and a missing import
	// have a stable stamp; a directory is not a file.
	if s := byPath[explicit+".json"]; !s.missing {
		t.Fatalf("missing explicit file: %+v", first)
	}
	if s := byPath[imported]; !s.missing {
		t.Fatalf("missing import: %+v", first)
	}
	if s := byPath[flow]; s.missing || s.size != 2 || s.mtime == 0 {
		t.Fatalf("flow file: %+v", s)
	}
	if s := byPath[filepath.Join(dir, "sub.json")]; s.missing || s.size != -1 {
		t.Fatalf("directory: %+v", s)
	}
	if again, ok := scanInputs(o, []string{imported, flow}); !ok || !slices.Equal(first, again) {
		t.Fatalf("an unchanged scan differs: %+v", again)
	}
	for what, change := range map[string]func() error{
		"edit":           func() error { return os.WriteFile(flow, []byte("{ }"), 0600) },
		"add":            func() error { return os.WriteFile(filepath.Join(dir, "c.json"), []byte("{}"), 0600) },
		"add yaml":       func() error { return os.WriteFile(filepath.Join(dir, "d.yaml"), []byte("dil: {}\n"), 0600) },
		"add xml":        func() error { return os.WriteFile(filepath.Join(dir, "e.xml"), []byte("<dil/>"), 0600) },
		"delete":         func() error { return os.Remove(filepath.Join(dir, "b.dil")) },
		"explicit file":  func() error { return os.WriteFile(explicit+".json", []byte("{}"), 0600) },
		"imported file":  func() error { return os.WriteFile(imported, []byte(""), 0600) },
		"hidden, no-op":  func() error { return os.WriteFile(filepath.Join(dir, ".hidden.json"), []byte("{ }"), 0600) },
		"other, no-op":   func() error { return os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("xy"), 0600) },
		"hidden temp":    func() error { return os.WriteFile(filepath.Join(dir, ".a.json.tmp"), []byte("{"), 0600) },
		"same, no-op":    func() error { return nil },
		"unrelated file": func() error { return os.WriteFile(filepath.Join(dir, "d.toml"), []byte(""), 0600) },
	} {
		before, _ := scanInputs(o, []string{imported, flow})
		if err := change(); err != nil {
			t.Fatal(err)
		}
		after, ok := scanInputs(o, []string{imported, flow})
		changed := !slices.Equal(before, after)
		want := !strings.Contains(what, "no-op") && what != "hidden temp" && what != "unrelated file"
		if !ok || changed != want {
			t.Errorf("%s: changed %v, want %v", what, changed, want)
		}
	}

	// A directory that cannot be read is not an empty directory.
	if _, ok := scanInputs(Options{Dirs: []string{filepath.Join(dir, "absent")}}, nil); ok {
		t.Fatal("an unreadable directory was scanned")
	}
	w := newWatcher(Options{Dirs: []string{filepath.Join(dir, "absent")}, WatchInterval: "1s"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for range 3 {
		w.tick()
	}
	if signalled(w) {
		t.Fatal("an unreadable directory signalled a change")
	}
}

func TestWatchOptions(t *testing.T) {
	none := func(string) string { return "" }
	config := filepath.Join(t.TempDir(), "service.json")
	if err := os.WriteFile(config, []byte(`{"dirs":["flows"],"watch":true,"watchInterval":"5s"}`), 0600); err != nil {
		t.Fatal(err)
	}
	// Defaults; the interval is only looked at when watching.
	if o := options(t, "--dir", "flows", "--watch-interval", "soon"); o.Watch || o.WatchInterval != "soon" {
		t.Fatalf("defaults: %+v", o)
	}
	if o := options(t, "--dir", "flows"); o.Watch || o.WatchInterval != "1s" {
		t.Fatalf("defaults: %+v", o)
	}
	// Precedence: flags, environment, configuration, defaults.
	for _, tc := range []struct {
		args     []string
		env      map[string]string
		watch    bool
		interval string
	}{
		{[]string{"--config", config}, nil, true, "5s"},
		{[]string{"--config", config}, map[string]string{"DIF_WATCH": "false", "DIF_WATCH_INTERVAL": "3s"}, false, "3s"},
		{[]string{"--config", config, "--watch", "--watch-interval=2s"}, map[string]string{"DIF_WATCH": "false", "DIF_WATCH_INTERVAL": "3s"}, true, "2s"},
		{[]string{"--config", config, "--watch=false"}, nil, false, "5s"},
		{[]string{"--dir", "flows"}, map[string]string{"DIF_WATCH": "1"}, true, "1s"},
	} {
		o, err := ParseOptions(tc.args, func(k string) string { return tc.env[k] }, false)
		if err != nil || o.Watch != tc.watch || o.WatchInterval != tc.interval {
			t.Errorf("%v %v: watch %v, interval %s, %v", tc.args, tc.env, o.Watch, o.WatchInterval, err)
		}
	}
	// --watch takes no value: it does not take the next argument as its own.
	for _, args := range [][]string{{"--watch", "--dir", "flows"}, {"--dir", "flows", "--watch"}, {"--watch=true", "--dir=flows"}, {"--watch", "--config", config}} {
		o, err := ParseOptions(args, none, false)
		if err != nil || !o.Watch || strings.Join(o.Dirs, ",") != "flows" {
			t.Errorf("%v: %+v, %v", args, o, err)
		}
	}
	for _, tc := range []struct {
		args []string
		env  map[string]string
		want string
	}{
		{[]string{"--watch", "--url", "https://example.com/flow.json"}, nil, "watch requires"},
		{[]string{"--watch", "--dir", "flows", "--watch-interval", "0s"}, nil, "watch-interval"},
		{[]string{"--watch", "--dir", "flows", "--watch-interval", "soon"}, nil, "watch-interval"},
		{[]string{"--dir", "flows"}, map[string]string{"DIF_WATCH": "maybe"}, "DIF_WATCH"},
		{[]string{"--dir", "flows", "--watch-interval"}, nil, "needs a value"},
	} {
		if _, err := ParseOptions(tc.args, func(k string) string { return tc.env[k] }, false); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v %v: %v, want %q", tc.args, tc.env, err, tc.want)
		}
	}
	// validate reads the same inputs but never watches.
	for _, args := range [][]string{{"--watch", "--dir", "flows"}, {"--dir", "flows", "--watch-interval", "1s"}} {
		if _, err := ParseOptions(args, none, true); err == nil || !strings.Contains(err.Error(), "unknown option --watch") {
			t.Errorf("validate %v: %v", args, err)
		}
	}
	if o, err := ParseOptions([]string{"--config", config}, func(k string) string { return map[string]string{"DIF_WATCH_INTERVAL": "bad"}[k] }, true); err != nil || !o.Watch {
		t.Errorf("validate with a watching configuration: %+v, %v", o, err)
	}
	if !strings.Contains(Usage, "--watch ") || !strings.Contains(Usage, "--watch-interval") {
		t.Error("usage does not list --watch")
	}
}
