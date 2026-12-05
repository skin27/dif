package cli

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"dif/api"
	"dif/engine"
	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

// blockingStep holds every message until release is closed, whatever its
// context says; entered gets a signal when a message arrives.
type blockingStep struct{ entered, release chan struct{} }

func (s blockingStep) Process(_ context.Context, m message.Message) (message.Message, error) {
	s.entered <- struct{}{}
	<-s.release
	return m, nil
}

// failedSource fails at once; the flow goes on without it.
type failedSource struct{}

func (failedSource) Run(context.Context, stepdef.Emit) error { return errors.New("cannot listen") }

func shutdownRunner(id string, src stepdef.SourceProcessor, step stepdef.Processor) *engine.Runner {
	next := &flowdef.Node{ID: "step", Kind: flowdef.Action, Processor: step}
	return engine.NewRunner(&flowdef.Flow{ID: id, Source: &flowdef.Node{ID: "source", Kind: flowdef.Source, Processor: src, Next: []*flowdef.Node{next}}}, nil)
}

type passStep struct{}

func (passStep) Process(_ context.Context, m message.Message) (message.Message, error) { return m, nil }

func TestShutdownFlowsNamesTheFlowsThatDidNotStop(t *testing.T) {
	eng := api.NewEngine()
	stuck := blockingStep{make(chan struct{}, 1), make(chan struct{})}
	defer close(stuck.release)
	for _, r := range []*engine.Runner{
		shutdownRunner("fine", nil, passStep{}),
		shutdownRunner("stuck", nil, stuck),
		shutdownRunner("broken", failedSource{}, passStep{}),
	} {
		if err := eng.Add(r); err != nil {
			t.Fatal(err)
		}
		if err := r.Start(); err != nil {
			t.Fatal(err)
		}
	}
	r, _ := eng.GetFlow("stuck")
	if err := r.Send(message.New("held")); err != nil {
		t.Fatal(err)
	}
	<-stuck.entered
	broken, _ := eng.GetFlow("broken")
	<-broken.SourceDone()

	began := time.Now()
	srcErrs, late := shutdownFlows(eng, 100*time.Millisecond)
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("shutdown took %s with a 100ms bound", took)
	}
	if !reflect.DeepEqual(late, []string{"stuck"}) {
		t.Errorf("late = %v, want [stuck]", late)
	}
	if len(srcErrs) != 1 || srcErrs[0].Error() != "flow broken: cannot listen" {
		t.Errorf("source errors = %v, want flow broken: cannot listen", srcErrs)
	}
}

func TestShutdownFlowsWithoutRunningFlows(t *testing.T) {
	eng := api.NewEngine()
	if err := eng.Add(shutdownRunner("idle", nil, passStep{})); err != nil {
		t.Fatal(err)
	}
	if srcErrs, late := shutdownFlows(eng, time.Second); srcErrs != nil || late != nil {
		t.Errorf("shutdown = %v, %v; want nothing", srcErrs, late)
	}
}
