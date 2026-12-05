package impl

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	flowdef "dif/flows/definition"
	"dif/internal/channels"
	"dif/message"
	stepdef "dif/steps/definition"
)

func TestParseSubscription(t *testing.T) {
	for _, tt := range []struct {
		uri  string
		opts map[string]any
		want Subscription
		bad  string // the option the error is about; "-" for the target
	}{
		{uri: "subscribe:orders/enrich", want: Subscription{"orders", "enrich", "completed", "latest", ""}},
		{uri: "subscribe:orders/block/inner", want: Subscription{"orders", "block/inner", "completed", "latest", ""}},
		{uri: "subscribe", opts: map[string]any{"flow": "a/b", "step": "c"}, want: Subscription{"a/b", "c", "completed", "latest", ""}},
		{uri: "subscribe:orders/charge", opts: map[string]any{"status": "failed", "from": "beginning", "name": "alerts.v1"},
			want: Subscription{"orders", "charge", "failed", "beginning", "alerts.v1"}},
		{uri: "subscribe:orders/in", opts: map[string]any{"status": "ANY"}, want: Subscription{"orders", "in", "any", "latest", ""}},
		{uri: "subscribe", bad: "-"},
		{uri: "subscribe:orders", bad: "path"},
		{uri: "subscribe:/enrich", bad: "path"},
		{uri: "subscribe:orders/", bad: "path"},
		{uri: "subscribe:orders/enrich", opts: map[string]any{"flow": "orders"}, bad: "path"},
		{uri: "subscribe:orders/enrich", opts: map[string]any{"step": "enrich"}, bad: "path"},
		{uri: "subscribe", opts: map[string]any{"flow": "orders"}, bad: "step"},
		{uri: "subscribe", opts: map[string]any{"step": "enrich"}, bad: "flow"},
		{uri: "subscribe:orders/enrich", opts: map[string]any{"name": "has space"}, bad: "name"},
		{uri: "subscribe:orders/enrich", opts: map[string]any{"name": ".hidden"}, bad: "name"},
		{uri: "subscribe:orders/enrich", opts: map[string]any{"name": strings.Repeat("n", 201)}, bad: "name"},
	} {
		p, err := newProcessor(t, stepdef.Source, tt.uri, tt.opts)
		var se *SubscriptionError
		switch {
		case tt.bad == "":
			if err != nil {
				t.Errorf("%s %v: %v", tt.uri, tt.opts, err)
			} else if got := p.(*subscribeSource).sub; got != tt.want {
				t.Errorf("%s %v = %+v, want %+v", tt.uri, tt.opts, got, tt.want)
			}
		case !errors.As(err, &se):
			t.Errorf("%s %v: err = %v, want a SubscriptionError", tt.uri, tt.opts, err)
		case se.Option != strings.TrimPrefix(tt.bad, "-"):
			t.Errorf("%s %v: the error is about option %q, want %q: %v", tt.uri, tt.opts, se.Option, tt.bad, err)
		}
	}
	wantInvalid(t, stepdef.Source, "subscribe:orders/enrich", map[string]any{"status": "sometimes"}, "status")
	wantInvalid(t, stepdef.Source, "subscribe:orders/enrich", map[string]any{"from": "yesterday"}, "from")

	// Modes: only a name or from: "beginning" needs a history.
	for sub, replay := range map[Subscription]bool{
		{From: "latest"}: false, {From: "latest", Name: "n"}: true, {From: "beginning"}: true, {From: "beginning", Name: "n"}: true,
	} {
		if sub.Replay() != replay {
			t.Errorf("%+v: replay = %v", sub, sub.Replay())
		}
	}

	// A flow cannot subscribe to itself; the source reports its step as a local channel.
	n := &flowdef.Node{ID: "in", Kind: stepdef.Source, URI: "subscribe:own/x"}
	if _, err := steps.ProcessorWithParams(n, stepdef.Params{ChannelRuntimeKey: testChannels(t), FlowRuntimeKey: &flowdef.Flow{ID: "own"}}); err == nil || !strings.Contains(err.Error(), "of its own") {
		t.Errorf("a flow that subscribes to itself: %v", err)
	}
	// A live subscription stops after the flows of its service, one with a
	// position with their sources.
	p := mustProcessor(t, stepdef.Source, "subscribe:orders/enrich", nil)
	if got := p.(stepdef.InternalSourceProcessor).LocalChannel(); got != "subscribe:orders/enrich" {
		t.Errorf("LocalChannel = %q", got)
	}
	p = mustProcessor(t, stepdef.Source, "subscribe:orders/enrich", map[string]any{"name": "n"})
	if got := p.(stepdef.InternalSourceProcessor).LocalChannel(); got != "" {
		t.Errorf("LocalChannel of a subscription with a position = %q, want none", got)
	}
}

// subscriber is a subscribe source that runs in a test, with the messages it
// emitted. Unless it is told to hold them, it completes each at once.
type subscriber struct {
	t      *testing.T
	got    chan delivery
	cancel context.CancelFunc
	done   chan error
	hold   atomic.Bool
}

type delivery struct {
	m        message.Message
	complete func(error) error
}

// subscribe starts the subscribe source uri of flow sub with channels ch and
// waits until it is ready, or has failed.
func startSubscriber(t *testing.T, ch *Channels, uri string, opts map[string]any, hold bool) *subscriber {
	t.Helper()
	n := &flowdef.Node{ID: "in", Kind: stepdef.Source, URI: uri, Options: opts}
	p, err := steps.ProcessorWithParams(n, stepdef.Params{ChannelRuntimeKey: ch, FlowRuntimeKey: &flowdef.Flow{ID: "sub"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &subscriber{t: t, got: make(chan delivery, 100), cancel: cancel, done: make(chan error, 1)}
	s.hold.Store(hold)
	ready := make(chan struct{})
	var once sync.Once
	go func() {
		err := p.(stepdef.CompletionSourceProcessor).RunDelivery(ctx, func(m message.Message, _ func(message.Message, error), complete func(error) error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if complete != nil && !s.hold.Load() {
				complete(nil)
			}
			s.got <- delivery{m, complete}
			return nil
		}, func() { once.Do(func() { close(ready) }) })
		s.done <- err
		once.Do(func() { close(ready) })
	}()
	<-ready
	t.Cleanup(func() { cancel() })
	return s
}

func (s *subscriber) next() delivery {
	s.t.Helper()
	select {
	case d := <-s.got:
		return d
	case err := <-s.done:
		s.t.Fatalf("the subscription stopped: %v", err)
	case <-time.After(5 * time.Second):
		s.t.Fatal("no message within 5s")
	}
	return delivery{}
}

func (s *subscriber) none() {
	s.t.Helper()
	select {
	case d := <-s.got:
		s.t.Fatalf("an unexpected message: %v", d.m)
	case <-time.After(50 * time.Millisecond):
	}
}

func (s *subscriber) stop() error {
	s.t.Helper()
	s.cancel()
	select {
	case err := <-s.done:
		s.done <- err
		return err
	case <-time.After(5 * time.Second):
		s.t.Fatal("the subscription did not stop within 5s")
		return nil
	}
}

func memChannels(t *testing.T, dir string) *Channels {
	t.Helper()
	ch, err := NewChannels(channels.Config{Directory: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ch.Close() })
	return ch
}

var (
	ordersFlow = &flowdef.Flow{ID: "orders"}
	enrichNode = &flowdef.Node{ID: "enrich", Kind: stepdef.Action}
)

func TestLiveSubscription(t *testing.T) {
	ch := memChannels(t, "")
	taps := ch.Taps()
	if taps.Wants("orders", "enrich") {
		t.Fatal("somebody listens before anybody subscribed")
	}
	a := startSubscriber(t, ch, "subscribe:orders/enrich", nil, false)
	b := startSubscriber(t, ch, "subscribe", map[string]any{"flow": "orders", "step": "enrich", "status": "any"}, false)
	f := startSubscriber(t, ch, "subscribe:orders/enrich", map[string]any{"status": "failed"}, false)
	if !taps.Wants("orders", "enrich") || taps.Wants("orders", "charge") || taps.Wants("other", "enrich") {
		t.Fatal("Wants does not follow the subscriptions")
	}

	order := message.New("order 1")
	order["customerId"] = "c1"
	order[message.State] = "1.2a.0"
	order[message.ExchangePattern] = message.InOnly
	order.SetVar("secret", "of the flow")
	before := order.Copy()
	at := time.Now()
	taps.Emit(ordersFlow, enrichNode, "completed", -1, order, nil, at)
	for name, s := range map[string]*subscriber{"completed": a, "any": b} {
		m := s.next().m
		if m[message.Body] != "order 1" || m["customerId"] != "c1" || m[message.State] != "1.2a.0" {
			t.Errorf("%s: message = %v, want the body, the headers and the state as they left the step", name, m)
		}
		if m[message.MessageID] == order[message.MessageID] || m[message.CausationID] != order[message.MessageID] ||
			m[message.CorrelationID] != order[message.CorrelationID] || m[message.TraceID] != order[message.TraceID] {
			t.Errorf("%s: identity = %v, want a child of the message that left the step", name, m)
		}
		if _, has := m.Var("secret"); has || m[message.ExchangePattern] != nil {
			t.Errorf("%s: the message carries what belongs to the other flow: %v", name, m)
		}
		if m[SubscriptionFlow] != "orders" || m[SubscriptionStep] != "enrich" || m[SubscriptionStatus] != "completed" ||
			m[SubscriptionTime] != at.Format(time.RFC3339Nano) || m[SubscriptionLink] != nil || m[SubscriptionState] != nil || m[SubscriptionName] != nil {
			t.Errorf("%s: subscription headers = %v", name, m)
		}
	}
	if fmt.Sprint(order) != fmt.Sprint(before) {
		t.Errorf("the flow's own message was changed:\n%v\n%v", order, before)
	}
	f.none()

	// A failure, with its error; a routed message, with its link.
	boom := fmt.Errorf("charge: %w", errors.New(strings.Repeat("x", 600)))
	taps.Emit(ordersFlow, enrichNode, "failed", -1, order, boom, at)
	for name, s := range map[string]*subscriber{"failed": f, "any": b} {
		m := s.next().m
		if m[SubscriptionStatus] != "failed" || m[message.ErrorStep] != "enrich" || m[message.ErrorClass] != "*errors.errorString" ||
			len([]rune(m[message.ErrorMessage].(string))) != 500 {
			t.Errorf("%s: a failure = %v", name, m)
		}
	}
	a.none()
	taps.Emit(ordersFlow, enrichNode, "routed", 1, order, nil, at)
	if m := a.next().m; m[SubscriptionLink] != 1 || m[SubscriptionStatus] != "completed" {
		t.Errorf("a routed message = %v", m)
	}
	b.next()

	// Monitoring.
	st := ch.SubscriptionsStatus()
	if len(st.Live) != 3 || st.Live[0].Node != "orders/enrich" || st.Live[0].Flow != "sub" || st.DroppedTaps != 0 {
		t.Errorf("status = %+v", st)
	}
	var delivered int64
	for _, l := range st.Live {
		delivered += l.Delivered
	}
	if delivered != 6 {
		t.Errorf("delivered = %d, want 6: %+v", delivered, st.Live)
	}

	// Stopped: nothing is delivered, and nobody is asked for.
	for _, s := range []*subscriber{a, b, f} {
		if err := s.stop(); err != nil {
			t.Error(err)
		}
	}
	if taps.Wants("orders", "enrich") || len(ch.SubscriptionsStatus().Live) != 0 {
		t.Error("a stopped subscription still listens")
	}
	taps.Emit(ordersFlow, enrichNode, "completed", -1, order, nil, at)
	a.none()
}

// TestLiveSubscriptionDropsWhenFull: a subscriber that does not keep up
// loses messages, which are counted; the flow it listens to never waits.
func TestLiveSubscriptionDropsWhenFull(t *testing.T) {
	old := liveCapacity
	liveCapacity = 2
	t.Cleanup(func() { liveCapacity = old })
	var logs lockedBuffer // the runtime's logger, not the standard one
	ch, err := NewChannels(channels.Config{Logger: textLog(&logs)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ch.Close() })
	taps := ch.Taps()

	// A subscription whose flow takes nothing: its source is not running yet.
	slow := taps.subscribe(context.Background(), Subscription{Flow: "orders", Step: "enrich", Status: "completed"}, "slow", liveCapacity)
	fast := startSubscriber(t, ch, "subscribe:orders/enrich", nil, false)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 5; i++ {
			taps.Emit(ordersFlow, enrichNode, "completed", -1, message.New(i), nil, time.Now())
			fast.next() // the other subscriber gets every one
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the flow waited for a full subscription")
	}
	st := ch.SubscriptionsStatus()
	if taps.Dropped() != 3 || st.DroppedTaps != 3 || len(slow.items) != 2 || slow.count.dropped.Load() != 3 {
		t.Errorf("dropped %d (status %+v), %d waiting: want 3 dropped and 2 waiting", taps.Dropped(), st, len(slow.items))
	}
	if n := strings.Count(logs.String(), `level=WARN msg="live subscription full, messages are dropped; the count is droppedTaps in /status" flow=`); n != 1 {
		t.Errorf("the first drop was logged %d times, want once: %q", n, logs.String())
	}
	taps.unsubscribe(slow)
	if len(slow.items) != 0 {
		t.Error("a stopped subscription holds messages")
	}
	if !slow.offer(message.New("late")) || len(slow.items) != 0 {
		t.Error("a stopped subscription took a message")
	}
}

// fakeLog is a NodeLog in memory. A cursor is the index of a record.
type fakeLog struct {
	mu          sync.Mutex
	recs        []stepdef.NodeRecord
	oldest      int
	changed     chan struct{}
	scans       []string // the cursors scans started at
	notRecorded map[string]bool
}

func newFakeLog() *fakeLog { return &fakeLog{changed: make(chan struct{})} }

// add appends a record of flow/step: a message with body, in state s<index>.
func (l *fakeLog) add(flow, step, status, body string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	m := message.New(body)
	state := fmt.Sprintf("s%d", len(l.recs))
	m[message.State] = state
	rec := stepdef.NodeRecord{State: state, Flow: flow, Step: step, Status: status, Link: -1, Time: time.Now(), Message: m}
	if status == stepdef.NodeFailed {
		rec.Error, rec.ErrorClass = "boom", "*errors.errorString"
	}
	l.recs = append(l.recs, rec)
	close(l.changed)
	l.changed = make(chan struct{})
}

func (l *fakeLog) Bounds() (string, string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strconv.Itoa(l.oldest), strconv.Itoa(len(l.recs)), nil
}

func (l *fakeLog) Scan(ctx context.Context, flow, step, status, from string, fn func(stepdef.NodeRecord, string) bool) (string, error) {
	l.mu.Lock()
	l.scans = append(l.scans, from)
	i := l.oldest
	if from != "" {
		i, _ = strconv.Atoi(from)
	}
	if i < l.oldest {
		l.mu.Unlock()
		return from, stepdef.ErrCursorExpired
	}
	recs := append([]stepdef.NodeRecord(nil), l.recs...)
	l.mu.Unlock()
	for ; i < len(recs); i++ {
		r := recs[i]
		if r.Flow != flow || r.Step != step || (status != stepdef.NodeAny && status != r.Status) {
			continue
		}
		if !fn(r, strconv.Itoa(i+1)) {
			return strconv.Itoa(i + 1), nil
		}
	}
	return strconv.Itoa(i), nil
}

func (l *fakeLog) Changed() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.changed
}

func (l *fakeLog) Recorded(flow string) (bool, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.notRecorded[flow], true
}

func fastReplay(t *testing.T) {
	t.Helper()
	save, grace, retry := replaySaveInterval, replayStopGrace, replayRetry
	replaySaveInterval, replayStopGrace, replayRetry = 20*time.Millisecond, 200*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { replaySaveInterval, replayStopGrace, replayRetry = save, grace, retry })
}

func bodies(s *subscriber, n int) string {
	var out []string
	for i := 0; i < n; i++ {
		out = append(out, fmt.Sprint(s.next().m[message.Body]))
	}
	return strings.Join(out, " ")
}

func TestReplaySubscriptionOrderAndResume(t *testing.T) {
	fastReplay(t)
	dir := t.TempDir()
	ch := memChannels(t, dir)
	log := newFakeLog()
	ch.SetNodeLog(log)
	log.add("orders", "enrich", "completed", "a")
	log.add("orders", "charge", "completed", "x")
	log.add("orders", "enrich", "failed", "f")
	log.add("orders", "enrich", "completed", "b")
	log.add("other", "enrich", "completed", "y")

	// From the beginning, one at a time: the second waits for the first.
	opts := map[string]any{"name": "view", "from": "beginning"}
	s := startSubscriber(t, ch, "subscribe:orders/enrich", opts, true)
	first := s.next()
	s.none()
	if st := ch.SubscriptionsStatus().Replay; len(st) != 1 || st[0].Name != "view" || st[0].Delivered != 0 || st[0].CaughtUp {
		t.Errorf("status while the first message is in its flow = %+v", st)
	}
	m := first.m
	if m[message.Body] != "a" || m[SubscriptionName] != "view" || m[SubscriptionState] != "s0" || m[message.State] != "s0" ||
		m[SubscriptionFlow] != "orders" || m[SubscriptionStep] != "enrich" || m[SubscriptionStatus] != "completed" || m[SubscriptionGap] != nil {
		t.Errorf("first message = %v", m)
	}
	if m[message.MessageID] != ReplayMessageID("view", "s0") || len(m[message.MessageID].(string)) != 32 || m[message.CausationID] == nil || m[message.CausationID] == m[message.MessageID] {
		t.Errorf("identity of the first message = %v", m)
	}
	first.complete(errors.New("the flow failed it")) // a failure of the flow does not hold up the next
	second := s.next()
	if second.m[message.Body] != "b" {
		t.Errorf("second message = %v, want b: failures are not asked for, other steps and flows do not match", second.m[message.Body])
	}
	second.complete(nil)
	s.hold.Store(false)
	log.add("orders", "enrich", "completed", "c")
	if got := bodies(s, 1); got != "c" {
		t.Errorf("after the log grew: %s", got)
	}
	// Caught up: the position is saved, past the records that do not match.
	log.add("orders", "charge", "completed", "z")
	eventually(t, "the subscription is caught up", func() bool {
		st := ch.SubscriptionsStatus().Replay
		return len(st) == 1 && st[0].CaughtUp && st[0].Position == "7" && st[0].Delivered == 3
	})
	if err := s.stop(); err != nil {
		t.Fatal(err)
	}
	if len(ch.SubscriptionsStatus().Replay) != 0 {
		t.Error("a stopped subscription is still listed")
	}

	// A restart continues from the saved position: no duplicates, and what
	// did not match is not read again.
	ch.Close()
	ch = memChannels(t, dir)
	ch.SetNodeLog(log)
	log.add("orders", "enrich", "completed", "d")
	log.mu.Lock()
	log.scans = nil
	log.mu.Unlock()
	s = startSubscriber(t, ch, "subscribe:orders/enrich", opts, false)
	if got := s.next().m; got[message.Body] != "d" || got[message.MessageID] != ReplayMessageID("view", "s7") {
		t.Errorf("after the restart: %v", got)
	}
	s.none()
	log.mu.Lock()
	if log.scans[0] != "7" {
		t.Errorf("the first scan after the restart started at %s, want 7", log.scans[0])
	}
	log.mu.Unlock()

	// The same name cannot run twice, and is the position of one stream.
	dup := startSubscriber(t, ch, "subscribe:orders/enrich", map[string]any{"name": "view"}, false)
	if err := dup.stop(); err == nil || !strings.Contains(err.Error(), `"view" already runs in flow sub`) {
		t.Errorf("a second subscription with the same name: %v", err)
	}
	s.stop()
	other := startSubscriber(t, ch, "subscribe:orders/charge", map[string]any{"name": "view"}, false)
	if err := other.stop(); err == nil || !strings.Contains(err.Error(), "orders/enrich") || !strings.Contains(err.Error(), "orders/charge") {
		t.Errorf("the name of another stream: %v", err)
	}
	// After the refusals the name is free again.
	again := startSubscriber(t, ch, "subscribe:orders/enrich", map[string]any{"name": "view"}, false)
	again.none()
	if err := again.stop(); err != nil {
		t.Error(err)
	}
}

func TestReplaySubscriptionStartPositions(t *testing.T) {
	fastReplay(t)
	dir := t.TempDir()
	ch := memChannels(t, dir)
	log := newFakeLog()
	ch.SetNodeLog(log)
	log.add("orders", "enrich", "completed", "a")
	log.add("orders", "enrich", "failed", "f")

	// A name and from: latest: only what comes after its first start...
	latest := startSubscriber(t, ch, "subscribe:orders/enrich", map[string]any{"name": "tail", "status": "any"}, false)
	latest.none()
	log.add("orders", "enrich", "completed", "b")
	if got := bodies(latest, 1); got != "b" {
		t.Errorf("named, from latest: %s", got)
	}
	latest.stop()
	// ...and after a restart what it missed while it was stopped.
	log.add("orders", "enrich", "failed", "g")
	latest = startSubscriber(t, ch, "subscribe:orders/enrich", map[string]any{"name": "tail", "status": "any"}, false)
	if m := latest.next().m; m[message.Body] != "g" || m[SubscriptionStatus] != "failed" || m[message.ErrorMessage] != "boom" || m[message.ErrorStep] != "enrich" {
		t.Errorf("named, after a restart: %v", m)
	}
	latest.stop()

	// Without a name, from the beginning: everything, at every start.
	for i := 0; i < 2; i++ {
		all := startSubscriber(t, ch, "subscribe:orders/enrich", map[string]any{"from": "beginning"}, false)
		first := all.next().m
		if got := fmt.Sprint(first[message.Body]) + " " + bodies(all, 1); got != "a b" {
			t.Errorf("start %d without a name: %s", i+1, got)
		}
		if first[message.MessageID] != ReplayMessageID("sub/in", "s0") || first[SubscriptionName] != nil {
			t.Errorf("start %d: identity %v", i+1, first)
		}
		all.stop()
	}

	// Failures only.
	failed := startSubscriber(t, ch, "subscribe:orders/enrich", map[string]any{"from": "beginning", "status": "failed"}, false)
	if got := bodies(failed, 2); got != "f g" {
		t.Errorf("failures: %s", got)
	}
	failed.stop()
}

func TestReplaySubscriptionGap(t *testing.T) {
	fastReplay(t)
	logs := captureLog(t)
	dir := t.TempDir()
	ch := memChannels(t, dir)
	log := newFakeLog()
	ch.SetNodeLog(log)
	for _, b := range []string{"a", "b", "c", "d"} {
		log.add("orders", "enrich", "completed", b)
	}
	opts := map[string]any{"name": "slow", "from": "beginning"}
	s := startSubscriber(t, ch, "subscribe:orders/enrich", opts, false)
	if got := bodies(s, 4); got != "a b c d" {
		t.Fatal(got)
	}
	s.stop()

	// While it is stopped the history drops what it has not read, and can
	// no longer put one message together.
	for _, b := range []string{"e", "f", "g", "h"} {
		log.add("orders", "enrich", "completed", b)
	}
	log.mu.Lock()
	log.oldest = 6 // e and f are gone
	log.recs[6].Message = nil
	log.mu.Unlock()
	s = startSubscriber(t, ch, "subscribe:orders/enrich", opts, false)
	m := s.next().m
	if m[message.Body] != "h" || m[SubscriptionGap] != "true" {
		t.Errorf("after the gap: %v, want h marked with the gap", m)
	}
	log.add("orders", "enrich", "completed", "i")
	if m := s.next().m; m[message.Body] != "i" || m[SubscriptionGap] != nil {
		t.Errorf("the message after that: %v, want no gap", m)
	}
	st := ch.SubscriptionsStatus()
	if st.Gaps != 1 || len(st.Replay) != 1 || st.Replay[0].Gaps != 1 || st.Replay[0].Skipped != 1 {
		t.Errorf("status = %+v", st)
	}
	if err := s.stop(); err != nil {
		t.Errorf("a gap stopped the source: %v", err)
	}
	if !strings.Contains(logs.String(), "WARN subscription position older than the retained history") {
		t.Errorf("the gap was not logged: %q", logs.String())
	}
}

func TestReplaySubscriptionNeedsAHistory(t *testing.T) {
	fastReplay(t)
	ch := memChannels(t, t.TempDir())
	for _, opts := range []map[string]any{{"name": "n"}, {"from": "beginning"}} {
		s := startSubscriber(t, ch, "subscribe:orders/enrich", opts, false)
		if err := s.stop(); err == nil || !strings.Contains(err.Error(), "channels.history") {
			t.Errorf("%v without a history: %v", opts, err)
		}
	}
	if ch.Taps().Wants("orders", "enrich") {
		t.Error("a subscription that needs the history became a live one")
	}
	log := newFakeLog()
	log.notRecorded = map[string]bool{"orders": true}
	ch.SetNodeLog(log)
	s := startSubscriber(t, ch, "subscribe:orders/enrich", map[string]any{"name": "n"}, false)
	if err := s.stop(); err == nil || !strings.Contains(err.Error(), "not recorded") {
		t.Errorf("a flow that is not recorded: %v", err)
	}
	// A live subscription needs none of it.
	live := startSubscriber(t, memChannels(t, ""), "subscribe:orders/enrich", nil, false)
	if err := live.stop(); err != nil {
		t.Error(err)
	}
}

// TestReplaySubscriptionStops: a stop is prompt while the subscription waits
// for the history and while a message is in its flow; a message the flow did
// not finish comes again, under the same Message-Id.
func TestReplaySubscriptionStops(t *testing.T) {
	fastReplay(t)
	dir := t.TempDir()
	ch := memChannels(t, dir)
	log := newFakeLog()
	ch.SetNodeLog(log)
	opts := map[string]any{"name": "n", "from": "beginning"}

	idle := startSubscriber(t, ch, "subscribe:orders/enrich", opts, false)
	started := time.Now()
	if err := idle.stop(); err != nil || time.Since(started) > time.Second {
		t.Errorf("stop while waiting took %v: %v", time.Since(started), err)
	}

	log.add("orders", "enrich", "completed", "a")
	log.add("orders", "enrich", "completed", "b")
	held := startSubscriber(t, ch, "subscribe:orders/enrich", opts, true)
	first := held.next()
	started = time.Now()
	if err := held.stop(); err != nil || time.Since(started) > 2*time.Second {
		t.Errorf("stop while a message is in the flow took %v: %v", time.Since(started), err)
	}

	// The flow never finished a: it comes again, the same message.
	again := startSubscriber(t, ch, "subscribe:orders/enrich", opts, true)
	second := again.next()
	if second.m[message.Body] != "a" || second.m[message.MessageID] != first.m[message.MessageID] {
		t.Errorf("after the stop: %v, want a again under Message-Id %v", second.m, first.m[message.MessageID])
	}
	// A flow that finishes its message while the subscription stops: the
	// position is past it.
	go func() {
		time.Sleep(20 * time.Millisecond)
		second.complete(nil)
	}()
	again.cancel()
	if err := <-again.done; err != nil {
		t.Fatal(err)
	}
	// A message that fails while the flow stops may have been cut off by a
	// forced stop: it comes again.
	cut := startSubscriber(t, ch, "subscribe:orders/enrich", opts, true)
	third := cut.next()
	if third.m[message.Body] != "b" {
		t.Fatalf("after a stop that waited for its message: %v, want b", third.m[message.Body])
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		third.complete(errors.New("aborted by forced stop"))
	}()
	cut.cancel()
	if err := <-cut.done; err != nil {
		t.Fatal(err)
	}
	last := startSubscriber(t, ch, "subscribe:orders/enrich", opts, false)
	if got := bodies(last, 1); got != "b" {
		t.Errorf("after a message that was cut off: %s, want b again", got)
	}
	last.none()
}

// BenchmarkTapWantsNobody is what every step of every flow pays while no
// live subscription runs: one atomic load.
func BenchmarkTapWantsNobody(b *testing.B) {
	var taps Taps
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if taps.Wants("orders", "enrich") {
			b.Fatal("somebody listens")
		}
	}
}

// BenchmarkTapWantsAnotherStep is the same question while a subscription to
// another step of the flow runs.
func BenchmarkTapWantsAnotherStep(b *testing.B) {
	var taps Taps
	taps.subscribe(context.Background(), Subscription{Flow: "orders", Step: "charge", Status: "completed"}, "sub", 1)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if taps.Wants("orders", "enrich") {
			b.Fatal("somebody listens")
		}
	}
}

// BenchmarkTapEmit is what a step pays per live subscriber: the message the
// subscriber gets, and its place in the buffer.
func BenchmarkTapEmit(b *testing.B) {
	var taps Taps
	sub := taps.subscribe(context.Background(), Subscription{Flow: "orders", Step: "enrich", Status: "completed"}, "sub", 16)
	m := message.New("payload")
	m["a"], m["b"] = "1", "2"
	at := time.Now()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		taps.Emit(ordersFlow, enrichNode, "completed", -1, m, nil, at)
		(<-sub.items).release()
	}
}
