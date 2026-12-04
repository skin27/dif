package impl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

// The subscribe source makes a step of another flow a stream: its flow gets
// every message that leaves that step (or fails there), without the other
// flow knowing. There are two modes, chosen by the options alone:
//
//   - live: neither a name nor from: "beginning". The engine's tap hands a
//     copy of each message to the subscriptions that run at that moment
//     (subscribe_live.go). At most once; it needs no message history.
//   - replay: a name, from: "beginning", or both. The source reads the
//     message history from a position of its own, one message at a time
//     (subscribe_replay.go). At least once over what the history retains.

// Headers of a message that comes from a subscription.
const (
	SubscriptionFlow   = "subscription.flow"   // the flow the message comes from
	SubscriptionStep   = "subscription.step"   // the step it left, or failed at
	SubscriptionStatus = "subscription.status" // completed or failed
	SubscriptionTime   = "subscription.time"   // when it left the step (RFC 3339 nano)
	SubscriptionLink   = "subscription.link"   // the outbound link a router sent it along (an int)
	// Replay mode only.
	SubscriptionName       = "subscription.name"       // the name of the subscription, if it has one
	SubscriptionState      = "subscription.state"      // the state of the message in the message history
	SubscriptionGap        = "subscription.gap"        // "true" on the first message after messages were missed
	SubscriptionIncomplete = "subscription.incomplete" // the keys whose value the history did not keep, comma separated
)

// SubscriptionStore is the durable store in which the named subscriptions of
// a runtime keep their positions, by name.
const SubscriptionStore = "dif.subscriptions"

// Values of the option from.
const (
	subscribeLatest    = "latest"
	subscribeBeginning = "beginning"
)

// subscriptionName is what a subscription may be called: as a store.
var subscriptionName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,199}$`)

// Subscription is what the options of a subscribe source ask for.
type Subscription struct {
	Flow, Step string // the step of the flow subscribed to
	Status     string // stepdef.NodeCompleted, NodeFailed or NodeAny
	From       string // "latest" or "beginning"
	Name       string // makes the position durable; "" for none
}

// Replay reports whether the subscription reads the message history from a
// position of its own, and so needs one; else it is live.
func (s Subscription) Replay() bool { return s.Name != "" || s.From == subscribeBeginning }

// Node is the step subscribed to, as <flow>/<step>.
func (s Subscription) Node() string { return s.Flow + "/" + s.Step }

// SubscriptionError is the error of options that name no subscription.
// Option is the option that is wrong; "" for the target as a whole.
type SubscriptionError struct {
	Option string
	Reason string
}

func (e *SubscriptionError) Error() string { return e.Reason }

// ParseSubscription reads the options of a subscribe source: the target from
// the URI (subscribe:<flow>/<step>, cut at the first slash, so that a step of
// a block, <call>/<step>, can be named) or from the options flow and step,
// and status, from and name. It needs nothing but the options.
func ParseSubscription(p stepdef.Params) (Subscription, error) {
	s := Subscription{Status: optString(p, "status"), From: optString(p, "from"), Name: optString(p, "name")}
	if s.Status == "" {
		s.Status = stepdef.NodeCompleted
	}
	if s.From == "" {
		s.From = subscribeLatest
	}
	path, flow, step := optString(p, "path"), optString(p, "flow"), optString(p, "step")
	switch {
	case path != "" && (flow != "" || step != ""):
		return s, &SubscriptionError{"path", "name the step either as subscribe:<flow>/<step> or with the options flow and step, not both"}
	case path != "":
		var ok bool
		if s.Flow, s.Step, ok = strings.Cut(path, "/"); !ok || s.Flow == "" || s.Step == "" {
			return s, &SubscriptionError{"path", "want subscribe:<flow>/<step>: the id of a flow, a slash and the id of one of its steps"}
		}
	case flow == "" && step == "":
		return s, &SubscriptionError{"", "no step to subscribe to: want subscribe:<flow>/<step>, or the options flow and step"}
	case flow == "":
		return s, &SubscriptionError{"flow", "option step needs option flow: the id of the flow the step is in"}
	case step == "":
		return s, &SubscriptionError{"step", "option flow needs option step: the id of the step to subscribe to (the id of the source for every message the flow receives)"}
	default:
		s.Flow, s.Step = flow, step
	}
	switch s.Status {
	case stepdef.NodeCompleted, stepdef.NodeFailed, stepdef.NodeAny:
	default:
		return s, &SubscriptionError{"status", "option status is not one of completed, failed, any"}
	}
	if s.From != subscribeLatest && s.From != subscribeBeginning {
		return s, &SubscriptionError{"from", "option from is not one of latest, beginning"}
	}
	if s.Name != "" && !subscriptionName.MatchString(s.Name) {
		return s, &SubscriptionError{"name", "option name must start with a letter, a digit or _ and hold at most 200 letters, digits, _, . and -"}
	}
	return s, nil
}

// subscribeSource is the subscribe source.
type subscribeSource struct {
	sub      Subscription
	channels *Channels
	flow     string // the flow of the source; "" when it was built without a loader
	step     string // the id of the source
}

func newSubscribeSource(stepID string, p stepdef.Params) (stepdef.Processor, error) {
	sub, err := ParseSubscription(p)
	if err != nil {
		return nil, err
	}
	rt, err := channelRuntime(p)
	if err != nil {
		return nil, err
	}
	s := &subscribeSource{sub: sub, channels: rt, step: stepID}
	if f, _ := p[FlowRuntimeKey].(*flowdef.Flow); f != nil {
		s.flow = f.ID
	}
	if s.flow != "" && s.flow == sub.Flow {
		return nil, &SubscriptionError{"", fmt.Sprintf("flow %s subscribes to a step of its own: every message it took would give it another", s.flow)}
	}
	return s, nil
}

// identity is what tells the subscription from every other one: its name, or
// the flow and the step of its source.
func (s *subscribeSource) identity() string {
	if s.sub.Name != "" {
		return s.sub.Name
	}
	return s.flow + "/" + s.step
}

func (s *subscribeSource) Run(ctx context.Context, emit stepdef.Emit) error {
	return s.RunDelivery(ctx, func(m message.Message, reply func(message.Message, error), complete func(error) error) error {
		if complete == nil {
			return emit(m, reply)
		}
		// Without a completion the outcome is the only sign that the flow is done.
		return emit(m, func(_ message.Message, err error) { complete(err) })
	}, func() {})
}

// RunDelivery runs the subscription until ctx is done. It registers with the
// runtime only here, and gives up what it took when it returns, so that a
// flow that is built while another generation of it still runs takes nothing.
func (s *subscribeSource) RunDelivery(ctx context.Context, emit stepdef.EmitDelivery, ready func()) error {
	if s.sub.Replay() {
		return s.runReplay(ctx, emit, ready)
	}
	return s.runLive(ctx, emit, ready)
}

// LocalChannel makes a service stop a live subscription after the flows it
// listens to, so that it still gets what their last messages leave. One with
// a position is no consumer of work the service has accepted: its backlog is
// the history, which may be long, and what it has not read when the service
// stops it reads at the next start. It stops with the other sources.
func (s *subscribeSource) LocalChannel() string {
	if s.sub.Replay() {
		return ""
	}
	return "subscribe:" + s.sub.Node()
}

// subscriptionMessage makes the message a subscription delivers of rec: a
// child of the message that left the step, with its body and headers as they
// were there, the subscription.* headers and, for a failure, the error
// headers of an error route. name and gap are those of a subscription in
// replay mode, and id its Message-Id; "" makes a new one.
//
// The message keeps the state of rec, so that with a history the state its
// flow records first has the state subscribed to as its parent: the
// subscription is an edge in the history, as a queue between two flows is.
func subscriptionMessage(rec stepdef.NodeRecord, id, name string, replay, gap bool) message.Message {
	m := maps.Clone(rec.Message) // the flow's own message is never changed
	m.EnsureIdentity()
	cause := m[message.MessageID]
	delete(m, message.MessageID)
	if id != "" {
		m[message.MessageID] = id
	}
	m.EnsureIdentity() // a Message-Id of its own; the correlation and the trace stay
	m[message.CausationID] = cause
	m[message.Timestamp] = time.Now().Format(time.RFC3339Nano)
	// What belongs to the other flow, or to the delivery there.
	for _, key := range []string{message.Vars, message.WireHeaders, message.ExchangePattern, message.Redelivery,
		SubscriptionLink, SubscriptionName, SubscriptionState, SubscriptionGap, SubscriptionIncomplete} {
		delete(m, key)
	}
	m[SubscriptionFlow], m[SubscriptionStep], m[SubscriptionStatus] = rec.Flow, rec.Step, rec.Status
	m[SubscriptionTime] = rec.Time.Format(time.RFC3339Nano)
	if rec.Link >= 0 {
		m[SubscriptionLink] = rec.Link
	}
	if rec.Status == stepdef.NodeFailed {
		m[message.ErrorMessage], m[message.ErrorStep], m[message.ErrorClass] = rec.Error, rec.Step, rec.ErrorClass
	}
	if replay {
		if name != "" {
			m[SubscriptionName] = name
		}
		m[SubscriptionState], m[message.State] = rec.State, rec.State
		if gap {
			m[SubscriptionGap] = "true"
		}
		if len(rec.Incomplete) > 0 {
			m[SubscriptionIncomplete] = strings.Join(rec.Incomplete, ",")
		}
	}
	return m
}

// ReplayMessageID is the Message-Id of the message a subscription in replay
// mode delivers for a state: the same every time, so that a message that is
// delivered again after a crash can be told from a new one.
func ReplayMessageID(identity, state string) string {
	sum := sha256.Sum256([]byte(identity + "\x00" + state))
	return hex.EncodeToString(sum[:16])
}

// maxErrorText is how much of an error a subscription delivers as
// error.message: what the message history keeps of it, so that both modes
// deliver the same.
const maxErrorText = 500

// shortError returns the text of err, at most maxErrorText characters.
func shortError(err error) string {
	s := err.Error()
	if utf8.RuneCountInString(s) <= maxErrorText {
		return s
	}
	i, n := 0, 0
	for i = range s {
		if n == maxErrorText-1 {
			break
		}
		n++
	}
	return s[:i] + "…"
}

// errorClassOf is the type of the error at the bottom of the chain of errors
// that err wraps, as error.class has it on an error route.
func errorClassOf(err error) string {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return fmt.Sprintf("%T", err)
		}
		err = next
	}
}

// subscribeEffect: the source makes a message with the headers of the message
// it was made from, whatever they are, and its own.
func subscribeEffect(stepdef.Params) *stepdef.Effect {
	return &stepdef.Effect{Headers: stepdef.HeadersAdd, Sets: []string{SubscriptionFlow, SubscriptionStep, SubscriptionStatus, SubscriptionTime}}
}
