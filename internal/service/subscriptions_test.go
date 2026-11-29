package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dif/api"
	"dif/message"
	stepdef "dif/steps/definition"
)

// subscriptionsExample copies testdata/reliable/subscriptions to a temporary
// directory and makes that the working directory: the flows of the example
// name files relative to it, as its README runs them from the repository.
func subscriptionsExample(t *testing.T) (out string) {
	t.Helper()
	source, err := filepath.Abs(filepath.Join("..", "..", "testdata", "reliable", "subscriptions"))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	target := filepath.Join(root, "testdata", "reliable", "subscriptions")
	if err := os.CopyFS(target, os.DirFS(source)); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	return filepath.Join(root, "data", "channels", "subscriptions-example-out")
}

// runExample runs a configuration of the example until every flow has
// processed what want says ("completed/failed" by flow id), lets check look
// at the running service, and stops it.
func runExample(t *testing.T, config string, want map[string]string, check func(s *Service)) {
	t.Helper()
	o, err := ParseOptions([]string{"--config", filepath.Join("testdata", "reliable", "subscriptions", config)}, func(string) string { return "" }, false)
	if err != nil {
		t.Fatal(err)
	}
	o.MonitorAddress = "" // the test asks the handler
	logs := &lockedBuffer{}
	s := New(o, logs)
	cancel, done := startService(t, s)
	deadline := time.Now().Add(20 * time.Second)
	for {
		_, _, _, flows := s.snapshot()
		got := map[string]string{}
		for _, f := range flows {
			got[f.ID] = strings.Join([]string{itoa(f.Completed), itoa(f.Failed)}, "/")
		}
		ok := len(got) == len(want)
		for id, w := range want {
			ok = ok && got[id] == w
		}
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: flows processed %v, want %v; logs:\n%s", config, got, want, logs.String())
		}
		select {
		case err := <-done:
			t.Fatalf("%s: the service stopped: %v; logs:\n%s", config, err, logs.String())
		case <-time.After(5 * time.Millisecond):
		}
	}
	if check != nil {
		check(s)
	}
	cancel()
	if err := finish(t, done); err != nil {
		t.Fatalf("%s: shutdown: %v; logs:\n%s", config, err, logs.String())
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func lines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

// TestSubscriptionsExampleBuildsAViewThatIsDeployedLater is the walkthrough
// of testdata/reliable/subscriptions/README.md. Run 1 has the orders, their
// audit trail and the alerts. Run 2 adds the view of the totals per
// customer: it covers the orders of both runs, although it did not exist
// during the first, and the orders flow is the same file in both. The audit
// trail has every order once, and a third run counts no order twice.
func TestSubscriptionsExampleBuildsAViewThatIsDeployedLater(t *testing.T) {
	out := subscriptionsExample(t)
	get := func(s *Service, path string) string {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Body.String()
	}

	// Run 1: four orders, of which the third is not charged.
	runExample(t, "service.json", map[string]string{"orders": "3/1", "audit": "4/0", "charge-alerts": "1/0"}, func(s *Service) {
		var status struct {
			Subscriptions *api.SubscriptionsStatus `json:"subscriptions"`
		}
		body := get(s, "/status")
		if err := json.Unmarshal([]byte(body), &status); err != nil || status.Subscriptions == nil {
			t.Fatalf("/status has no subscriptions: %v\n%s", err, body)
		}
		subs := status.Subscriptions
		if len(subs.Live) != 1 || subs.Live[0].Flow != "charge-alerts" || subs.Live[0].Node != "orders/charge" || subs.Live[0].Status != "failed" || subs.Live[0].Delivered != 1 || subs.DroppedTaps != 0 {
			t.Errorf("live subscriptions = %+v", subs)
		}
		if len(subs.Replay) != 1 || subs.Replay[0].Name != "audit" || subs.Replay[0].Node != "orders/enrich" || subs.Replay[0].Delivered != 4 || subs.Replay[0].Position == "" || subs.Gaps != 0 {
			t.Errorf("subscriptions with a position = %+v", subs.Replay)
		}
		metrics := get(s, "/metrics")
		for _, want := range []string{"dif_subscriptions{mode=\"live\"} 1\n", "dif_subscriptions{mode=\"replay\"} 1\n", "dif_subscription_dropped_taps_total 0\n", "dif_subscription_gaps_total 0\n", `dif_store_keys{store="dif.subscriptions"} 1`} {
			if !strings.Contains(metrics, want) {
				t.Errorf("/metrics lacks %q", want)
			}
		}
	})
	audit := filepath.Join(out, "audit.log")
	if got := strings.Join(lines(t, audit), ", "); got != "order-1 alice 30, order-2 bob 20, order-3 carol 990, order-4 alice 50" {
		t.Fatalf("audit trail after run 1: %s", got)
	}
	if _, err := os.Stat(filepath.Join(out, "total-alice.txt")); !os.IsNotExist(err) {
		t.Fatalf("there are totals before the view was deployed: %v", err)
	}

	// Run 2: the view is new. It reads the three orders that were charged in
	// run 1 from the history, and then the three of this run.
	runExample(t, "service-with-view.json", map[string]string{"orders": "3/1", "audit": "4/0", "charge-alerts": "1/0", "customer-totals": "6/0"}, nil)
	total := func(customer string) string {
		return strings.Join(lines(t, filepath.Join(out, "total-"+customer+".txt")), "|")
	}
	if a, b := total("alice"), total("bob"); a != "alice was charged 160 in total, up to order-8" || b != "bob was charged 40 in total, up to order-6" {
		t.Errorf("totals after run 2: %q, %q; want the orders of both runs", a, b)
	}
	if _, err := os.Stat(filepath.Join(out, "total-carol.txt")); !os.IsNotExist(err) {
		t.Errorf("carol, whose orders were refused, has a total: %v", err)
	}
	trail := lines(t, audit)
	seen := append([]string(nil), trail...)
	sort.Strings(seen)
	if len(trail) != 8 || strings.Join(trail[4:], ", ") != "order-5 alice 30, order-6 bob 20, order-7 carol 990, order-8 alice 50" || len(seen) != len(compact(seen)) {
		t.Errorf("audit trail after run 2: %v; want every order once", trail)
	}

	// Run 3: both continue where they were. Nothing is counted twice.
	runExample(t, "service-with-view.json", map[string]string{"orders": "3/1", "audit": "4/0", "charge-alerts": "1/0", "customer-totals": "3/0"}, nil)
	if a, b := total("alice"), total("bob"); a != "alice was charged 240 in total, up to order-12" || b != "bob was charged 60 in total, up to order-10" {
		t.Errorf("totals after run 3: %q, %q", a, b)
	}
	if trail := lines(t, audit); len(trail) != 12 {
		t.Errorf("audit trail after run 3 has %d lines, want 12", len(trail))
	}
}

func compact(sorted []string) []string {
	var out []string
	for i, s := range sorted {
		if i == 0 || s != sorted[i-1] {
			out = append(out, s)
		}
	}
	return out
}

// TestSubscriptionNeedsTheHistoryToStart: a service whose configuration
// keeps no history does not start a subscription that reads it.
func TestSubscriptionNeedsTheHistoryToStart(t *testing.T) {
	subscriptionsExample(t)
	o, err := ParseOptions([]string{"--config", filepath.Join("testdata", "reliable", "subscriptions", "service.json")}, func(string) string { return "" }, false)
	if err != nil {
		t.Fatal(err)
	}
	if !o.Configured {
		t.Error("the options do not say that they come from a configuration")
	}
	o.MonitorAddress = ""
	o.Channels.History = nil
	logs := &lockedBuffer{}
	_, done := startService(t, New(o, logs))
	err = finish(t, done)
	if err == nil || !strings.Contains(err.Error(), api.CodeSubscribeNoHistory) || !strings.Contains(err.Error(), "flow audit") || len(api.ErrorDiagnostics(err)) != 1 {
		t.Fatalf("start without a history: %v", err)
	}
}

// TestWatchKeepsALiveSubscription: a reload replaces every flow, and the live
// subscriptions of the new flows listen to the new flows; a subscriber that
// is added later listens from then on.
func TestWatchKeepsALiveSubscription(t *testing.T) {
	dir := t.TempDir()
	var produced, watched, late atomic.Int64
	source := register(t, stepdef.Source, tickSource{})
	producer := register(t, stepdef.Action, countAction{count: &produced})
	watcher := register(t, stepdef.Action, countAction{count: &watched})
	lateWatcher := register(t, stepdef.Action, countAction{count: &late})
	ticker := filepath.Join(dir, "a-ticker.json")
	publish(t, ticker, flowDoc(t, 1, "ticker", source, nil, []map[string]any{action(producer, nil)}))
	publish(t, filepath.Join(dir, "b-watch.json"), flowDoc(t, 1, "watch", "subscribe:ticker/action", nil, []map[string]any{action(watcher, nil)}))
	w := startWatching(t, nil, "--dir", dir)
	w.await("the subscriber gets what the first generation produces", func() bool { return watched.Load() > 0 })
	if status := w.status(); !strings.Contains(status, `"subscriptions":{"live":[{"flow":"watch","node":"ticker/action","status":"completed"`) {
		t.Errorf("/status: %s", status)
	}

	// A new version of the flow that is listened to.
	publish(t, ticker, flowDoc(t, 2, "ticker", source, nil, []map[string]any{action(producer, nil)}))
	w.awaitReload(2, reloadOK)
	before := watched.Load()
	w.await("the subscriber gets what the second generation produces", func() bool { return watched.Load() > before+5 })

	// A subscriber that is deployed later, to the source of the flow.
	publish(t, filepath.Join(dir, "c-late.json"), flowDoc(t, 1, "late", "subscribe:ticker/source", nil, []map[string]any{action(lateWatcher, nil)}))
	w.awaitReload(3, reloadOK)
	w.await("the late subscriber gets what the flow receives", func() bool { return late.Load() > 0 })
	before = watched.Load()
	w.await("the first subscriber still listens", func() bool { return watched.Load() > before })
	if flows := w.flows(); len(flows) != 3 {
		t.Errorf("%d flows, want 3", len(flows))
	}
	w.stop()
	if n := watched.Load(); n == 0 || n > produced.Load() {
		t.Errorf("the subscriber got %d of %d messages", n, produced.Load())
	}
}

// slowAction counts, after a pause the test sets.
type slowAction struct {
	count *atomic.Int64
	pause *atomic.Int64 // nanoseconds
}

func (a slowAction) Process(ctx context.Context, m message.Message) (message.Message, error) {
	time.Sleep(time.Duration(a.pause.Load()))
	a.count.Add(1)
	return m, nil
}

// TestServiceStopsWhileASubscriptionCatchesUp: a subscription with a
// position has the whole history as its backlog. A service that stops does
// not wait for it to read all of that, and live subscriptions get what the
// flows left before they stop; started again, the subscription with a
// position continues where it was, and delivers every message once.
func TestServiceStopsWhileASubscriptionCatchesUp(t *testing.T) {
	const orders = 120
	dir, data := t.TempDir(), t.TempDir()
	var viewed, lived, pause atomic.Int64
	pause.Store(int64(20 * time.Millisecond)) // the whole backlog would take 2.4s
	source := register(t, stepdef.Source, burstSource(orders))
	pass := register(t, stepdef.Action, countAction{count: new(atomic.Int64)})
	view := register(t, stepdef.Action, slowAction{&viewed, &pause})
	live := register(t, stepdef.Action, countAction{count: &lived})
	writeFlow(t, dir, "a.json", "producer", source, nil, []map[string]any{action(pass, nil)})
	writeFlow(t, dir, "b.json", "view", "subscribe:producer/action", map[string]any{"name": "catchup", "from": "beginning"}, []map[string]any{action(view, nil)})
	writeFlow(t, dir, "c.json", "live", "subscribe:producer/action", nil, []map[string]any{action(live, nil)})
	run := func() (*Service, context.CancelFunc, <-chan error) {
		o := options(t, "--dir", dir, "--shutdown-timeout=3s")
		o.Channels = &api.ChannelConfig{Directory: data, History: &api.HistoryConfig{}}
		s := New(o, io.Discard)
		cancel, done := startService(t, s)
		return s, cancel, done
	}
	produced := func(s *Service) bool {
		_, _, _, flows := s.snapshot()
		for _, f := range flows {
			if f.ID == "producer" {
				return f.Completed == orders
			}
		}
		return false
	}

	s, cancel, done := run()
	await(t, func() bool { return produced(s) && viewed.Load() >= 3 })
	started := time.Now()
	cancel()
	if err := finish(t, done); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	first := viewed.Load()
	if took := time.Since(started); took > 1500*time.Millisecond || first >= orders {
		t.Fatalf("the service stopped after %v, with %d of %d messages viewed: it waited for the backlog", took, first, orders)
	}
	if lived.Load() != orders {
		t.Errorf("the live subscription got %d of %d messages before the service stopped", lived.Load(), orders)
	}
	if a, q := s.work.Counts(); a != 0 || q != 0 {
		t.Fatalf("work leaked: %d %d", a, q)
	}

	// Started again: the rest of the first run, and the second run.
	pause.Store(0)
	s, cancel, done = run()
	for deadline := time.Now().Add(20 * time.Second); !(produced(s) && viewed.Load() >= 2*orders); {
		if time.Now().After(deadline) {
			t.Fatalf("the view got %d of %d messages; subscriptions: %+v", viewed.Load(), 2*orders, s.subscriptionsStatus())
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if n := viewed.Load(); n != 2*orders {
		t.Errorf("the view got %d messages, want %d: every one once", n, 2*orders)
	}
	cancel()
	if err := finish(t, done); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}
