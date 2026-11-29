package impl

import (
	"context"
	"log"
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
	index atomic.Pointer[tapIndex] // nil: no live subscription at all

	mu      sync.Mutex
	subs    []*liveSubscription
	dropped atomic.Int64
	logged  sync.Once
}

// tapIndex holds the live subscriptions by flow and step. It is never
// changed: subscribing and unsubscribing make a new one.
type tapIndex map[string]map[string][]*liveSubscription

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

// Wants reports whether a live subscription listens to step of flow.
func (t *Taps) Wants(flow, step string) bool {
	ix := t.index.Load()
	return ix != nil && len((*ix)[flow][step]) > 0
}

// Emit offers m, as it left step n of f with status (or failed there with
// err), to the live subscriptions of that step: each gets a message of its
// own. status is that of the engine's transition; failed is a failure, and
// every other one a message that left the step.
func (t *Taps) Emit(f *flowdef.Flow, n *flowdef.Node, status string, link int, m message.Message, err error, at time.Time) {
	ix := t.index.Load()
	if ix == nil {
		return
	}
	rec := stepdef.NodeRecord{Flow: f.ID, Step: n.ID, Status: stepdef.NodeCompleted, Link: link, Time: at, Message: m}
	if status == stepdef.NodeFailed {
		rec.Status = stepdef.NodeFailed
		if err != nil {
			rec.Error, rec.ErrorClass = shortError(err), errorClassOf(err)
		}
	}
	for _, s := range (*ix)[f.ID][n.ID] {
		if s.sub.Status != stepdef.NodeAny && s.sub.Status != rec.Status {
			continue
		}
		if !s.offer(subscriptionMessage(rec, "", "", false, false)) {
			t.dropped.Add(1)
			t.logged.Do(func() {
				log.Printf("subscriptions: a live subscription of flow %s to %s is full (%d messages): messages are dropped for it; the count is droppedTaps in /status", s.flow, s.sub.Node(), cap(s.items))
			})
		}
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

// reindex publishes the index of t.subs; t.mu must be held.
func (t *Taps) reindex() {
	if len(t.subs) == 0 {
		t.index.Store(nil)
		return
	}
	ix := tapIndex{}
	for _, s := range t.subs {
		steps := ix[s.sub.Flow]
		if steps == nil {
			steps = map[string][]*liveSubscription{}
			ix[s.sub.Flow] = steps
		}
		steps[s.sub.Step] = append(steps[s.sub.Step], s)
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
