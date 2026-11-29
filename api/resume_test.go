package api

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dif/internal/history"
	"dif/message"
)

const resumeHop = `
message order { body: "o-1" }

flow producer {
  message:order as in
    -> setheader(name: "customer", value: "c-1") as mark
    -> queue:jobs(delivery: "enqueue") as send
}

flow consumer(resume: true%s) {
  queue:jobs as take
    -> %s as charge
    -> %s as approve
    -> %s as archive
}
`

// resumeSteps registers the steps of resumeHop's consumer: charge counts and
// sets a header and a flow variable, approve does what the test says, and
// archive counts and checks that the header and the variable are there.
func resumeSteps(t *testing.T, approve func(context.Context, Message) (Message, error)) (src string, charged, archived *atomic.Int64) {
	t.Helper()
	charged, archived = &atomic.Int64{}, &atomic.Int64{}
	charge := runtimeStep(t, func(_ context.Context, m Message) (Message, error) {
		charged.Add(1)
		m["charged"] = "yes"
		m.SetVar("receipt", "r-1")
		return m, nil
	})
	gate := runtimeStep(t, approve)
	archive := runtimeStep(t, func(_ context.Context, m Message) (Message, error) {
		if v, _ := m.Var("receipt"); v != "r-1" || m["charged"] != "yes" || m["customer"] != "c-1" || m[message.OriginalBody] != "o-1" {
			return nil, fmt.Errorf("the message is not as charge left it: %v", m)
		}
		archived.Add(1)
		return m, nil
	})
	return fmt.Sprintf(resumeHop, "%s", charge, gate, archive), charged, archived
}

func resumeConfig(dir string) ChannelConfig {
	return ChannelConfig{Directory: dir, History: &HistoryConfig{},
		Queues: map[string]QueueConfig{"jobs": {Durable: true, MaxDeliveries: 3, RetryDelayMS: 1}}}
}

// TestResumeContinuesARedelivery: the first delivery of a message fails at
// "approve", after "charge" ran. The durable queue delivers it again, and the
// flow, which resumes, continues after "charge": that step does not run a
// second time, and the message is as it left it.
func TestResumeContinuesARedelivery(t *testing.T) {
	r := runtimeNew(t, resumeConfig(t.TempDir()))
	var approvals atomic.Int64
	src, charged, archived := resumeSteps(t, func(_ context.Context, m Message) (Message, error) {
		if approvals.Add(1) == 1 {
			return nil, errors.New("not yet")
		}
		return m, nil
	})
	flows, results := historyProgram(t, r, fmt.Sprintf(src, ""))
	m := flows["producer"].NewMessage()
	id := m[message.MessageID].(string)
	runtimeRequest(t, flows["producer"], m)
	failures := 0
	for done := 0; done < 3; done++ { // the producer, the first delivery, the second
		select {
		case o := <-results:
			if o.err != nil {
				failures++
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%d of 3 results within 5s", done)
		}
	}
	if failures != 1 || charged.Load() != 1 || archived.Load() != 1 || approvals.Load() != 2 {
		t.Fatalf("%d failures; charge ran %d times, approve %d times, archive %d times; want charge once, approve twice", failures, charged.Load(), approvals.Load(), archived.Load())
	}

	lines, by := timeline(t, r.History(), id)
	want := []string{
		"producer received in", "producer completed mark", "producer completed send", "producer exchange.completed",
		"consumer received take", "consumer completed charge", "consumer failed approve", "consumer exchange.failed approve",
		"consumer resumed charge", "consumer completed approve", "consumer completed archive", "consumer exchange.completed",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("timeline:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	resumed := by["consumer resumed charge"]
	if resumed.Parent != by["consumer completed charge"].ID || resumed.Link != 0 || resumed.Note != "delivery 2" || !resumed.Snapshot || resumed.Exec != resumed.ID {
		t.Errorf("resumed transition = %+v", resumed)
	}
	if status := r.ChannelStatus(); len(status.Queues) == 0 || status.Queues[0].Waiting+status.Queues[0].InFlight != 0 {
		t.Errorf("the queue still holds the message: %+v", status.Queues)
	}
	if s := flows["consumer"].Status(); s.Completed != 1 || s.Failed != 1 {
		t.Errorf("consumer status = %+v", s)
	}
}

// TestResumeAfterARestart: the runtime goes away while a message is at
// "approve", after "charge" completed and its record was written. A new
// runtime on the same directory gets the message delivered again and
// continues after "charge". When the flow has another version by then, the
// message starts again.
func TestResumeAfterARestart(t *testing.T) {
	t.Run("the same flow", func(t *testing.T) { testResumeAfterARestart(t, ", version: 1", true) })
	t.Run("a flow without a version", func(t *testing.T) { testResumeAfterARestart(t, "", true) })
	t.Run("another version of the flow", func(t *testing.T) { testResumeAfterARestart(t, ", version: 2", false) })
}

func testResumeAfterARestart(t *testing.T, restartedAs string, resumes bool) {
	dir := t.TempDir()
	firstAs := ", version: 1"
	if restartedAs == "" {
		firstAs = ""
	}
	entered, release := make(chan struct{}, 1), make(chan struct{})
	var second atomic.Bool
	src, charged, archived := resumeSteps(t, func(_ context.Context, m Message) (Message, error) {
		if second.Load() {
			return m, nil
		}
		entered <- struct{}{}
		<-release
		return nil, errors.New("the process is gone")
	})

	r := runtimeNew(t, resumeConfig(dir))
	flows, _ := historyProgram(t, r, fmt.Sprintf(src, firstAs))
	m := flows["producer"].NewMessage()
	id := m[message.MessageID].(string)
	runtimeRequest(t, flows["producer"], m)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the message did not get to approve")
	}
	// What a crash leaves: the journal says the message was taken and not
	// acknowledged, and the history has the steps that completed, no end.
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	close(release)
	for _, f := range flows {
		f.Stop()
	}
	if charged.Load() != 1 || archived.Load() != 0 {
		t.Fatalf("before the restart: charged %d, archived %d", charged.Load(), archived.Load())
	}
	beside, err := OpenHistory(dir)
	if err != nil {
		t.Fatal(err)
	}
	if lines, _ := timeline(t, beside, id); strings.Join(lines[4:], ", ") != "consumer received take, consumer completed charge" {
		t.Fatalf("the history after the crash: %v", lines)
	}

	second.Store(true)
	r = runtimeNew(t, resumeConfig(dir))
	_, results := historyProgram(t, r, fmt.Sprintf(src, restartedAs))
	select {
	case o := <-results:
		if o.err != nil {
			t.Fatalf("the redelivery failed: %v", o.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the message was not delivered again")
	}
	lines, by := timeline(t, r.History(), id)
	if !resumes {
		if got := strings.Join(lines[6:], ", "); charged.Load() != 2 || archived.Load() != 1 ||
			got != "consumer received take, consumer completed charge, consumer completed approve, consumer completed archive, consumer exchange.completed" {
			t.Errorf("another version: charge ran %d times, archive %d times; the history after the restart: %s", charged.Load(), archived.Load(), got)
		}
		return
	}
	if charged.Load() != 1 || archived.Load() != 1 {
		t.Errorf("after the restart charge ran %d times and archive %d times; want charge not to run again", charged.Load(), archived.Load())
	}
	if got := strings.Join(lines[4:], ", "); got != "consumer received take, consumer completed charge, consumer resumed charge, consumer completed approve, consumer completed archive, consumer exchange.completed" {
		t.Errorf("the history after the restart: %s", got)
	}
	if resumed := by["consumer resumed charge"]; resumed.Parent != by["consumer completed charge"].ID || resumed.Note != "delivery 2" {
		t.Errorf("resumed transition = %+v", resumed)
	}
}

// TestResumeTwice: a redelivery that resumed and failed again is resumed from
// where it got to itself.
func TestResumeTwice(t *testing.T) {
	r := runtimeNew(t, resumeConfig(t.TempDir()))
	var approvals atomic.Int64
	src, charged, archived := resumeSteps(t, func(_ context.Context, m Message) (Message, error) {
		if approvals.Add(1) < 3 {
			return nil, errors.New("not yet")
		}
		return m, nil
	})
	flows, results := historyProgram(t, r, fmt.Sprintf(src, ""))
	m := flows["producer"].NewMessage()
	id := m[message.MessageID].(string)
	runtimeRequest(t, flows["producer"], m)
	for done := 0; done < 4; done++ { // the producer and three deliveries
		select {
		case <-results:
		case <-time.After(5 * time.Second):
			t.Fatalf("%d of 4 results within 5s", done)
		}
	}
	if charged.Load() != 1 || archived.Load() != 1 || approvals.Load() != 3 {
		t.Errorf("charge ran %d times, approve %d times, archive %d times", charged.Load(), approvals.Load(), archived.Load())
	}
	list, err := r.History().Last(context.Background(), HistoryFilter{MessageID: id, Flow: "consumer", Status: []string{history.StatusResumed}}, 0)
	if err != nil || len(list) != 2 || list[0].Note != "delivery 2" || list[1].Note != "delivery 3" || list[1].Parent != list[0].ID {
		t.Errorf("resumed transitions = %+v, %v; want the third delivery to continue from the state the second resumed in", list, err)
	}
}

// TestResumeNeedsTheHistory: a flow that resumes is refused by a runtime that
// does not record it; without a runtime the option does nothing.
func TestResumeNeedsTheHistory(t *testing.T) {
	src, _, _ := resumeSteps(t, func(_ context.Context, m Message) (Message, error) { return m, nil })
	load := func(c ChannelConfig, options string) error {
		t.Helper()
		r := runtimeNew(t, c)
		path := filepath.Join(t.TempDir(), "flows.dil")
		if err := os.WriteFile(path, []byte(fmt.Sprintf(src, options)), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := r.LoadProgram(path, nil)
		return err
	}
	queues := map[string]QueueConfig{"jobs": {Durable: true}}
	if err := load(ChannelConfig{Directory: t.TempDir(), Queues: queues}, ""); err == nil || !strings.Contains(err.Error(), `flow "consumer": resume: true needs the message history`) || !strings.Contains(err.Error(), "channels.history") {
		t.Errorf("without a history: %v", err)
	}
	if err := load(ChannelConfig{Directory: t.TempDir(), Queues: queues, History: &HistoryConfig{}}, ", history: false"); err == nil || !strings.Contains(err.Error(), "needs the flow to be recorded") {
		t.Errorf("a flow kept out of the history: %v", err)
	}
	if err := load(ChannelConfig{Directory: t.TempDir(), Queues: queues, History: &HistoryConfig{Record: "marked"}}, ""); err == nil || !strings.Contains(err.Error(), "needs the flow to be recorded") {
		t.Errorf("a history of marked flows only: %v", err)
	}
	if err := load(ChannelConfig{Directory: t.TempDir(), Queues: queues, History: &HistoryConfig{Record: "marked"}}, ", history: true"); err != nil {
		t.Errorf("a marked flow: %v", err)
	}
	if err := load(ChannelConfig{Directory: t.TempDir(), Queues: queues, History: &HistoryConfig{}}, ""); err != nil {
		t.Errorf("with a history: %v", err)
	}

	// A single flow, through Runtime.Load.
	one := "flow solo(resume: true) {\n  queue:jobs as take -> passthrough as out\n}\n"
	r := runtimeNew(t, ChannelConfig{Directory: t.TempDir(), Queues: queues})
	if _, err := r.LoadBytes([]byte(one), nil); err == nil || !strings.Contains(err.Error(), "resume: true needs the message history") {
		t.Errorf("Runtime.LoadBytes without a history: %v", err)
	}
	// Without a runtime nothing is delivered again: the option is accepted.
	if _, err := LoadBytes([]byte("flow solo(resume: true) {\n  message:in as in -> passthrough as out\n}\n"), nil); err != nil {
		t.Errorf("without a runtime: %v", err)
	}
}

// TestResumeOptionInEveryFormat: a flow says resume: true in DIL text, JSON,
// YAML and XML alike.
func TestResumeOptionInEveryFormat(t *testing.T) {
	sources := map[string]string{
		"dil":  "flow f(resume: true) {\n  message:in -> passthrough\n}\n",
		"json": `{"dil":{"integrations":{"integration":{"flows":{"flow":{"id":"f","options":{"resume":true},"steps":{"step":[{"uri":"message:in"},{"uri":"passthrough"}]}}}}}}}`,
		"yaml": "dil:\n  integrations:\n    integration:\n      - flows:\n          flow:\n            - id: f\n              options:\n                resume: true\n              steps:\n                step:\n                  - uri: message:in\n                  - uri: passthrough\n",
		"xml":  `<?xml version="1.0" encoding="UTF-8"?>` + "\n<flow id=\"f\">\n  <options><resume>true</resume></options>\n  <step uri=\"message:in\"/>\n  <step uri=\"passthrough\"/>\n</flow>\n",
	}
	for format, src := range sources {
		info, err := InspectBytes([]byte(src))
		if err != nil {
			t.Errorf("%s: %v", format, err)
			continue
		}
		if !info.Resume {
			t.Errorf("%s: resume = false, want true", format)
		}
	}
	if info, err := InspectBytes([]byte("flow f(resume: false) {\n  message:in -> passthrough\n}\n")); err != nil || info.Resume {
		t.Errorf("resume: false: %v, %v", info, err)
	}
	if info, err := InspectBytes([]byte("flow f {\n  message:in -> passthrough\n}\n")); err != nil || info.Resume {
		t.Errorf("without the option: %v, %v", info, err)
	}
	_, err := PrepareProgram(context.Background(), []ProgramSource{{Name: "bad.dil", Data: []byte("flow f(resume: \"maybe\") {\n  message:in -> passthrough\n}\n")}}, ProgramLimits{})
	var de *DiagnosticsError
	if !errors.As(err, &de) || len(de.Diagnostics) != 1 || de.Diagnostics[0].Option != "resume" || de.Diagnostics[0].Line != 1 || strings.Contains(err.Error(), "maybe") {
		t.Errorf("invalid resume option: %v", err)
	}
}
