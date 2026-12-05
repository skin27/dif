package impl

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	flowdef "dif/flows/definition"
	"dif/internal/channels"
	"dif/message"
	stepdef "dif/steps/definition"
)

// liveCapacity is how many messages a live subscription holds for its flow,
// as a topic subscription; a variable so that a test can fill one.
var liveCapacity = channels.DefaultCapacity

// Taps are the live subscriptions of a set of channels, by the step they
// listen to. It is the tap of every flow loaded with those channels (it is
// an engine.Tap): a flow asks it at every step whether anybody listens there,
// which costs one atomic load while nobody listens anywhere.
//
// A message is offered to a subscription without waiting: when its buffer is
// full the message is dropped for that subscription, and counted. The flow
// that is listened to never waits and never fails because of a subscriber.
type Taps struct {
	index atomic.Pointer[tapIndex] // nil: no live subscription or listener at all

	mu        sync.Mutex
	subs      []*liveSubscription
	listeners []*liveListener
	dropped   atomic.Int64
	logged    sync.Once
	logger    *slog.Logger // nil: slog.Default()
}

type tapBucket struct {
	subs      []*liveSubscription
	listeners []*liveListener
}

// tapIndex holds the live subscriptions and listeners by flow and step. It is
// never changed: subscribing and unsubscribing make a new one.
type tapIndex map[string]map[string]*tapBucket

type liveListener struct {
	flow, step, status string
	fn                 func(stepdef.NodeRecord)
}

// liveSubscription is a live subscription that runs: a buffer the tap fills
// and the source empties.
type liveSubscription struct {
	sub   Subscription
	flow  string        // the flow of the subscriber
	items chan liveItem // the buffer
	track func() func() // counts a buffered message as work of the subscriber's service
	mu    sync.Mutex    // offer against close: nothing is buffered after the source stopped
	done  bool          // the source stopped
	count struct{ delivered, dropped atomic.Int64 }
}

type liveItem struct {
	m       message.Message
	release func()
}

// Wants reports whether a live subscription or listener listens to step of flow.
func (t *Taps) Wants(flow, step string) bool {
	ix := t.index.Load()
	if ix == nil {
		return false
	}
	b := (*ix)[flow][step]
	return b != nil && (len(b.subs) > 0 || len(b.listeners) > 0)
}

// Emit offers m, as it left step n of f with status (or failed there with
// err), to the live subscriptions and listeners of that step: each gets a
// message of its own. status is that of the engine's transition; failed is a
// failure, and every other one a message that left the step.
func (t *Taps) Emit(f *flowdef.Flow, n *flowdef.Node, status string, link int, m message.Message, err error, at time.Time) {
	ix := t.index.Load()
	if ix == nil {
		return
	}
	b := (*ix)[f.ID][n.ID]
	if b == nil {
		return
	}
	rec := stepdef.NodeRecord{Flow: f.ID, Step: n.ID, Status: stepdef.NodeCompleted, Link: link, Time: at, Message: m}
	if status == stepdef.NodeFailed {
		rec.Status = stepdef.NodeFailed
		if err != nil {
			rec.Error, rec.ErrorClass = shortError(err), errorClassOf(err)
		}
	}
	for _, s := range b.subs {
		if s.sub.Status != stepdef.NodeAny && s.sub.Status != rec.Status {
			continue
		}
		if !s.offer(subscriptionMessage(rec, "", "", false, false)) {
			t.dropped.Add(1)
			t.logged.Do(func() {
				logger := t.logger
				if logger == nil {
					logger = slog.Default()
				}
				logger.Warn("live subscription full, messages are dropped; the count is droppedTaps in /status",
					stepdef.LogFlow, s.flow, "subscribed_to", s.sub.Node(), "capacity", cap(s.items))
			})
		}
	}
	for _, l := range b.listeners {
		if l.status != stepdef.NodeAny && l.status != rec.Status {
			continue
		}
		cp := rec
		if m != nil {
			cp.Message = maps.Clone(m)
		}
		l.fn(cp)
	}
}

// Listen registers an in-process callback (such as a live materialized view)
// for messages matching flow, step and status, returning an unsubscribe func.
func (t *Taps) Listen(flow, step, status string, fn func(stepdef.NodeRecord)) func() {
	if status == "" {
		status = stepdef.NodeCompleted
	}
	l := &liveListener{flow: flow, step: step, status: status, fn: fn}
	t.mu.Lock()
	t.listeners = append(t.listeners, l)
	t.reindex()
	t.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			t.listeners = slices.DeleteFunc(t.listeners, func(x *liveListener) bool { return x == l })
			t.reindex()
			t.mu.Unlock()
		})
	}
}

// offer buffers m for the subscription; false when the buffer is full. A
// subscription that stopped takes nothing, and that is no drop.
func (s *liveSubscription) offer(m message.Message) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return true
	}
	release := s.track()
	select {
	case s.items <- liveItem{m, release}:
		return true
	default:
		release()
		s.count.dropped.Add(1)
		return false
	}
}

// subscribe registers a live subscription of the flow flow; ctx is that of
// its source, whose service counts what is buffered as work it still has.
func (t *Taps) subscribe(ctx context.Context, sub Subscription, flow string, capacity int) *liveSubscription {
	s := &liveSubscription{sub: sub, flow: flow, items: make(chan liveItem, capacity),
		track: func() func() { return stepdef.TrackWork(ctx, true) }}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.subs = append(t.subs, s)
	t.reindex()
	return s
}

// unsubscribe takes s away and discards what it still holds.
func (t *Taps) unsubscribe(s *liveSubscription) {
	t.mu.Lock()
	t.subs = slices.DeleteFunc(t.subs, func(x *liveSubscription) bool { return x == s })
	t.reindex()
	t.mu.Unlock()
	s.mu.Lock()
	s.done = true
	s.mu.Unlock()
	for {
		select {
		case it := <-s.items:
			it.release()
		default:
			return
		}
	}
}

// reindex publishes the index of t.subs and t.listeners; t.mu must be held.
func (t *Taps) reindex() {
	if len(t.subs) == 0 && len(t.listeners) == 0 {
		t.index.Store(nil)
		return
	}
	ix := tapIndex{}
	bucket := func(flow, step string) *tapBucket {
		steps := ix[flow]
		if steps == nil {
			steps = map[string]*tapBucket{}
			ix[flow] = steps
		}
		b := steps[step]
		if b == nil {
			b = &tapBucket{}
			steps[step] = b
		}
		return b
	}
	for _, s := range t.subs {
		b := bucket(s.sub.Flow, s.sub.Step)
		b.subs = append(b.subs, s)
	}
	for _, l := range t.listeners {
		b := bucket(l.flow, l.step)
		b.listeners = append(b.listeners, l)
	}
	t.index.Store(&ix)
}

// Dropped returns how many messages were not delivered to a live
// subscription because its buffer was full.
func (t *Taps) Dropped() int64 { return t.dropped.Load() }

// runLive delivers what the tap offers until ctx is done.
func (s *subscribeSource) runLive(ctx context.Context, emit stepdef.EmitDelivery, ready func()) error {
	taps := s.channels.Taps()
	sub := taps.subscribe(ctx, s.sub, s.flow, liveCapacity)
	defer taps.unsubscribe(sub)
	ready()
	for {
		select {
		case <-ctx.Done():
			return nil
		case it := <-sub.items:
			err := emit(it.m, nil, nil)
			it.release()
			if err != nil {
				return nil // stopping discards what the subscription still holds
			}
			sub.count.delivered.Add(1)
		}
	}
}
