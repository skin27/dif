package impl

import (
	"slices"
	"testing"

	flowdef "dif/flows/definition"
	stepdef "dif/steps/definition"
)

// TestStepChannelsMatchProcessors holds stepChannels to the processors: what
// the table says of a step from its options is what the constructed processor
// reports through LocalChannel and LocalTargets, which the engine reads
// (engine.Runner.LocalChannels).
func TestStepChannelsMatchProcessors(t *testing.T) {
	covered := map[string]bool{}
	for _, tc := range []struct {
		entry, kind, uri string
		options          map[string]any
	}{
		{"queue/source", stepdef.Source, "queue:drift.in", nil},
		{"queue/source", stepdef.Source, "queue", map[string]any{"path": "drift.by-option"}},
		{"queue/action", stepdef.Action, "queue:drift.out", nil},
		{"queue/action", stepdef.Action, "queue:drift.out", map[string]any{"delivery": "enqueue"}},
		{"queue/action", stepdef.Action, "queue", map[string]any{"targetQueueId": "drift.legacy"}},
		{"queue/action", stepdef.Action, "queue:drift.both", map[string]any{"targetQueueId": "drift.both"}},
		{"queue/action", stepdef.Sink, "queue:drift.sink", nil}, // a sink takes the action
		{"topic/source", stepdef.Source, "topic:drift.topic", nil},
		{"topic/action", stepdef.Action, "topic:drift.topic", nil},
		{"topic/action", stepdef.Sink, "topic:drift.topic", nil},
		{"request/action", stepdef.Action, "request:drift.jobs", map[string]any{"replyTo": "drift.results"}},
		{"request/action", stepdef.Sink, "request:drift.jobs", map[string]any{"replyTo": "drift.results", "requestTimeout": 5}},
		{"reply/source", stepdef.Source, "reply:drift.results", nil},
		{"reply/source", stepdef.Source, "reply:drift.results", map[string]any{"unmatchedQueue": "drift.lost"}},
		{"deadletter/sink", stepdef.Sink, "deadletter", nil}, // the default queue
		{"deadletter/sink", stepdef.Sink, "deadletter", map[string]any{"deadLetterQueue": "drift.dead"}},
	} {
		covered[tc.entry] = true
		n := &flowdef.Node{ID: "n", Kind: tc.kind, URI: tc.uri, Options: tc.options}
		p, err := steps.ProcessorWithParams(n, testBindings(t))
		if err != nil {
			t.Errorf("%s %s %v: %v", tc.kind, tc.uri, tc.options, err)
			continue
		}
		var wantIn string
		var wantOuts []string
		if s, ok := p.(stepdef.InternalSourceProcessor); ok {
			wantIn = s.LocalChannel()
		}
		if s, ok := p.(stepdef.LocalProducer); ok {
			wantOuts = s.LocalTargets()
		}
		if wantIn == "" && len(wantOuts) == 0 {
			t.Errorf("%s %s: the processor reports no channel", tc.kind, tc.uri)
		}
		in, outs := steps.Channels(n)
		if in != wantIn || !slices.Equal(outs, wantOuts) {
			t.Errorf("%s %s %v: channels %q %q, but the processor reports %q %q", tc.kind, tc.uri, tc.options, in, outs, wantIn, wantOuts)
		}
	}
	registered := map[string]bool{}
	for _, s := range steps.Steps() {
		registered[s.Name+"/"+s.Kind] = true
	}
	for entry := range stepChannels {
		if !registered[entry] {
			t.Errorf("stepChannels has %s, which is no registered step", entry)
		}
		if !covered[entry] {
			t.Errorf("stepChannels has %s, which this test does not hold to its processor", entry)
		}
	}
}

// A step whose options name no channel its constructor takes has none, and
// neither has a step that is no channel step.
func TestStepChannelsOfNoChannel(t *testing.T) {
	for _, tc := range []struct {
		kind, uri string
		options   map[string]any
		built     bool // the processor can be constructed
	}{
		{stepdef.Source, "queue", map[string]any{"path": ""}, false},
		{stepdef.Action, "queue", nil, false},
		{stepdef.Action, "queue", map[string]any{"targetQueueId": ""}, false},
		{stepdef.Source, "topic", map[string]any{"path": ""}, false},
		{stepdef.Action, "request:drift.same", map[string]any{"replyTo": "drift.same"}, false},
		{stepdef.Source, "reply:drift.same", map[string]any{"unmatchedQueue": "drift.same"}, false},
		{stepdef.Sink, "deadletter", map[string]any{"deadLetterQueue": ""}, false},
		{stepdef.Action, "queue:drift.out", map[string]any{"delivery": "sometimes"}, false}, // options that are not valid
		{stepdef.Action, "passthrough", nil, true},
		{stepdef.Sink, "reply", nil, true}, // the queue is in the message
		{stepdef.Action, "nosuchstep", nil, false},
	} {
		n := &flowdef.Node{ID: "n", Kind: tc.kind, URI: tc.uri, Options: tc.options}
		if _, err := steps.ProcessorWithParams(n, testBindings(t)); (err == nil) != tc.built {
			t.Errorf("%s %s %v: constructed: %v", tc.kind, tc.uri, tc.options, err)
		}
		if in, outs := steps.Channels(n); in != "" || len(outs) != 0 {
			t.Errorf("%s %s %v: channels %q %q, want none", tc.kind, tc.uri, tc.options, in, outs)
		}
	}
}
