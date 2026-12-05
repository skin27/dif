package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"dif/engine"
	flowdef "dif/flows/definition"
	"dif/internal/analytics"
	"dif/internal/channels"
	"dif/internal/history"
	"dif/internal/stomp"
	"dif/internal/views"
	stepdef "dif/steps/definition"
	stepimpl "dif/steps/impl"
)

type ChannelConfig = channels.Config
type QueueConfig = channels.QueueConfig
type RequestConfig = channels.RequestConfig
type TopicConfig = channels.TopicConfig
type IdempotencyConfig = channels.IdempotencyConfig
type ChannelStatus = channels.Status
type STOMPConfig = channels.STOMPConfig
type STOMPTLSConfig = channels.STOMPTLSConfig

// STOMPServer serves the channels marked served to STOMP 1.2 clients; see
// Runtime.NewSTOMPServer. STOMPStatus counts its connections and subscriptions.
type STOMPServer = stomp.Server
type STOMPStatus = stomp.Status

// Runtime owns an isolated set of local channels and their storage, and the
// state its steps share: stores, views, cookies and https listeners. Stop its
// loaded flows before Close. Runtimes share only the step registry (see
// RegisterStep). The package-level Load functions use the default runtime,
// made on their first call, whose channels are in memory.
type Runtime struct {
	channels *stepimpl.Channels
	events   *eventObserver
	errors   *engine.ErrorRegistry
	policy   *Policy

	history       *history.Writer      // the message history; nil when the configuration has none
	historyMarked bool                 // only the flows that say history: true are recorded
	analytics     *analytics.Projector // live incremental operational analytics; nil without history
	analyticsStop context.CancelFunc
	analyticsDone chan struct{}

	flows flowRecords    // which of the flows it loaded are recorded: what a subscription asks
	views *views.Manager // materialized views declared on this runtime

	started  time.Time  // when the runtime was made: what the history holds from before is of an earlier run
	replayMu sync.Mutex // one Replay at a time
}

func ValidateChannelConfig(config ChannelConfig) error { return channels.Validate(config) }

func NewRuntime(config ChannelConfig) (*Runtime, error) {
	started := time.Now() // before anything of this run is recorded
	r, err := stepimpl.NewChannels(config)
	if err != nil {
		return nil, err
	}
	// The history comes after the channels: their lock on the directory is
	// what makes this runtime its only writer.
	logger := config.Logger
	if logger == nil {
		logger = slog.Default()
	}
	w, marked, err := openHistory(r.Runtime, logger)
	if err != nil {
		return nil, errors.Join(err, r.Close())
	}
	rt := &Runtime{channels: r, events: newEventObserver(r, logger), errors: engine.NewErrorRegistry(0), history: w, historyMarked: marked, started: started}
	var nl stepdef.NodeLog
	if w != nil {
		// What the subscriptions and history-backed views read.
		nl = nodeLog{w: w, flows: &rt.flows}
		r.SetNodeLog(nl)
		rt.startAnalytics()
	}
	vm := views.NewManager(r.Runtime, nl, r.Taps(), simpleViewCompiler{}, logger)
	r.SetViews(vm)
	rt.views = vm
	return rt, nil
}

// Close stops views, drains analytics, closes the history, then the channels, which gives up the directory.
func (r *Runtime) Close() error {
	if r.views != nil {
		r.views.Stop()
	}
	r.stopAnalytics()
	var err error
	if r.history != nil {
		err = r.history.Close()
	}
	return errors.Join(err, r.channels.Close())
}
func (r *Runtime) Failed() <-chan struct{}       { return r.channels.Failed() }
func (r *Runtime) Err() error                    { return r.channels.Err() }
func (r *Runtime) ChannelStatus() ChannelStatus  { return r.channels.Snapshot() }
func (r *Runtime) DurableQueue(name string) bool { return r.channels.Queue(name).Durable() }

// ServedTopic reports whether the configuration serves the topic to STOMP clients.
func (r *Runtime) ServedTopic(name string) bool { _, ok := r.channels.ServedTopic(name); return ok }

// NewSTOMPServer returns a server for the served channels, or nil when the
// configuration has no stomp listener. Set its Passcode (and TLS when the
// configuration names an identity), then Start it once the flows run and
// Close it before stopping them.
func (r *Runtime) NewSTOMPServer() *STOMPServer { return stomp.New(r.channels.Runtime) }
func (r *Runtime) Load(path string, onResult func(*Result, error)) (*Flow, error) {
	data, err := readDocument(path)
	if err != nil {
		return nil, err
	}
	return r.LoadBytes(data, onResult)
}
func (r *Runtime) LoadBytes(data []byte, onResult func(*Result, error)) (*Flow, error) {
	if err := r.channels.Check(); err != nil {
		return nil, err
	}
	if r.policy != nil {
		info, err := InspectBytes(data)
		if err != nil {
			return nil, fmt.Errorf("runtime load: %w", err)
		}
		if ds := checkFlowPolicy(info, r.policy); len(ds) > 0 {
			return nil, policyError(ds)
		}
	}
	steps, err := stepRegistry()
	if err != nil {
		return nil, fmt.Errorf("runtime load: %w", err)
	}
	f, err := parseFlow(steps, data, func(n *flowdef.Node) (stepdef.Processor, error) { return r.processor(steps, n) })
	if err != nil {
		return nil, fmt.Errorf("runtime load: %w", err)
	}
	if err := r.checkResume(f); err != nil {
		return nil, fmt.Errorf("runtime load: %w", err)
	}
	rec := r.recorderFor(f)
	r.flows.note(f.ID, rec != nil)
	return newFlow(f, onResult, r.events, r.errors, rec, r.checkpointerFor(f)), nil
}

// SetPolicy makes the runtime refuse to load a program (or flow) whose
// capability manifest p does not grant; nil (the default) enforces nothing.
// Start the loaded flows with WithPolicy to check targets known only per
// message as well.
func (r *Runtime) SetPolicy(p *Policy) { r.policy = p }
