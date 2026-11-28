package engine

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

type orderedSource struct {
	id         string
	channel    string
	startLog   *[]string
	stopLog    *[]string
	mu         *sync.Mutex
	failStart  bool
	onStart    func()
	onStopWait func()
}

func (s *orderedSource) LocalChannel() string { return s.channel }

func (s *orderedSource) Run(ctx context.Context, emit stepdef.Emit) error {
	return s.RunReady(ctx, emit, func() {})
}

func (s *orderedSource) RunReady(ctx context.Context, _ stepdef.Emit, ready func()) error {
	if s.mu != nil && s.startLog != nil {
		s.mu.Lock()
		*s.startLog = append(*s.startLog, s.id)
		s.mu.Unlock()
	}
	if s.failStart {
		return errors.New("boom startup")
	}
	if s.onStart != nil {
		s.onStart()
	}
	ready()
	<-ctx.Done()
	if s.onStopWait != nil {
		s.onStopWait()
	}
	if s.mu != nil && s.stopLog != nil {
		s.mu.Lock()
		*s.stopLog = append(*s.stopLog, s.id)
		s.mu.Unlock()
	}
	return nil
}

type externalOrderedSource struct {
	id         string
	startLog   *[]string
	stopLog    *[]string
	mu         *sync.Mutex
	failStart  bool
	onStopWait func()
}

func (s *externalOrderedSource) Run(ctx context.Context, emit stepdef.Emit) error {
	return s.RunReady(ctx, emit, func() {})
}

func (s *externalOrderedSource) RunReady(ctx context.Context, _ stepdef.Emit, ready func()) error {
	if s.mu != nil && s.startLog != nil {
		s.mu.Lock()
		*s.startLog = append(*s.startLog, s.id)
		s.mu.Unlock()
	}
	if s.failStart {
		return errors.New("boom external startup")
	}
	ready()
	<-ctx.Done()
	if s.onStopWait != nil {
		s.onStopWait()
	}
	if s.mu != nil && s.stopLog != nil {
		s.mu.Lock()
		*s.stopLog = append(*s.stopLog, s.id)
		s.mu.Unlock()
	}
	return nil
}

type targetProducerAction struct {
	targets []string
	fn      func(context.Context, message.Message) (message.Message, error)
}

func (a targetProducerAction) LocalTargets() []string { return a.targets }
func (a targetProducerAction) Process(ctx context.Context, m message.Message) (message.Message, error) {
	if a.fn != nil {
		return a.fn(ctx, m)
	}
	return m, nil
}

func makeGroupFlow(id, group string, src stepdef.Processor, action stepdef.Processor) *flowdef.Flow {
	f := &flowdef.Flow{ID: id, Integration: group}
	s := &flowdef.Node{ID: id + "-src", Kind: flowdef.Source, URI: "test", Processor: src, Flow: f}
	if action != nil {
		a := &flowdef.Node{ID: id + "-act", Kind: flowdef.Action, URI: "test", Processor: action, Flow: f}
		s.Next = []*flowdef.Node{a}
	}
	f.Source = s
	return f
}

func TestEngineGroupLifecycleAndOrdering(t *testing.T) {
	var mu sync.Mutex
	var starts, stops []string

	extSrc := &externalOrderedSource{id: "intake", startLog: &starts, stopLog: &stops, mu: &mu}
	midSrc := &orderedSource{id: "enrich", channel: "queue:orders.v1", startLog: &starts, stopLog: &stops, mu: &mu}
	endSrc := &orderedSource{id: "fulfill", channel: "queue:flowlink:fulfill", startLog: &starts, stopLog: &stops, mu: &mu}

	rIntake := NewRunner(makeGroupFlow("intake", "orders", extSrc, targetProducerAction{targets: []string{"queue:orders.v1"}}), nil)
	rEnrich := NewRunner(makeGroupFlow("enrich", "orders", midSrc, targetProducerAction{targets: []string{"queue:flowlink:fulfill"}}), nil)
	rFulfill := NewRunner(makeGroupFlow("fulfill", "orders", endSrc, nil), nil)
	rOther := NewRunner(makeGroupFlow("solo", "", nil, nil), nil)

	eng := New()
	if err := eng.AddAll([]*Runner{rIntake, rEnrich, rFulfill, rOther}); err != nil {
		t.Fatal(err)
	}

	if rIntake.Group() != "orders" || rOther.Group() != "" {
		t.Fatalf("groups: intake=%q solo=%q", rIntake.Group(), rOther.Group())
	}

	// ListGroups excludes ungrouped flows.
	groups := eng.ListGroups()
	if len(groups) != 1 || groups[0].Group != "orders" || groups[0].Flows != 3 || groups[0].Stopped != 3 {
		t.Fatalf("ListGroups = %+v", groups)
	}

	// Unknown group returns GroupNotFoundError with suggestion.
	if err := eng.StartGroupByID(context.Background(), "ordrs"); err == nil {
		t.Fatal("expected error for unknown group")
	} else {
		var nf *GroupNotFoundError
		if !errors.As(err, &nf) || !slices.Contains(nf.Suggestions, "orders") {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	// StartGroupByID starts internal consumers before external producers.
	if err := eng.StartGroupByID(context.Background(), "orders"); err != nil {
		t.Fatalf("StartGroupByID: %v", err)
	}
	if len(starts) != 3 || starts[2] != "intake" {
		t.Fatalf("start order = %v, want consumers before intake", starts)
	}
	if groups := eng.ListGroups(); groups[0].Started != 3 || groups[0].Stopped != 0 {
		t.Fatalf("ListGroups after start = %+v", groups)
	}

	// Starting an already started group fails.
	if err := eng.StartGroupByID(context.Background(), "orders"); err == nil {
		t.Fatal("expected error starting already-started group")
	}

	// PauseGroup and ResumeGroup.
	if err := eng.PauseGroup("orders"); err != nil {
		t.Fatalf("PauseGroup: %v", err)
	}
	if groups := eng.ListGroups(); groups[0].Paused != 3 || groups[0].Started != 0 {
		t.Fatalf("ListGroups after pause = %+v", groups)
	}
	if err := eng.ResumeGroup("orders"); err != nil {
		t.Fatalf("ResumeGroup: %v", err)
	}
	if groups := eng.ListGroups(); groups[0].Started != 3 || groups[0].Paused != 0 {
		t.Fatalf("ListGroups after resume = %+v", groups)
	}

	// StopGroup stops external producer first, then upstream consumer enrich, then downstream consumer fulfill.
	if err := eng.StopGroup("orders"); err != nil {
		t.Fatalf("StopGroup: %v", err)
	}
	if want := []string{"intake", "enrich", "fulfill"}; !slices.Equal(stops, want) {
		t.Fatalf("stop order = %v, want %v", stops, want)
	}
	if groups := eng.ListGroups(); groups[0].Stopped != 3 {
		t.Fatalf("ListGroups after stop = %+v", groups)
	}
}

func TestStartGroupByIDRollbackOnFailure(t *testing.T) {
	goodConsumer := &orderedSource{id: "consumer", channel: "queue:work"}
	badProducer := &externalOrderedSource{id: "producer", failStart: true}

	rConsumer := NewRunner(makeGroupFlow("consumer", "batch", goodConsumer, nil), nil)
	rProducer := NewRunner(makeGroupFlow("producer", "batch", badProducer, nil), nil)

	eng := New()
	if err := eng.AddAll([]*Runner{rConsumer, rProducer}); err != nil {
		t.Fatal(err)
	}
	if err := eng.StartGroupByID(context.Background(), "batch"); err == nil {
		t.Fatal("expected startup failure")
	}
	// Rollback must leave both flows stopped.
	if rConsumer.State() != Stopped || rProducer.State() != Stopped {
		t.Fatalf("states after failed start: consumer=%s producer=%s", rConsumer.State(), rProducer.State())
	}
}

func TestForceStopGroupAbortsBlockedWork(t *testing.T) {
	entered := make(chan struct{})
	blockingAction := targetProducerAction{
		fn: func(ctx context.Context, m message.Message) (message.Message, error) {
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	r := NewRunner(makeGroupFlow("slow", "jobs", nil, blockingAction), nil)
	eng := New()
	if err := eng.Add(r); err != nil {
		t.Fatal(err)
	}
	if err := eng.StartGroupByID(context.Background(), "jobs"); err != nil {
		t.Fatal(err)
	}
	go func() { _ = r.Send(message.New("x")) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("message did not enter action")
	}
	if err := eng.ForceStopGroup("jobs"); err != nil {
		t.Fatalf("ForceStopGroup: %v", err)
	}
	if r.State() != Stopped {
		t.Fatalf("state = %s, want stopped", r.State())
	}
}

func TestErrorRegistryGroupFilter(t *testing.T) {
	reg := NewErrorRegistry(10)
	failAct := targetProducerAction{
		fn: func(context.Context, message.Message) (message.Message, error) {
			return nil, errors.New("bad input")
		},
	}
	rOrders := NewRunner(makeGroupFlow("intake", "orders", nil, failAct), nil)
	rBilling := NewRunner(makeGroupFlow("invoice", "billing", nil, failAct), nil)
	rSolo := NewRunner(makeGroupFlow("solo", "", nil, failAct), nil)
	for _, r := range []*Runner{rOrders, rBilling, rSolo} {
		r.SetObserver(reg)
		if err := r.Start(); err != nil {
			t.Fatal(err)
		}
		defer r.Stop()
		_, _ = r.Request(context.Background(), message.New("x"))
	}
	// Wait briefly for observer to record all three exchanges.
	for deadline := time.Now().Add(2 * time.Second); len(reg.Errors("", 0)) < 3 && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
	}

	ordersErrs := reg.ErrorsByGroup("orders", 0)
	if len(ordersErrs) != 1 || ordersErrs[0].Flow != "intake" || ordersErrs[0].Group != "orders" {
		t.Fatalf("ErrorsByGroup(orders) = %+v", ordersErrs)
	}
	billingErrs := reg.ErrorsByGroup("billing", 0)
	if len(billingErrs) != 1 || billingErrs[0].Flow != "invoice" || billingErrs[0].Group != "billing" {
		t.Fatalf("ErrorsByGroup(billing) = %+v", billingErrs)
	}
	if all := reg.ErrorsByGroup("", 2); len(all) != 2 {
		t.Fatalf("ErrorsByGroup('', 2) = %+v", all)
	}
	if none := reg.ErrorsByGroup("missing", 0); len(none) != 0 {
		t.Fatalf("ErrorsByGroup(missing) = %+v", none)
	}
}
