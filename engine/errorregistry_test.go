package engine

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

func failure(flow, step string, i int) Event {
	return Event{Type: stepdef.EventExchangeFailed, Time: time.Unix(int64(i), 0), FlowID: flow, Step: step,
		MessageID: fmt.Sprint("m", i), Err: &StepError{Step: step, Err: fmt.Errorf("boom %d", i)}}
}

func ids(records []ErrorRecord) string {
	var s []string
	for _, r := range records {
		s = append(s, r.MessageID)
	}
	return strings.Join(s, " ")
}

func TestErrorRegistryKeepsTheLastFailures(t *testing.T) {
	r := NewErrorRegistry(3)
	if got := r.Errors("", 0); got == nil || len(got) != 0 {
		t.Fatalf("empty registry: %v", got)
	}
	r.Observe(failure("a", "x", 1))
	r.Observe(failure("b", "x", 2))
	if got := ids(r.Errors("", 0)); got != "m1 m2" {
		t.Fatalf("before the ring is full: %s", got)
	}
	for i := 3; i <= 7; i++ {
		flow := "a"
		if i%2 == 0 {
			flow = "b"
		}
		r.Observe(failure(flow, "x", i))
	}
	for _, tc := range []struct {
		flow string
		last int
		want string
	}{
		{"", 0, "m5 m6 m7"}, // wrapped around: the oldest are gone
		{"", 2, "m6 m7"},
		{"", 10, "m5 m6 m7"},
		{"a", 0, "m5 m7"},
		{"a", 1, "m7"},
		{"b", 0, "m6"},
		{"c", 0, ""},
	} {
		if got := ids(r.Errors(tc.flow, tc.last)); got != tc.want {
			t.Errorf("Errors(%q, %d) = %s, want %s", tc.flow, tc.last, got, tc.want)
		}
	}
	if NewErrorRegistry(0).size != DefaultErrorRegistrySize {
		t.Error("size 0 is not the default")
	}
}

func TestErrorRecord(t *testing.T) {
	r := NewErrorRegistry(0)
	if !r.Wants(stepdef.EventExchangeFailed) || !r.Wants(stepdef.EventExchangeHandled) || r.Wants(stepdef.EventExchangeCompleted) || r.Wants(stepdef.EventStepFailed) {
		t.Fatal("wants other events than failed and handled exchanges")
	}
	long := strings.Repeat("é", 600)
	when := time.Date(2026, 11, 28, 9, 14, 2, 0, time.UTC)
	r.Observe(Event{Type: stepdef.EventExchangeHandled, Time: when, FlowID: "orders", Step: "charge", MessageID: "m1", CorrelationID: "c1",
		Handler: "catch-1", Attempts: 4, Err: &StepError{Step: "charge", Message: message.New("secret body"), Err: &flowdef.ContractError{Kind: "input", Reason: long}}})
	r.Observe(Event{Type: stepdef.EventExchangeFailed, FlowID: "orders", Err: errors.New("source gone")})
	r.Observe(Event{Type: stepdef.EventExchangeCompleted, FlowID: "orders"})
	got := r.Errors("", 0)
	if len(got) != 2 {
		t.Fatalf("records: %+v", got)
	}
	h := got[0]
	if h.Time != when || h.Flow != "orders" || h.Step != "charge" || h.Class != "*definition.ContractError" || h.Handler != "catch-1" ||
		h.Attempts != 4 || h.Outcome != OutcomeHandled || h.MessageID != "m1" || h.CorrelationID != "c1" {
		t.Errorf("handled: %+v", h)
	}
	if n := len([]rune(h.Error)); n != maxErrorText || !strings.HasSuffix(h.Error, "…") || !strings.HasPrefix(h.Error, "input contract: é") {
		t.Errorf("error text of %d characters: %.40q", n, h.Error)
	}
	if f := got[1]; f.Outcome != OutcomeFailed || f.Step != "" || f.Class != "*errors.errorString" || f.Error != "source gone" || f.Handler != "" {
		t.Errorf("failed: %+v", f)
	}
}

func TestErrorRegistryConcurrently(t *testing.T) {
	r := NewErrorRegistry(100)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				r.Observe(failure(fmt.Sprint("f", g), "x", i))
				if i%50 == 0 {
					r.Errors("", 10)
				}
			}
		}()
	}
	wg.Wait()
	if got := r.Errors("", 0); len(got) != 100 {
		t.Fatalf("%d records, want 100", len(got))
	}
}

func TestObserversFanOut(t *testing.T) {
	if Observers() != nil || Observers(nil, nil) != nil {
		t.Fatal("no observers is not nil")
	}
	one := newRecorder()
	if Observers(nil, one) != Observer(one) {
		t.Fatal("one observer is not itself")
	}
	stops, all := newRecorder(stepdef.EventFlowStopped), newRecorder()
	o := Observers(stops, all)
	if !o.Wants(stepdef.EventFlowStarted) || !o.Wants(stepdef.EventFlowStopped) {
		t.Fatal("wants less than its members")
	}
	o.Observe(Event{Type: stepdef.EventFlowStarted})
	o.Observe(Event{Type: stepdef.EventFlowStopped})
	if all.next(t).Type != stepdef.EventFlowStarted || all.next(t).Type != stepdef.EventFlowStopped {
		t.Fatal("all events")
	}
	if stops.next(t).Type != stepdef.EventFlowStopped {
		t.Fatal("stops")
	}
	stops.none(t)
}

// TestErrorRegistryOfARunner records how a message failed: the handler that
// took it and how often the step was tried.
func TestErrorRegistryOfARunner(t *testing.T) {
	var ran []string
	f := withError(&ran, failOn{}, 2)
	f.ID = "f1"
	reg := NewErrorRegistry(0)
	rec := newRecorder(stepdef.EventExchangeHandled, stepdef.EventExchangeFailed)
	r := started(t, f, nil)
	r.SetObserver(Observers(reg, rec)) // reg records before rec tells the test

	ok := message.New("ok")
	must(t, r.Send(ok))
	fail := message.New("fail")
	fail[message.CorrelationID] = "order-1"
	must(t, r.Send(fail))
	e := rec.next(t)
	if e.Type != stepdef.EventExchangeHandled || e.Handler != "h" || e.Attempts != 3 {
		t.Errorf("event = %+v, want handled by h after 3 tries", e)
	}
	got := reg.Errors("f1", 0)
	if len(got) != 1 || got[0].Step != "x" || got[0].Handler != "h" || got[0].Attempts != 3 || got[0].Outcome != OutcomeHandled ||
		got[0].MessageID != fail[message.MessageID] || got[0].CorrelationID != "order-1" || got[0].Error != "boom" {
		t.Errorf("records = %+v", got)
	}

	// Without a handler, the message fails after one try.
	f2 := withError(&ran, failOn{}, 0)
	f2.ID, f2.Error = "f2", nil
	r2 := started(t, f2, nil)
	r2.SetObserver(reg)
	must(t, r2.Send(message.New("fail")))
	for deadline := time.Now().Add(time.Second); len(reg.Errors("f2", 0)) == 0 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
	}
	if got := reg.Errors("f2", 0); len(got) != 1 || got[0].Handler != "" || got[0].Attempts != 1 || got[0].Outcome != OutcomeFailed {
		t.Errorf("records = %+v", got)
	}
}
