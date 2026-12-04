package api

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"dif/engine"
	flowdef "dif/flows/definition"
	"dif/internal/channels"
	"dif/internal/history"
	names "dif/internal/suggest"
	stepdef "dif/steps/definition"
	stepimpl "dif/steps/impl"
	"dif/steps/registry"
)

// A subscription makes a step of a flow a stream that other flows consume: a
// flow whose source is subscribe:<flow>/<step> gets every message that leaves
// that step. The live subscriptions are the tap of every flow (the engine
// asks it at every step, see engine.Tap); those with a position of their own
// read the message history through the stepdef.NodeLog below. The steps are
// in steps/impl (subscribe*.go); this file connects them to a Runtime and
// checks them in a program.

// The live subscriptions of a set of channels are the tap of its flows.
var _ engine.Tap = (*stepimpl.Taps)(nil)

// Codes of the diagnostics of the subscriptions of a program.
const (
	CodeSubscribeInvalid     = "subscribe-invalid"      // the options name no step of another flow
	CodeSubscribeUnknownStep = "subscribe-unknown-step" // the flow has no such step
	CodeSubscribeUnknownFlow = "subscribe-unknown-flow" // the flow is not in this program
	CodeSubscribeNoHistory   = "subscribe-no-history"   // it reads the message history, which does not have the flow
)

// SubscriptionsStatus is what monitoring shows of the subscriptions of a
// runtime; see Runtime.Subscriptions.
type SubscriptionsStatus = stepimpl.SubscriptionsStatus

// Subscriptions returns the subscriptions of the runtime that run, and how
// many messages they missed: DroppedTaps for the live ones, whose buffer was
// full, Gaps for those that found the history dropped before they read it.
func (r *Runtime) Subscriptions() SubscriptionsStatus { return r.channels.SubscriptionsStatus() }

// DroppedTaps returns how many messages were not delivered to a live
// subscription because its buffer was full.
func (r *Runtime) DroppedTaps() int64 { return r.channels.Taps().Dropped() }

// flowRecords is which of the flows a runtime loaded are recorded in its
// message history, by id: what a subscription asks before it reads it.
type flowRecords struct {
	mu       sync.Mutex
	recorded map[string]bool
}

func (f *flowRecords) note(flow string, recorded bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recorded == nil {
		f.recorded = map[string]bool{}
	}
	f.recorded[flow] = recorded
}

// nodeLog is the message history of a runtime as its subscriptions read it.
type nodeLog struct {
	w     *history.Writer
	flows *flowRecords
}

func (l nodeLog) Bounds() (oldest, end string, err error) {
	r := l.w.Reader()
	o, err := r.Oldest()
	if err != nil {
		return "", "", err
	}
	e, err := r.End()
	return o.String(), e.String(), err
}

func (l nodeLog) Scan(ctx context.Context, flow, step, status, from string, fn func(stepdef.NodeRecord, string) bool) (string, error) {
	pos, err := history.ParsePosition(from)
	if err != nil {
		return from, err
	}
	sel := history.Select{Outputs: status != stepdef.NodeFailed, Failures: status != stepdef.NodeCompleted}
	next, err := l.w.Reader().Outcomes(ctx, flow, step, sel, pos, func(t history.Transition, st history.State, ok bool) bool {
		rec := stepdef.NodeRecord{State: t.ID, Flow: t.Flow, Step: t.Step, Status: stepdef.NodeCompleted, Link: -1,
			Time: t.Time.Add(t.Duration), Incomplete: st.Incomplete}
		switch t.Status {
		case history.StatusFailed:
			rec.Status, rec.Error, rec.ErrorClass = stepdef.NodeFailed, t.Error, t.ErrorClass
		case history.StatusRouted:
			rec.Link = t.Link
		}
		if ok {
			rec.Message = st.Message
		}
		return fn(rec, t.Next.String())
	})
	if errors.Is(err, history.ErrExpired) {
		return from, stepdef.ErrCursorExpired
	}
	return next.String(), err
}

func (l nodeLog) Changed() <-chan struct{} { return l.w.Changed() }

func (l nodeLog) Recorded(flow string) (recorded, known bool) {
	l.flows.mu.Lock()
	defer l.flows.mu.Unlock()
	recorded, known = l.flows.recorded[flow]
	return recorded, known
}

// programSubscription is a subscribe source of a flow of a program.
type programSubscription struct {
	flow, step string // the flow that subscribes, and its source
	sub        stepimpl.Subscription
}

// subscriptionOf returns what the subscribe source src of flow asks for, or
// the diagnostic of options that name no step.
func subscriptionOf(steps *registry.Registry, flow string, src *flowdef.Node) (programSubscription, *Diagnostic) {
	ps := programSubscription{flow: flow, step: src.ID}
	params, err := steps.ResolvedOptions(src)
	if err == nil {
		ps.sub, err = stepimpl.ParseSubscription(params)
	}
	if err == nil && ps.sub.Flow == flow {
		err = &stepimpl.SubscriptionError{Reason: fmt.Sprintf("flow %s subscribes to a step of its own: every message it took would give it another", flow)}
	}
	if err == nil {
		return ps, nil
	}
	d := &Diagnostic{Flow: flow, Step: src.ID, Severity: SeverityError, Code: CodeSubscribeInvalid, Message: "subscribe: " + err.Error()}
	var se *stepimpl.SubscriptionError
	if errors.As(err, &se) && se.Option != "path" {
		d.Option = se.Option
	}
	return ps, d
}

// checkSubscriptions checks the subscriptions of the program against its
// flows, adds what it finds to the diagnostics of the flow that subscribes,
// and returns the links they make. byFlow is the index of a flow's info.
func (p *PreparedProgram) checkSubscriptions(byFlow map[string]int, origins map[string]string) []foundLink {
	var links []foundLink
	for _, ps := range p.subscriptions {
		info := p.infos[byFlow[ps.flow]]
		add := func(d Diagnostic) {
			ds := []Diagnostic{d}
			locate(ds, origins[ps.flow], p.resolved.SourceMaps[origins[ps.flow]])
			info.Diagnostics = append(info.Diagnostics, ds...)
		}
		i, known := byFlow[ps.sub.Flow]
		if !known {
			add(Diagnostic{Flow: ps.flow, Step: ps.step, Severity: SeverityWarning, Code: CodeSubscribeUnknownFlow,
				Message: fmt.Sprintf("subscribe: flow %s is not in this program: the subscription gets nothing unless a flow with that id and a step %s is loaded beside it", ps.sub.Flow, ps.sub.Step),
				Hint:    names.Phrase(names.Closest(ps.sub.Flow, flowIDs(p.infos), 3))})
			continue
		}
		var ids []string
		found := false
		for _, s := range p.infos[i].Steps {
			ids = append(ids, s.ID)
			found = found || s.ID == ps.sub.Step
		}
		if !found {
			add(Diagnostic{Flow: ps.flow, Step: ps.step, Severity: SeverityError, Code: CodeSubscribeUnknownStep,
				Message: fmt.Sprintf("subscribe: flow %s has no step %s: the subscription would never get a message", ps.sub.Flow, ps.sub.Step),
				Hint:    names.Phrase(names.Closest(ps.sub.Step, ids, 3))})
			continue
		}
		links = append(links, foundLink{FlowLinkInfo: FlowLinkInfo{From: ps.sub.Flow, Step: ps.sub.Step, To: ps.flow, Kind: "subscribe", Status: linkStatus(ps.sub.Status)}})
	}
	return links
}

// linkStatus is the status of a subscription as a link shows it: nothing for
// the messages that left the step, which is what a link is.
func linkStatus(status string) string {
	if status == stepdef.NodeCompleted {
		return ""
	}
	return status
}

func flowIDs(infos []*FlowInfo) []string {
	ids := make([]string, len(infos))
	for i, f := range infos {
		ids[i] = f.ID
	}
	return ids
}

// CheckHistory checks the subscriptions of the program that read the message
// history (those with a name or from: "beginning") against the history a
// service configuration gives its flows: c is its channels.history block, nil
// for a configuration without one. It adds a subscribe-no-history error
// diagnostic to the flow (and to the program) for each subscription that
// would have nothing to read, and returns them: there is no history, or the
// flow subscribed to is kept out of it (history: false, or record "marked"
// without history: true). A flow that is not in the program is not checked.
//
// Call it only when the configuration is known: a program alone does not say
// whether its service keeps a history.
func (info *ProgramInfo) CheckHistory(c *HistoryConfig) []Diagnostic {
	byID := map[string]*ProgramFlowInfo{}
	for i := range info.Flows {
		if f := &info.Flows[i]; f.Flow != nil {
			byID[f.Flow.ID] = f
		}
	}
	var all []Diagnostic
	for _, ps := range info.subscriptions {
		if !ps.sub.Replay() {
			continue
		}
		why := ""
		switch target := byID[ps.sub.Flow]; {
		case c == nil:
			why = "the service configuration has no channels.history"
		case target == nil:
		case target.Flow.History != nil && !*target.Flow.History:
			why = fmt.Sprintf("flow %s says history: false", ps.sub.Flow)
		case c.Record == channels.HistoryRecordMarked && target.Flow.History == nil:
			why = fmt.Sprintf(`the history records only marked flows (record: "marked"), and flow %s does not say history: true`, ps.sub.Flow)
		}
		subscriber := byID[ps.flow]
		if why == "" || subscriber == nil {
			continue
		}
		reason := `from: "beginning"`
		if ps.sub.Name != "" {
			reason = "a name"
		}
		ds := []Diagnostic{{Flow: ps.flow, Step: ps.step, Severity: SeverityError, Code: CodeSubscribeNoHistory,
			Message: fmt.Sprintf("subscribe: a subscription with %s reads the message history, but %s", reason, why),
			Hint:    "record the flow in the message history, or leave out name and from for a live subscription"}}
		locate(ds, subscriber.Origin, info.sources[subscriber.Origin])
		subscriber.Flow.Diagnostics = append(subscriber.Flow.Diagnostics, ds...)
		all = append(all, ds...)
	}
	all = append(all, info.checkViewHistory(c, byID)...)
	info.Diagnostics = append(info.Diagnostics, all...)
	return all
}

// subscriptionErrors returns what keeps the program from being loaded in
// runtime because of its subscriptions: the errors validation found, and for
// a runtime those of CheckHistory with its history.
func (p *PreparedProgram) subscriptionErrors(runtime *Runtime) []Diagnostic {
	info := p.Info()
	var ds []Diagnostic
	for _, d := range info.Diagnostics {
		if d.Severity == SeverityError && (d.Code == CodeSubscribeInvalid || d.Code == CodeSubscribeUnknownStep) {
			ds = append(ds, d)
		}
	}
	if runtime != nil {
		var c *HistoryConfig
		if cfg, _, ok := runtime.channels.History(); ok {
			c = &cfg
		}
		ds = append(ds, info.CheckHistory(c)...)
	}
	return ds
}
