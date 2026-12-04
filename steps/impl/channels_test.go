package impl

import (
	"errors"
	"testing"

	flowdef "dif/flows/definition"
	"dif/internal/channels"
	stepdef "dif/steps/definition"
)

// A step that needs the runtime of its flow fails when it is made without
// one, rather than using channels shared by the whole process; with the
// runtime the same step is made.
func TestStepsWithoutRuntimeFail(t *testing.T) {
	identity := map[string]any{"serverIdentityFile": testIdentity, "serverIdentityPassword": testPassword}
	trust := map[string]any{"trustStoreFile": testTrustStore, "trustStorePassword": testPassword}
	for _, tc := range []struct {
		kind, uri string
		options   map[string]any
	}{
		{stepdef.Source, "queue:q", nil},
		{stepdef.Action, "queue:q", nil},
		{stepdef.Source, "topic:t", nil},
		{stepdef.Action, "topic:t", nil},
		{stepdef.Source, "flowlink", map[string]any{"flowId": "f"}},
		{stepdef.Sink, "deadletter", nil},
		{stepdef.Action, "request:jobs", map[string]any{"replyTo": "results"}},
		{stepdef.Source, "reply:results", nil},
		{stepdef.Sink, "reply", nil},
		{stepdef.Source, "event:exchange.failed", nil},
		{stepdef.Action, "setcookie", map[string]any{"name": "a", "value": "1", "domain": "x.io"}},
		{stepdef.Action, "removecookie", map[string]any{"name": "a", "domain": "x.io"}},
		{stepdef.Action, "https://x.io/a", trust},
		{stepdef.Source, "https://localhost/x", identity},
	} {
		n := func() *flowdef.Node { return &flowdef.Node{ID: "n", Kind: tc.kind, URI: tc.uri, Options: tc.options} }
		if _, err := steps.Processor(n()); !errors.Is(err, errNoRuntime) {
			t.Errorf("%s %s without a runtime: err = %v, want %v", tc.kind, tc.uri, err, errNoRuntime)
		}
		if _, err := steps.ProcessorWithParams(n(), testBindings(t)); err != nil {
			t.Errorf("%s %s with a runtime: %v", tc.kind, tc.uri, err)
		}
	}
}

// Two runtimes share no queue and no topic.
func TestChannelsArePerRuntime(t *testing.T) {
	mine := testChannels(t)
	theirs, err := NewChannels(channels.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { theirs.Close() })
	if mine.queue("q") == theirs.queue("q") || mine.queue("q").core == theirs.queue("q").core {
		t.Error("the runtimes share queue q")
	}
	if mine.topic("t") == theirs.topic("t") {
		t.Error("the runtimes share topic t")
	}
	if mine.cookies == theirs.cookies || mine.https == theirs.https {
		t.Error("the runtimes share their cookies or https listeners")
	}
}
