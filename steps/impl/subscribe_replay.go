package impl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"dif/internal/channels"
	stepdef "dif/steps/definition"
)

// Tunables of a subscription in replay mode; variables so that tests need
// not wait for them.
var (
	// replaySaveInterval is how often, at most, a named subscription writes
	// its position while it delivers: each write is synced to the journal.
	replaySaveInterval = time.Second
	// replayStopGrace is how long a subscription that is stopping waits for
	// the message its flow has taken, so that its position is past it.
	replayStopGrace = 5 * time.Second
	// replayRetry is how long a subscription waits after it could not read
	// the history before it tries again.
	replayRetry = time.Second
)

// replayBatch is how many messages a subscription reads from the history
// before it delivers them: it holds no file of the history while its flow
// works.
const replayBatch = 16

// subscriptions is what a set of channels knows of its subscriptions: the
// live ones (the tap of its flows), the log that those in replay mode read,
// and those that run.
type subscriptions struct {
	taps Taps

	mu      sync.Mutex
	log     stepdef.NodeLog
	named   map[string]*replaySubscription // those that run, by name: a name runs once
	replays []*replaySubscription          // those that run
	gaps    atomic.Int64
}

// replaySubscription is a subscription in replay mode that runs.
type replaySubscription struct {
	sub  Subscription
	flow string // the flow of the subscriber

	mu       sync.Mutex
	cursor   string
	caughtUp bool
	count    struct{ delivered, gaps, skipped atomic.Int64 }
}

func (r *replaySubscription) set(cursor string, caughtUp bool) {
	r.mu.Lock()
	r.cursor, r.caughtUp = cursor, caughtUp
	r.mu.Unlock()
}

// Taps returns the live subscriptions of the channels: the tap of the flows
// loaded with them.
func (c *Channels) Taps() *Taps { return &c.subs.taps }

// SetNodeLog gives the channels the log their subscriptions in replay mode
// read: the message history of the runtime. Without one such a subscription
// does not start.
func (c *Channels) SetNodeLog(l stepdef.NodeLog) {
	c.subs.mu.Lock()
	c.subs.log = l
	c.subs.mu.Unlock()
}

func (s *subscriptions) nodeLog() stepdef.NodeLog {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.log
}

// start registers r as running; a name that already runs is refused.
func (s *subscriptions) start(r *replaySubscription) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if name := r.sub.Name; name != "" {
		if other := s.named[name]; other != nil {
			return fmt.Errorf("subscription %q already runs in flow %s: a name is one position in one stream, so give this subscription a name of its own", name, other.flow)
		}
		if s.named == nil {
			s.named = map[string]*replaySubscription{}
		}
		s.named[name] = r
	}
	s.replays = append(s.replays, r)
	return nil
}

func (s *subscriptions) stop(r *replaySubscription) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.named[r.sub.Name] == r {
		delete(s.named, r.sub.Name)
	}
	s.replays = slices.DeleteFunc(s.replays, func(x *replaySubscription) bool { return x == r })
}

// SubscriptionsStatus is what monitoring shows of the subscriptions of a
// runtime: those that run, and what they missed.
type SubscriptionsStatus struct {
	// Live are the live subscriptions that run; DroppedTaps is how many
	// messages were dropped for one because its buffer was full.
	Live        []LiveSubscriptionStatus `json:"live,omitempty"`
	DroppedTaps int64                    `json:"droppedTaps"`
	// Replay are the subscriptions in replay mode that run; Gaps is how often
	// one found its position older than the retained history.
	Replay []ReplaySubscriptionStatus `json:"replay,omitempty"`
	Gaps   int64                      `json:"gaps"`
}

// LiveSubscriptionStatus is a live subscription that runs.
type LiveSubscriptionStatus struct {
	Flow      string `json:"flow"` // the flow that subscribes
	Node      string `json:"node"` // <flow>/<step> it subscribes to
	Status    string `json:"status"`
	Waiting   int    `json:"waiting"` // messages in its buffer
	Delivered int64  `json:"delivered"`
	Dropped   int64  `json:"dropped"`
}

// ReplaySubscriptionStatus is a subscription in replay mode that runs.
type ReplaySubscriptionStatus struct {
	Name      string `json:"name,omitempty"`
	Flow      string `json:"flow"`
	Node      string `json:"node"`
	Status    string `json:"status"`
	Position  string `json:"position"` // its position in the history; "" at the oldest record
	CaughtUp  bool   `json:"caughtUp"` // it has read to the end of the history
	Delivered int64  `json:"delivered"`
	Gaps      int64  `json:"gaps"`    // how often its position was older than the retained history
	Skipped   int64  `json:"skipped"` // messages the history could no longer put together
}

// SubscriptionsStatus returns the subscriptions of the channels that run,
// sorted by the flow that subscribes.
func (c *Channels) SubscriptionsStatus() SubscriptionsStatus {
	s := &c.subs
	st := SubscriptionsStatus{DroppedTaps: s.taps.dropped.Load(), Gaps: s.gaps.Load()}
	s.taps.mu.Lock()
	for _, l := range s.taps.subs {
		st.Live = append(st.Live, LiveSubscriptionStatus{Flow: l.flow, Node: l.sub.Node(), Status: l.sub.Status,
			Waiting: len(l.items), Delivered: l.count.delivered.Load(), Dropped: l.count.dropped.Load()})
	}
	s.taps.mu.Unlock()
	s.mu.Lock()
	for _, r := range s.replays {
		r.mu.Lock()
		st.Replay = append(st.Replay, ReplaySubscriptionStatus{Name: r.sub.Name, Flow: r.flow, Node: r.sub.Node(), Status: r.sub.Status,
			Position: r.cursor, CaughtUp: r.caughtUp, Delivered: r.count.delivered.Load(), Gaps: r.count.gaps.Load(), Skipped: r.count.skipped.Load()})
		r.mu.Unlock()
	}
	s.mu.Unlock()
	sort.SliceStable(st.Live, func(i, j int) bool { return st.Live[i].Flow < st.Live[j].Flow })
	sort.SliceStable(st.Replay, func(i, j int) bool { return st.Replay[i].Flow < st.Replay[j].Flow })
	return st
}

// savedPosition is what a named subscription keeps in SubscriptionStore.
type savedPosition struct {
	Node   string `json:"node"`   // <flow>/<step>: a name is a position in one stream
	Cursor string `json:"cursor"` // of the NodeLog
}

// runReplay delivers what left the step from the position of the
// subscription on, one message at a time and in the order of the history,
// until ctx is done. A message is done when the flow is done with it, failed
// or not: a message that keeps failing is the business of the flow's error
// route, and does not hold up the ones after it.
func (s *subscribeSource) runReplay(ctx context.Context, emit stepdef.EmitDelivery, ready func()) error {
	subs := &s.channels.subs
	nodes := subs.nodeLog()
	what := "subscription to " + s.sub.Node()
	logger := stepdef.Logger(ctx).With(stepdef.LogStep, s.step, "subscribed_to", s.sub.Node()) // once per run
	if s.sub.Name != "" {
		what = fmt.Sprintf("subscription %q to %s", s.sub.Name, s.sub.Node())
		logger = logger.With("subscription", s.sub.Name)
	}
	if nodes == nil {
		return fmt.Errorf("%s: a subscription with a name or from: \"beginning\" reads the message history; it needs a service with channels.history (leave out both for a live subscription)", what)
	}
	if recorded, known := nodes.Recorded(s.sub.Flow); known && !recorded {
		return fmt.Errorf("%s: flow %s is not recorded in the message history (it says history: false, or the history records only marked flows): there is nothing to read", what, s.sub.Flow)
	}
	run := &replaySubscription{sub: s.sub, flow: s.flow}
	if err := subs.start(run); err != nil {
		return err
	}
	defer subs.stop(run)

	// The position: the saved one, else where the option from says.
	var store *channels.Store
	cursor, saved := "", false
	if s.sub.Name != "" {
		var err error
		if store, err = s.channels.DeclareStore(SubscriptionStore, channels.StoreConfig{Durable: true}); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		v, found, err := store.Get(s.sub.Name)
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		if found {
			var pos savedPosition
			text, _ := v.(string)
			if err := json.Unmarshal([]byte(text), &pos); err != nil {
				return fmt.Errorf("%s: its saved position cannot be read: %w", what, err)
			}
			if pos.Node != s.sub.Node() {
				return fmt.Errorf("subscription %q is the position of a subscription to %s, and this one is to %s: a name is one position in one stream, so give this subscription a name of its own", s.sub.Name, pos.Node, s.sub.Node())
			}
			cursor, saved = pos.Cursor, true
		}
	}
	if !saved && s.sub.From == subscribeLatest {
		_, end, err := nodes.Bounds()
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		cursor = end
	}
	dirty, lastSave := false, time.Now()
	save := func() {
		if store == nil || !dirty {
			return
		}
		data, _ := json.Marshal(savedPosition{Node: s.sub.Node(), Cursor: cursor})
		if err := store.Put(s.sub.Name, string(data)); err != nil {
			logger.Warn("subscription position not saved", stepdef.ErrorAttr(err))
			return
		}
		dirty, lastSave = false, time.Now()
	}
	if !saved {
		dirty = true
		save() // where it starts, so that a restart before its first message starts there too
	}
	defer save()
	run.set(cursor, false)
	ready()

	type item struct {
		rec  stepdef.NodeRecord
		next string
	}
	var batch []item
	gap := false
	for {
		changed := nodes.Changed() // before the scan: what is written during it wakes the wait
		batch = batch[:0]
		next, err := nodes.Scan(ctx, s.sub.Flow, s.sub.Step, s.sub.Status, cursor, func(rec stepdef.NodeRecord, next string) bool {
			batch = append(batch, item{rec, next})
			return len(batch) < replayBatch
		})
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, stepdef.ErrCursorExpired) {
			oldest, _, berr := nodes.Bounds()
			if berr == nil {
				logger.Warn("subscription position older than the retained history; the messages in between are skipped", "position", cursor, "oldest", oldest)
				cursor, gap, dirty = oldest, true, true
				run.count.gaps.Add(1)
				subs.gaps.Add(1)
				run.set(cursor, false)
				continue
			}
			err = berr
		}
		for _, it := range batch {
			if it.rec.Message == nil {
				// The record is there, the message it changed is not: its snapshot was dropped.
				run.count.skipped.Add(1)
				cursor, gap, dirty = it.next, true, true
				continue
			}
			m := subscriptionMessage(it.rec, ReplayMessageID(s.identity(), it.rec.State), s.sub.Name, true, gap)
			done := make(chan error, 1)
			var once sync.Once
			if emit(m, nil, func(err error) error { once.Do(func() { done <- err }); return nil }) != nil {
				return nil // the flow is stopping: the message comes again
			}
			var failed error
			select {
			case failed = <-done:
			case <-ctx.Done():
				// The flow has the message and finishes it; wait for that, so
				// that the position is past it and it does not come again.
				grace := time.NewTimer(replayStopGrace)
				select {
				case failed = <-done:
					grace.Stop()
				case <-grace.C:
					return nil
				}
			}
			if failed != nil && ctx.Err() != nil {
				// It failed while the flow was stopping: a forced stop may
				// have cut it off. It comes again at the next start.
				return nil
			}
			cursor, gap, dirty = it.next, false, true
			run.count.delivered.Add(1)
			run.set(cursor, false)
			if ctx.Err() != nil {
				return nil
			}
			if time.Since(lastSave) >= replaySaveInterval {
				save()
			}
		}
		var wait <-chan time.Time
		switch {
		case err != nil:
			logger.Warn("message history not read, trying again", stepdef.ErrorAttr(err))
			wait = time.After(replayRetry)
			changed = nil
		case len(batch) == replayBatch:
			continue // there may be more
		default:
			if next != cursor {
				cursor, dirty = next, true // past what does not match: a restart does not read it again
			}
			run.set(cursor, true)
			if dirty {
				if since := time.Since(lastSave); since >= replaySaveInterval {
					save()
				} else {
					wait = time.After(replaySaveInterval - since)
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		case <-wait:
			save()
		}
	}
}
