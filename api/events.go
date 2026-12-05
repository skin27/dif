package api

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"

	"dif/engine"
	flowdef "dif/flows/definition"
	"dif/internal/channels"
	stepdef "dif/steps/definition"
	stepimpl "dif/steps/impl"
)

// eventObserver publishes the events of the flows of one set of channels to
// its topics, which flows with an event source subscribe to. Nobody
// subscribed, nothing built: Wants tells the engine to skip the event.
//
// Publication never makes a flow wait. When a subscriber's buffer is full the
// event is dropped for all subscribers of that topic (a topic admits a message
// to every subscription or to none) and counted.
type eventObserver struct {
	channels *stepimpl.Channels
	logger   *slog.Logger
	dropped  atomic.Int64
	logged   sync.Once
}

func newEventObserver(c *stepimpl.Channels, logger *slog.Logger) *eventObserver {
	return &eventObserver{channels: c, logger: logger}
}

func (o *eventObserver) topic(name string) *channels.Topic {
	return o.channels.Runtime.Topic(stepdef.EventTopic(name))
}

func (o *eventObserver) Wants(t stepdef.EventType) bool {
	return o.topic(string(t)).Subscribed() || o.topic(stepdef.AllEvents).Subscribed()
}

func (o *eventObserver) Observe(e engine.Event) {
	m := e.Message()
	for _, name := range []string{string(e.Type), stepdef.AllEvents} {
		topic := o.topic(name)
		if !topic.Subscribed() {
			continue
		}
		if err := topic.Publish(context.Background(), m, channels.Policy{}, nil); err != nil {
			o.dropped.Add(1)
			o.logged.Do(func() {
				o.logger.Warn("event dropped; the count is Runtime.DroppedEvents", "event", string(e.Type), stepdef.ErrorAttr(err))
			})
		}
	}
}

// DroppedEvents returns how many events were not delivered because a
// subscriber's buffer was full or the channels had failed.
func (r *Runtime) DroppedEvents() int64 { return r.events.dropped.Load() }

// newFlow wraps the runner of f, which reports its events to o, its failures
// to errs and, if rec is not nil, the transitions of its messages to rec.
// The live subscriptions of the channels of o are its tap: every flow can be
// subscribed to, by flows loaded before it or after.
func newFlow(f *flowdef.Flow, onResult func(*Result, error), o *eventObserver, errs *engine.ErrorRegistry, rec engine.Recorder, cp engine.Checkpointer) *Flow {
	runner := engine.NewRunner(f, onResult)
	runner.SetObserver(engine.Observers(o, errs))
	runner.SetTap(o.channels.Taps())
	if rec != nil {
		runner.SetRecorder(rec)
	}
	if cp != nil {
		runner.SetCheckpointer(cp)
	}
	return &Flow{Runner: runner}
}

// ErrorRecord is a failure the error registry recorded; see Errors.
type ErrorRecord = engine.ErrorRecord

// Outcomes of an ErrorRecord.
const (
	OutcomeHandled = engine.OutcomeHandled
	OutcomeFailed  = engine.OutcomeFailed
)

// Errors returns the last failures (default 1,000 in all) of the flows loaded
// without a Runtime, oldest first: the messages that failed and those whose
// failure an error handler handled. flow "" means every flow; last 0 or less
// means every record kept. A record holds no body and no headers.
//
// Before the first flow is loaded without a Runtime there are none, and asking
// does not make the default runtime.
func Errors(flow string, last int) []ErrorRecord {
	rt := defaults.built()
	if rt == nil {
		return nil
	}
	return rt.Errors(flow, last)
}

// Errors returns the last failures of the flows the runtime loaded, as the
// package-level Errors does for the flows loaded without one.
func (r *Runtime) Errors(flow string, last int) []ErrorRecord { return r.errors.Errors(flow, last) }

// ErrorsByGroup returns the last failures of flows belonging to the named
// integration group ("" means every flow) loaded without a Runtime, oldest first.
func ErrorsByGroup(group string, last int) []ErrorRecord {
	rt := defaults.built()
	if rt == nil {
		return nil
	}
	return rt.ErrorsByGroup(group, last)
}

// ErrorsByGroup returns the last failures of flows belonging to the named
// integration group loaded by the runtime, oldest first.
func (r *Runtime) ErrorsByGroup(group string, last int) []ErrorRecord {
	return r.errors.ErrorsByGroup(group, last)
}
