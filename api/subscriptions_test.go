package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dif/engine"
	"dif/message"
	stepimpl "dif/steps/impl"
)

// collector registers a step that passes every message it gets on to the
// returned channel, and returns its name.
func collector(t *testing.T) (string, chan Message) {
	t.Helper()
	got := make(chan Message, 100)
	return runtimeStep(t, func(_ context.Context, m Message) (Message, error) {
		got <- m.Copy()
		return m, nil
	}), got
}

func collected(t *testing.T, got chan Message) Message {
	t.Helper()
	select {
	case m := <-got:
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("no message within 5s")
		return nil
	}
}

func nothingCollected(t *testing.T, got chan Message) {
	t.Helper()
	select {
	case m := <-got:
		t.Fatalf("an unexpected message: %v", m)
	case <-time.After(100 * time.Millisecond):
	}
}

// subscribedOrders is a flow of orders that knows nothing of subscriptions:
// "charge" refuses the orders that are not approved.
func subscribedOrders(t *testing.T) string {
	t.Helper()
	charge := runtimeStep(t, func(_ context.Context, m Message) (Message, error) {
		if m["approved"] == "no" {
			return nil, errors.New("card declined")
		}
		m["charged"] = "yes"
		return m, nil
	})
	return fmt.Sprintf(`
message order { body: "o-1" }

flow orders(version: 1) {
  message:order as in
    -> setheader(name: "status", value: "validated") as validate
    -> setvar(name: "secret", value: "of the orders flow") as remember
    -> setheader(name: "enriched", value: "yes") as enrich
    -> %s as charge
    -> log as archive
}
`, charge)
}

// loadFlows writes DIL text to a file, loads it in r (nil: without a runtime)
// and starts its flows.
func loadFlows(t *testing.T, r *Runtime, src string) (map[string]*Flow, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "flows.dil")
	if err := os.WriteFile(path, []byte(src), 0600); err != nil {
		t.Fatal(err)
	}
	var p *Program
	var err error
	if r == nil {
		p, err = LoadProgram(path, nil)
	} else {
		p, err = r.LoadProgram(path, nil)
	}
	if err != nil {
		return nil, err
	}
	flows := map[string]*Flow{}
	for _, f := range p.Flows {
		if err := f.StartContext(context.Background()); err != nil {
			f.Stop()
			return nil, err
		}
		t.Cleanup(func() { f.Stop() })
		flows[f.ID()] = f
	}
	return flows, nil
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 5s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func mustLoadFlows(t *testing.T, r *Runtime, src string) map[string]*Flow {
	t.Helper()
	flows, err := loadFlows(t, r, src)
	if err != nil {
		t.Fatal(err)
	}
	return flows
}

// order sends an order through the flow and returns it as it was sent.
func order(t *testing.T, f *Flow, id, approved string) Message {
	t.Helper()
	m := f.NewMessage()
	m[Body], m["orderId"], m["approved"] = "order "+id, id, approved
	sent := m.Copy()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := f.Request(ctx, m); (err != nil) != (approved == "no") {
		t.Fatalf("order %s: %v", id, err)
	}
	return sent
}

// TestLiveSubscription: without a history, a flow gets what leaves a step of
// another flow, as it left it, and what fails at one; a flow that is loaded
// later gets what comes from then on.
func TestLiveSubscription(t *testing.T) {
	r := runtimeNew(t, ChannelConfig{})
	watch, watched := collector(t)
	alert, alerts := collector(t)
	flows := mustLoadFlows(t, r, subscribedOrders(t)+fmt.Sprintf(`
flow watch { subscribe:orders/enrich as in -> %s as got }
flow alerts { subscribe:orders/charge(status: "failed") as in -> %s as got }
`, watch, alert))

	sent := order(t, flows["orders"], "1", "yes")
	m := collected(t, watched)
	if m[Body] != "order 1" || m["orderId"] != "1" || m["status"] != "validated" || m["enriched"] != "yes" || m["charged"] != nil {
		t.Errorf("watch got %v: want the order as it left enrich, before charge", m)
	}
	if _, has := m.Var("secret"); has {
		t.Errorf("watch got the variables of the orders flow: %v", m)
	}
	if m[message.MessageID] == sent[message.MessageID] || m[message.CausationID] != sent[message.MessageID] ||
		m[message.CorrelationID] != sent[message.CorrelationID] || m[message.TraceID] != sent[message.TraceID] {
		t.Errorf("watch got identity %v; the order was %v", m, sent)
	}
	if m[stepimpl.SubscriptionFlow] != "orders" || m[stepimpl.SubscriptionStep] != "enrich" || m[stepimpl.SubscriptionStatus] != "completed" {
		t.Errorf("subscription headers = %v", m)
	}
	if _, err := time.Parse(time.RFC3339Nano, fmt.Sprint(m[stepimpl.SubscriptionTime])); err != nil {
		t.Errorf("subscription.time = %v", m[stepimpl.SubscriptionTime])
	}
	if trail, _ := m[message.Trail].(string); !strings.Contains(trail, "flow:orders") || !strings.HasSuffix(trail, "flow:watch source:in sink:got") {
		t.Errorf("trail = %q, want that of the order, continued in the subscriber", trail)
	}
	if m[message.State] != nil || m[stepimpl.SubscriptionState] != nil {
		t.Errorf("a state without a history: %v", m)
	}
	nothingCollected(t, alerts)

	// A failure, as it was when the step failed, with the error.
	order(t, flows["orders"], "2", "no")
	a := collected(t, alerts)
	if a[Body] != "order 2" || a["enriched"] != "yes" || a[stepimpl.SubscriptionStatus] != "failed" || a[stepimpl.SubscriptionStep] != "charge" ||
		a[message.ErrorMessage] != "card declined" || a[message.ErrorStep] != "charge" || a[message.ErrorClass] != "*errors.errorString" {
		t.Errorf("alerts got %v", a)
	}
	collected(t, watched) // order 2 left enrich before it failed

	// A subscriber that is loaded while the flow runs: the id of the source
	// gives every message the flow receives. The flow is not in its program.
	late, lates := collector(t)
	mustLoadFlows(t, r, fmt.Sprintf(`flow late { subscribe:orders/in as in -> %s as got }`, late))
	order(t, flows["orders"], "3", "yes")
	if m := collected(t, lates); m[Body] != "order 3" || m["status"] != nil || m[stepimpl.SubscriptionStep] != "in" {
		t.Errorf("late got %v: want the order as the flow received it", m)
	}
	collected(t, watched)

	st := r.Subscriptions()
	if len(st.Live) != 3 || st.DroppedTaps != 0 || r.DroppedTaps() != 0 || len(st.Replay) != 0 {
		t.Errorf("subscriptions = %+v", st)
	}
	// Stopped, a subscriber gets nothing more; the flow does not notice.
	if err := flows["watch"].Stop(); err != nil {
		t.Fatal(err)
	}
	order(t, flows["orders"], "4", "yes")
	nothingCollected(t, watched)
	collected(t, lates)
	if got := len(r.Subscriptions().Live); got != 2 {
		t.Errorf("%d live subscriptions after one stopped, want 2", got)
	}
	// Started again, it gets what comes from then on.
	if err := flows["watch"].Start(); err != nil {
		t.Fatal(err)
	}
	order(t, flows["orders"], "5", "yes")
	if m := collected(t, watched); m[Body] != "order 5" {
		t.Errorf("after a restart watch got %v", m)
	}
}

// TestLiveSubscriptionWithoutARuntime: flows loaded without a runtime share
// the default channels, and subscribe to each other there. A subscription
// that needs the history does not start.
func TestLiveSubscriptionWithoutARuntime(t *testing.T) {
	watch, watched := collector(t)
	flows := mustLoadFlows(t, nil, strings.ReplaceAll(subscribedOrders(t), "orders", "plainorders")+
		fmt.Sprintf(`flow plainwatch { subscribe:plainorders/enrich as in -> %s as got }`, watch))
	order(t, flows["plainorders"], "1", "yes")
	if m := collected(t, watched); m[Body] != "order 1" || m["enriched"] != "yes" {
		t.Errorf("got %v", m)
	}
	_, err := loadFlows(t, nil, strings.ReplaceAll(subscribedOrders(t), "orders", "plainorders2")+
		`flow plainview { subscribe:plainorders2/enrich(name: "view") as in -> log as got }`)
	if err == nil || !strings.Contains(err.Error(), "channels.history") {
		t.Errorf("a named subscription without a runtime: %v", err)
	}
}

// TestSubscriptionIsAnEdgeInTheHistory: with a history, the first state of
// the subscriber's execution has the state the message left the step in as
// its parent, and a search by correlation finds both flows.
func TestSubscriptionIsAnEdgeInTheHistory(t *testing.T) {
	r := runtimeNew(t, ChannelConfig{Directory: t.TempDir(), History: &HistoryConfig{}})
	watch, watched := collector(t)
	flows := mustLoadFlows(t, r, subscribedOrders(t)+fmt.Sprintf(`flow watch { subscribe:orders/enrich as in -> %s as got }`, watch))
	sent := order(t, flows["orders"], "1", "yes")
	m := collected(t, watched)
	eventually(t, func() bool { return flows["watch"].Status().Completed == 1 })

	h := r.History()
	_, by := timeline(t, h, sent[message.MessageID].(string))
	left := by["orders completed enrich"]
	if left.ID == "" {
		t.Fatalf("the order has no transition for enrich: %v", by)
	}
	lines, sub := timeline(t, h, m[message.MessageID].(string))
	if strings.Join(lines, ", ") != "watch received in, watch completed got, watch exchange.completed" {
		t.Errorf("timeline of the subscriber's message = %v", lines)
	}
	received := sub["watch received in"]
	if received.Parent != left.ID || received.Exec != received.ID || received.CausationID != sent[message.MessageID] || received.CorrelationID != sent[message.CorrelationID] {
		t.Errorf("the subscriber received %+v; want the state %s the order left enrich in as its parent", received, left.ID)
	}
	var flowsSeen []string
	if _, err := h.Scan(context.Background(), HistoryPosition{}, HistoryFilter{CorrelationID: sent[message.CorrelationID].(string), Status: []string{"received"}}, func(tr HistoryTransition) bool {
		flowsSeen = append(flowsSeen, tr.Flow)
		return true
	}); err != nil || strings.Join(flowsSeen, " ") != "orders watch" {
		t.Errorf("by correlation: %v, %v; want the order and what was made of it", flowsSeen, err)
	}
}

// TestReplaySubscription: a subscription with a name reads the history from
// its own position. One that is deployed after the messages were processed
// gets them all, in order; a restart continues where it was; a position that
// was not saved in time gives the same messages again, under the same ids;
// and a replay that runs the step again gives a new one.
func TestReplaySubscription(t *testing.T) {
	dir := t.TempDir()
	config := ChannelConfig{Directory: dir, History: &HistoryConfig{}}
	r := runtimeNew(t, config)
	source := subscribedOrders(t)
	flows := mustLoadFlows(t, r, source)
	var sent []Message
	for i, approved := range []string{"yes", "no", "yes"} {
		sent = append(sent, order(t, flows["orders"], fmt.Sprint(i+1), approved))
	}

	// Deployed later: everything enrich ever emitted, in order.
	view, viewed := collector(t)
	viewFlow := fmt.Sprintf(`flow view { subscribe:orders/enrich(name: "view", from: "beginning") as in -> %s as got }`, view)
	views := mustLoadFlows(t, r, viewFlow)
	var first []Message
	for i := 0; i < 3; i++ {
		first = append(first, collected(t, viewed))
	}
	nothingCollected(t, viewed)
	for i, m := range first {
		if m[Body] != fmt.Sprintf("order %d", i+1) || m["enriched"] != "yes" || m["charged"] != nil || m[stepimpl.SubscriptionName] != "view" ||
			m[stepimpl.SubscriptionStatus] != "completed" || m[message.CausationID] != sent[i][message.MessageID] || m[stepimpl.SubscriptionGap] != nil {
			t.Errorf("message %d of the view = %v", i+1, m)
		}
		if _, has := m.Var("secret"); has {
			t.Errorf("message %d carries the variables of the orders flow", i+1)
		}
		state, _ := m[stepimpl.SubscriptionState].(string)
		if tr, err := r.History().Get(state); err != nil || tr.Flow != "orders" || tr.Step != "enrich" || tr.Status != "completed" || tr.MessageID != sent[i][message.MessageID] {
			t.Errorf("message %d: subscription.state %q is %+v, %v", i+1, state, tr, err)
		}
	}
	// It is an edge in the history, as a live subscription is.
	eventually(t, func() bool { return views["view"].Status().Completed == 3 })
	if _, by := timeline(t, r.History(), first[0][message.MessageID].(string)); by["view received in"].Parent != first[0][stepimpl.SubscriptionState] {
		t.Errorf("the view received %+v, want parent %v", by["view received in"], first[0][stepimpl.SubscriptionState])
	}
	// What comes while it runs.
	sent = append(sent, order(t, flows["orders"], "4", "yes"))
	if m := collected(t, viewed); m[Body] != "order 4" {
		t.Errorf("while running the view got %v", m)
	}
	eventually(t, func() bool {
		st := r.Subscriptions().Replay
		return len(st) == 1 && st[0].Name == "view" && st[0].Node == "orders/enrich" && st[0].Delivered == 4 && st[0].CaughtUp
	})

	// The failures, without a name: all of them at every start.
	alert, alerts := collector(t)
	alertFlow := fmt.Sprintf(`flow alerts { subscribe:orders/charge(status: "failed", from: "beginning") as in -> %s as got }`, alert)
	for i := 0; i < 2; i++ {
		a := mustLoadFlows(t, r, alertFlow)
		if m := collected(t, alerts); m[Body] != "order 2" || m[message.ErrorMessage] != "card declined" || m[message.ErrorStep] != "charge" || m[stepimpl.SubscriptionName] != nil {
			t.Errorf("start %d: alerts got %v", i+1, m)
		}
		nothingCollected(t, alerts)
		a["alerts"].Stop()
	}

	// A restart of everything: the view continues after order 4.
	stopAll := func(sets ...map[string]*Flow) {
		for _, set := range sets {
			for _, f := range set {
				f.Stop()
			}
		}
	}
	stopAll(views, flows)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	r = runtimeNew(t, config)
	flows = mustLoadFlows(t, r, source)
	views = mustLoadFlows(t, r, viewFlow)
	nothingCollected(t, viewed)
	order(t, flows["orders"], "5", "yes")
	if m := collected(t, viewed); m[Body] != "order 5" {
		t.Errorf("after the restart the view got %v", m)
	}

	// As after a crash before the position was saved: put it back to where
	// it was after order 3. Orders 4 and 5 come again, the same messages.
	eventually(t, func() bool { st := r.Subscriptions().Replay; return len(st) == 1 && st[0].CaughtUp })
	stopAll(views)
	store := r.channels.Store(stepimpl.SubscriptionStore)
	var after3 string
	if _, err := r.History().Outcomes(context.Background(), "orders", "enrich", HistorySelect{Outputs: true}, HistoryPosition{}, func(tr HistoryTransition, _ HistoryState, _ bool) bool {
		if tr.MessageID == sent[2][message.MessageID] {
			after3 = tr.Next.String()
		}
		return true
	}); err != nil || after3 == "" {
		t.Fatalf("the position after order 3: %q, %v", after3, err)
	}
	old, _ := json.Marshal(map[string]string{"node": "orders/enrich", "cursor": after3})
	if err := store.Put("view", string(old)); err != nil {
		t.Fatal(err)
	}
	views = mustLoadFlows(t, r, viewFlow)
	again := collected(t, viewed)
	if again[Body] != "order 4" || again[message.MessageID] == nil {
		t.Fatalf("after the lost position the view got %v, want order 4 again", again)
	}
	if m := collected(t, viewed); m[Body] != "order 5" {
		t.Errorf("then %v, want order 5 again", m)
	}
	nothingCollected(t, viewed)
	if id := stepimpl.ReplayMessageID("view", again[stepimpl.SubscriptionState].(string)); again[message.MessageID] != id {
		t.Errorf("Message-Id %v of a message that came again, want %s: the same for the same state", again[message.MessageID], id)
	}

	// A replay that runs enrich again makes a new output of it.
	lookup := func(id string) (*engine.Runner, error) { return flows[id].Runner, nil }
	report, err := r.Replay(context.Background(), lookup, ReplayRequest{MessageID: sent[0][message.MessageID].(string), From: "enrich", Force: true})
	if err != nil || len(report.Items) != 1 || report.Items[0].Outcome != ReplayCompleted {
		t.Fatalf("replay = %+v, %v", report, err)
	}
	replayed := collected(t, viewed)
	if replayed[Body] != "order 1" || replayed[stepimpl.SubscriptionState] == first[0][stepimpl.SubscriptionState] || replayed[message.MessageID] == first[0][message.MessageID] {
		t.Errorf("after the replay the view got %v; want order 1 in a new state, as a new message", replayed)
	}
	nothingCollected(t, viewed)
}

// TestReplaySubscriptionNeedsTheFlowInTheHistory: a subscription that reads
// the history does not load when the runtime keeps none for the flow, and
// never becomes a live one.
func TestReplaySubscriptionNeedsTheFlowInTheHistory(t *testing.T) {
	view := `flow view { subscribe:orders/enrich(name: "view") as in -> log as got }`
	for name, tt := range map[string]struct {
		config ChannelConfig
		orders string
		want   string
	}{
		"no history":       {ChannelConfig{}, "orders(version: 1)", "no channels.history"},
		"history: false":   {ChannelConfig{History: &HistoryConfig{}}, "orders(history: false)", "history: false"},
		"marked, unmarked": {ChannelConfig{History: &HistoryConfig{Record: "marked"}}, "orders(version: 1)", `record: "marked"`},
	} {
		t.Run(name, func(t *testing.T) {
			if tt.config.History != nil {
				tt.config.Directory = t.TempDir()
			}
			r := runtimeNew(t, tt.config)
			src := strings.Replace(subscribedOrders(t), "orders(version: 1)", tt.orders, 1) + view
			_, err := loadFlows(t, r, src)
			ds := ErrorDiagnostics(err)
			if err == nil || len(ds) != 1 || ds[0].Code != CodeSubscribeNoHistory || ds[0].Flow != "view" || ds[0].Step != "in" || !strings.Contains(ds[0].Message, tt.want) || ds[0].Line == 0 {
				t.Fatalf("load: %v\ndiagnostics: %+v", err, ds)
			}
			if len(r.Subscriptions().Live) != 0 {
				t.Error("it became a live subscription")
			}
			// Loaded on its own, the flow is not known to be unrecorded when it
			// is validated; it then does not start.
			if tt.config.History == nil {
				return
			}
			mustLoadFlows(t, r, strings.Replace(subscribedOrders(t), "orders(version: 1)", tt.orders, 1))
			if _, err := loadFlows(t, r, view); err == nil || !strings.Contains(err.Error(), "not recorded") {
				t.Errorf("start beside a flow that is not recorded: %v", err)
			}
		})
	}
	// Marked and recorded: it loads and starts.
	r := runtimeNew(t, ChannelConfig{Directory: t.TempDir(), History: &HistoryConfig{Record: "marked"}})
	src := strings.Replace(subscribedOrders(t), "orders(version: 1)", "orders(history: true)", 1) + view
	if _, err := loadFlows(t, r, src); err != nil {
		t.Error(err)
	}
}

func TestSubscriptionDiagnostics(t *testing.T) {
	orders := `
flow orders {
  message as in
    -> setheader(name: "a", value: "1") as enrich
    -> log as archive
}
`
	prepare := func(t *testing.T, src string) (*ProgramInfo, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "flows.dil")
		if err := os.WriteFile(path, []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
		p, err := preparePath(path)
		if err != nil {
			return nil, err
		}
		return p.Info(), nil
	}
	for name, tt := range map[string]struct {
		source                 string
		code, severity         string
		message, hint, option  string
		noOrders, noDiagnostic bool
	}{
		"fine":           {source: `subscribe:orders/enrich`, noDiagnostic: true},
		"the source":     {source: `subscribe:orders/in(status: "any")`, noDiagnostic: true},
		"by options":     {source: `subscribe(flow: "orders", step: "archive", name: "a.b-c_1")`, noDiagnostic: true},
		"no step":        {source: `subscribe:orders`, code: CodeSubscribeInvalid, severity: SeverityError, message: "subscribe:<flow>/<step>"},
		"no target":      {source: `subscribe`, code: CodeSubscribeInvalid, severity: SeverityError, message: "no step to subscribe to"},
		"both forms":     {source: `subscribe:orders/enrich(flow: "orders", step: "enrich")`, code: CodeSubscribeInvalid, severity: SeverityError, message: "not both"},
		"bad name":       {source: `subscribe:orders/enrich(name: "my view")`, code: CodeSubscribeInvalid, severity: SeverityError, message: "option name", option: "name"},
		"own flow":       {source: `subscribe:view/got`, code: CodeSubscribeInvalid, severity: SeverityError, message: "a step of its own"},
		"unknown step":   {source: `subscribe:orders/enrihc`, code: CodeSubscribeUnknownStep, severity: SeverityError, message: "flow orders has no step enrihc", hint: "did you mean enrich?"},
		"unknown flow":   {source: `subscribe:oders/enrich`, code: CodeSubscribeUnknownFlow, severity: SeverityWarning, message: "flow oders is not in this program", hint: "did you mean orders?"},
		"flow elsewhere": {source: `subscribe:orders/enrich`, noOrders: true, code: CodeSubscribeUnknownFlow, severity: SeverityWarning, message: "not in this program"},
	} {
		t.Run(name, func(t *testing.T) {
			src := orders
			if tt.noOrders {
				src = ""
			}
			src += "flow view {\n  " + tt.source + " as in\n    -> log as got\n}\n"
			info, err := prepare(t, src)
			if err != nil {
				t.Fatal(err)
			}
			var ds []Diagnostic
			for _, d := range info.Diagnostics {
				if strings.HasPrefix(d.Code, "subscribe-") {
					ds = append(ds, d)
				}
			}
			if tt.noDiagnostic {
				if len(ds) != 0 {
					t.Fatalf("diagnostics = %+v", ds)
				}
				return
			}
			if len(ds) != 1 {
				t.Fatalf("diagnostics = %+v, want one", info.Diagnostics)
			}
			d := ds[0]
			if d.Code != tt.code || d.Severity != tt.severity || !strings.Contains(d.Message, tt.message) || d.Hint != tt.hint || d.Option != tt.option ||
				d.Flow != "view" || d.Step != "in" || d.Line == 0 || d.File == "" {
				t.Errorf("diagnostic = %+v", d)
			}
			if _, ok := ExplainDiagnostic(d.Code); !ok {
				t.Errorf("%s is not explained", d.Code)
			}
			// An error keeps the program from loading; a warning does not.
			path := filepath.Join(t.TempDir(), "flows.dil")
			os.WriteFile(path, []byte(src), 0600)
			_, err = LoadProgram(path, nil)
			if (err != nil) != (tt.severity == SeverityError) {
				t.Errorf("load: %v", err)
			}
		})
	}

	// The links of the program: from the step subscribed to, to the subscriber.
	info, err := prepare(t, orders+`
flow view { subscribe:orders/enrich(name: "v") as in -> log as got }
flow alerts { subscribe:orders/archive(status: "failed") as in -> log as got }
flow elsewhere { subscribe:other/x as in -> log as got }
`)
	if err != nil {
		t.Fatal(err)
	}
	want := []FlowLinkInfo{{From: "orders", Step: "enrich", To: "view", Kind: "subscribe"}, {From: "orders", Step: "archive", To: "alerts", Kind: "subscribe", Status: "failed"}}
	if fmt.Sprint(info.Links) != fmt.Sprint(want) {
		t.Errorf("links = %+v, want %+v", info.Links, want)
	}

	// CheckHistory: only when the configuration is known, only for the
	// subscriptions that read the history.
	if ds := info.CheckHistory(&HistoryConfig{}); len(ds) != 0 {
		t.Errorf("with a history: %+v", ds)
	}
	ds := info.CheckHistory(nil)
	if len(ds) != 1 || ds[0].Code != CodeSubscribeNoHistory || ds[0].Flow != "view" || ds[0].Severity != SeverityError || !strings.Contains(ds[0].Message, "a name") || ds[0].Line == 0 {
		t.Errorf("without a history: %+v", ds)
	}
	if n := len(info.Diagnostics); n < 2 || info.Diagnostics[n-1].Code != CodeSubscribeNoHistory {
		t.Errorf("the program's diagnostics = %+v", info.Diagnostics)
	}
}

// TestReplaySubscriptionMarksWhatTheHistoryDidNotKeep: a value larger than
// maxValueBytes is not in the history, so a subscription that reads it
// delivers the message without it, and says which keys are missing. A live
// subscription has the message itself, whole.
func TestReplaySubscriptionMarksWhatTheHistoryDidNotKeep(t *testing.T) {
	r := runtimeNew(t, ChannelConfig{Directory: t.TempDir(), History: &HistoryConfig{MaxValueBytes: 64}})
	view, viewed := collector(t)
	live, lived := collector(t)
	flows := mustLoadFlows(t, r, subscribedOrders(t)+fmt.Sprintf(`
flow view { subscribe:orders/enrich(from: "beginning") as in -> %s as got }
flow live { subscribe:orders/enrich as in -> %s as got }
`, view, live))
	m := flows["orders"].NewMessage()
	m[Body], m["approved"] = strings.Repeat("x", 500), "yes"
	if _, err := flows["orders"].Request(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if got := collected(t, lived); got[Body] != m[Body] || got[stepimpl.SubscriptionIncomplete] != nil {
		t.Errorf("the live subscription got %v", got)
	}
	got := collected(t, viewed)
	if got[Body] != nil || got["enriched"] != "yes" || !strings.Contains(fmt.Sprint(got[stepimpl.SubscriptionIncomplete]), "body") {
		t.Errorf("the subscription that reads the history got %v; want no body, and subscription.incomplete naming it", got)
	}
}
