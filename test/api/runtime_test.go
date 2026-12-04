package api_test

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"dif/api"
	"dif/keystore"
)

// flowDoc is a DIL document of one flow whose steps follow each other.
func flowDoc(t *testing.T, id string, steps ...map[string]any) []byte {
	t.Helper()
	for i, s := range steps {
		var links []map[string]any
		if i > 0 {
			links = append(links, map[string]any{"id": s["id"], "bound": "in"})
		}
		if i < len(steps)-1 {
			links = append(links, map[string]any{"id": steps[i+1]["id"], "bound": "out"})
		}
		s["links"] = map[string]any{"link": links}
	}
	data, err := json.Marshal(map[string]any{"dil": map[string]any{"integrations": map[string]any{"integration": map[string]any{
		"flows": map[string]any{"flow": map[string]any{"id": id, "steps": map[string]any{"step": steps}}},
	}}}})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func newRuntime(t *testing.T) *api.Runtime {
	t.Helper()
	rt, err := api.NewRuntime(api.ChannelConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close() })
	return rt
}

// startFlow loads data into rt and starts it; its messages go to the channel.
func startFlow(t *testing.T, rt *api.Runtime, data []byte) (*api.Flow, chan *api.Result) {
	t.Helper()
	results := make(chan *api.Result, 10)
	f, err := rt.LoadBytes(data, func(res *api.Result, err error) {
		if err != nil {
			t.Error(err)
			return
		}
		results <- res
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Stop() })
	return f, results
}

func request(t *testing.T, f *api.Flow) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := f.Request(ctx, f.NewMessage()); err != nil {
		t.Fatal(err)
	}
}

// A cookie a flow of one runtime sets goes with the calls of that runtime's
// flows only.
func TestRuntimesDoNotShareCookies(t *testing.T) {
	cert, err := keystore.LoadIdentity("../../keystore/testdata/server-identity.p12", "changeit")
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 2)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _ := r.Cookie("session")
		if c == nil {
			got <- ""
			return
		}
		got <- c.Value
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	call := func(id string) map[string]any {
		return map[string]any{"id": id, "type": "sink", "uri": srv.URL + "/x", "options": map[string]any{
			"httpMethod": "GET", "trustStoreFile": "../../keystore/testdata/truststore.p12", "trustStorePassword": "changeit"}}
	}
	mine, theirs := newRuntime(t), newRuntime(t)
	withCookie, _ := startFlow(t, mine, flowDoc(t, "with-cookie",
		map[string]any{"id": "in", "type": "source", "uri": "message:in"},
		map[string]any{"id": "cookie", "type": "action", "uri": "setcookie", "options": map[string]any{
			"name": "session", "value": "mine", "domain": "127.0.0.1", "isSecure": true}},
		call("call"),
	))
	without, _ := startFlow(t, theirs, flowDoc(t, "without-cookie",
		map[string]any{"id": "in", "type": "source", "uri": "message:in"},
		call("call"),
	))

	request(t, withCookie)
	if v := <-got; v != "mine" {
		t.Errorf("runtime that set it: cookie = %q, want mine", v)
	}
	request(t, without)
	if v := <-got; v != "" {
		t.Errorf("other runtime: cookie = %q, want none", v)
	}
}

// A message put on a queue or published to a topic in one runtime reaches
// the flows of that runtime only.
func TestRuntimesDoNotShareQueuesOrTopics(t *testing.T) {
	for _, channel := range []string{"queue", "topic"} {
		t.Run(channel, func(t *testing.T) {
			mine, theirs := newRuntime(t), newRuntime(t)
			consumer := func(id string) []byte {
				return flowDoc(t, id,
					map[string]any{"id": "in", "type": "source", "uri": channel + ":jobs"},
					map[string]any{"id": "out", "type": "sink", "uri": "passthrough"},
				)
			}
			_, mineGot := startFlow(t, mine, consumer("mine"))
			_, theirsGot := startFlow(t, theirs, consumer("theirs"))
			producer, _ := startFlow(t, mine, flowDoc(t, "producer",
				map[string]any{"id": "in", "type": "source", "uri": "message:in"},
				map[string]any{"id": "out", "type": "sink", "uri": channel + ":jobs"},
			))

			const n = 5
			for range n {
				request(t, producer)
			}
			for i := range n {
				select {
				case <-mineGot:
				case <-time.After(3 * time.Second):
					t.Fatalf("the runtime's own consumer got %d of %d messages", i, n)
				}
			}
			select {
			case res := <-theirsGot:
				t.Errorf("the other runtime's consumer got %v", res.Message)
			case <-time.After(100 * time.Millisecond):
			}
		})
	}
}
