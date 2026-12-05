package impl

import (
	"context"
	"errors"
	"sync"
	"time"

	"dif/internal/channels"
	"dif/message"
	stepdef "dif/steps/definition"
)

// ChannelRuntimeKey is injected after schema validation by the API loader.
const ChannelRuntimeKey = "dif.internal.channels"

type Channels struct {
	*channels.Runtime
	mu     sync.Mutex
	queues map[string]*memQueue
	topics map[string]*memTopic
	subs   subscriptions      // of the subscribe sources: who listens to which step
	views  stepdef.ViewReader // materialized views registered on this runtime

	// The state the steps of one runtime share beside its channels: the
	// cookies the https and rest actions send, and the listeners of the
	// https and rest sources by address.
	cookies *cookieStore
	https   *httpsListeners
}

// SetViews attaches the materialized view reader for this channel runtime.
func (c *Channels) SetViews(v stepdef.ViewReader) {
	c.mu.Lock()
	c.views = v
	c.mu.Unlock()
}

// Views returns the materialized view reader attached to this channel runtime,
// or nil when none is configured.
func (c *Channels) Views() stepdef.ViewReader {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.views
}

func NewChannels(config channels.Config) (*Channels, error) {
	r, err := channels.Open(config)
	if err != nil {
		return nil, err
	}
	c := &Channels{Runtime: r, queues: map[string]*memQueue{}, topics: map[string]*memTopic{}, cookies: newCookieStore(), https: newHTTPSListeners()}
	c.subs.taps.logger = config.Logger
	return c, nil
}

// errNoRuntime is the error of a step that needs the runtime of its flow (its
// channels, stores, views, cookies or listeners) and was made without one.
var errNoRuntime = errors.New("no channel runtime is bound to the step: load the flow through a DIF runtime")

// channelRuntime returns the runtime the loader bound to the step (as
// ChannelRuntimeKey), or errNoRuntime: a step never falls back to channels
// shared by the whole process.
func channelRuntime(p stepdef.Params) (*Channels, error) {
	if r, ok := p[ChannelRuntimeKey].(*Channels); ok && r != nil {
		return r, nil
	}
	return nil, errNoRuntime
}
func admissionPolicy(p stepdef.Params) (channels.Policy, error) {
	overflow, _ := p["overflow"].(string)
	timeout, _ := p["enqueueTimeout"].(int)
	policy := channels.Policy{Overflow: overflow, Timeout: time.Duration(timeout) * time.Millisecond}
	return policy, policy.Validate()
}

const queueCapacity = channels.DefaultCapacity

type memQueue struct {
	name string
	core *channels.Queue
}
type queued struct {
	m       message.Message
	reply   func(message.Message, error)
	wait    context.Context
	release func()
	id      uint64
	attempt int // the number of this delivery of a durable queue; 0 otherwise
}

func (e queued) entry() channels.Entry {
	return channels.Entry{Message: e.m, Reply: e.reply, Wait: e.wait, Release: e.release, ID: e.id}
}
func (r *Channels) queue(name string) *memQueue {
	r.mu.Lock()
	defer r.mu.Unlock()
	q := r.queues[name]
	if q == nil {
		q = &memQueue{name: name, core: r.Runtime.Queue(name)}
		r.queues[name] = q
	}
	return q
}
func (q *memQueue) put(m message.Message) error { return q.putQueued(queued{m: m}) }
func (q *memQueue) putQueued(e queued) error {
	return q.core.Enqueue(context.Background(), e.entry(), channels.Policy{})
}
func (q *memQueue) putContext(ctx context.Context, e queued) error {
	return q.putPolicy(ctx, e, channels.Policy{})
}
func (q *memQueue) putPolicy(ctx context.Context, e queued, p channels.Policy) error {
	e.release = stepdef.TrackWork(ctx, true)
	if err := q.core.Enqueue(ctx, e.entry(), p); err != nil {
		e.release()
		return err
	}
	return nil
}
func (q *memQueue) take(ctx context.Context) (queued, error) {
	e, err := q.core.Take(ctx)
	return queued{m: e.Message, reply: e.Reply, wait: e.Wait, release: e.Release, id: e.ID, attempt: e.Attempts}, err
}
func (q *memQueue) putBack(e queued) { _ = q.core.Return(e.entry()) }
func (q *memQueue) len() int         { return q.core.Depth() }
