// Package trace_test plays AIF's Trace mode against a running DIF service
// over real HTTP, on the monitoring listener, with a message history and both
// the replay and the inspect token: a message fails, a tail of
// /history?after= sees it, AIF reads its timeline and the failed step's input
// and output, replays that state with a corrected header (a dry run, then for
// real), and sees the replay in the tail and in the timeline of the message.
// It decodes the answers into what AIF reads of them, and uses only the
// exported API.
package trace_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"dif/api"
	"dif/internal/service"
)

// The tokens, dummies; the inspect token is at least 32 bytes.
var (
	inspectToken = "contract-inspect-token-" + strings.Repeat("0123456789", 3)
	replayToken  = "contract-replay-token"
)

// orders is a flow of one order that fails at "approve" until a replay sets
// the header it checks.
const orders = `flow orders(version: 1) {
  timer:orders(period: 10, repeatCount: 1) as in
    -> setheader(name: "orderId", value: "order-${body}") as key
    -> simplevalidator(expression: "${header.approved} == 'yes'") as approve
    -> log as archive
}
`

// transition is what AIF reads of a transition.
type transition struct {
	ID        string `json:"id"`
	Parent    string `json:"parent"`
	Exec      string `json:"exec"`
	MessageID string `json:"messageId"`
	Flow      string `json:"flow"`
	Step      string `json:"step"`
	Status    string `json:"status"`
	Error     string `json:"error"`
	Position  string `json:"position"`
	Next      string `json:"next"`
}

func (t transition) String() string { return t.Step + " " + t.Status }

// page is a page of /history?after=.
type page struct {
	Transitions []transition `json:"transitions"`
	Next        string       `json:"next"`
	More        bool         `json:"more"`
}

// timeline is an answer of /inspect/timeline.
type timeline struct {
	Transitions []transition `json:"transitions"`
	Truncated   bool         `json:"truncated"`
}

// side is a state of an answer of /inspect/states/{id}.
type side struct {
	State      string      `json:"state"`
	Transition *transition `json:"transition"`
	Message    *struct {
		Headers    map[string]any `json:"headers"`
		Body       any            `json:"body"`
		BodyType   string         `json:"bodyType"`
		Masked     []string       `json:"masked"`
		Incomplete []string       `json:"incomplete"`
		Truncated  []any          `json:"truncated"`
	} `json:"message"`
	Error string `json:"error"`
}

// aif is the client: the monitor's address, and every answer it read.
type aif struct {
	t    *testing.T
	base string
}

// call sends a request with the bearer token (none when "") and returns the
// status and body. No answer may hold what a transition changed, nor a
// metadata key.
func (c *aif) call(method, path, token string, body any) (int, []byte) {
	c.t.Helper()
	var in io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			c.t.Fatal(err)
		}
		in = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, c.base+path, in)
	if err != nil {
		c.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	if bytes.Contains(data, []byte(`"changes"`)) || bytes.Contains(data, []byte("metadata.")) {
		c.t.Errorf("%s %s holds changes or metadata: %s", method, path, data)
	}
	return res.StatusCode, data
}

// read sends a request that must answer 200 and decodes its JSON into v.
func (c *aif) read(method, path, token string, body, v any) {
	c.t.Helper()
	status, data := c.call(method, path, token, body)
	if status != http.StatusOK {
		c.t.Fatalf("%s %s = %d %s", method, path, status, data)
	}
	if err := json.Unmarshal(data, v); err != nil {
		c.t.Fatalf("%s %s: %v: %s", method, path, err, data)
	}
}

// tail pages /history?after= from cursor, two transitions a page, until done
// holds for what it collected, and returns that and the cursor to go on at.
// It asks again at once while a page says more, and waits a little when not.
func (c *aif) tail(cursor string, done func([]transition) bool) ([]transition, string) {
	c.t.Helper()
	var got []transition
	deadline := time.Now().Add(15 * time.Second)
	for !done(got) {
		if time.Now().After(deadline) {
			c.t.Fatalf("the tail did not get there: %v", got)
		}
		var p page
		c.read(http.MethodGet, "/history?limit=2&after="+url.QueryEscape(cursor), "", nil, &p)
		if p.Next == "" || len(p.Transitions) > 2 {
			c.t.Fatalf("page = %+v", p)
		}
		got = append(got, p.Transitions...)
		cursor = p.Next
		if !p.More {
			time.Sleep(20 * time.Millisecond)
		}
	}
	return got, cursor
}

// ended returns a done of tail: a transition of message id with status, in an
// execution other than those of not.
func ended(id, status string, not ...string) func([]transition) bool {
	return func(list []transition) bool {
		return slices.ContainsFunc(list, func(t transition) bool {
			return t.MessageID == id && t.Status == status && !slices.Contains(not, t.Exec)
		})
	}
}

// startService runs orders with a history, both tokens and a monitoring
// listener on a free port until the test ends, and returns the client.
func startService(t *testing.T) *aif {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "orders.dil")
	if err := os.WriteFile(path, []byte(orders), 0600); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{service.ReplayTokenEnv, service.InspectTokenEnv} {
		t.Setenv(v+"_FILE", "")
		os.Unsetenv(v + "_FILE")
	}
	t.Setenv(service.ReplayTokenEnv, replayToken)
	t.Setenv(service.InspectTokenEnv, inspectToken)
	o, err := service.ParseOptions([]string{"--file", path, "--monitor-address", "127.0.0.1:0", "--shutdown-timeout=2s"}, func(string) string { return "" }, false)
	if err != nil {
		t.Fatal(err)
	}
	o.Channels = &api.ChannelConfig{Directory: filepath.Join(dir, "channels"), History: &api.HistoryConfig{}}
	s := service.New(o, io.Discard)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the service did not stop")
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for s.MonitorAddr() == nil {
		select {
		case err := <-done:
			t.Fatalf("Run ended: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the monitoring listener did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return &aif{t: t, base: "http://" + s.MonitorAddr().String()}
}

func TestTraceContract(t *testing.T) {
	c := startService(t)

	// A message fails; the tail sees its transitions up to the end of its
	// exchange, each once and in log order.
	first, cursor := c.tail("start", func(list []transition) bool {
		return slices.ContainsFunc(list, func(t transition) bool { return t.Status == "exchange.failed" })
	})
	if got := names(first); got != "in received, key completed, approve failed, approve exchange.failed" {
		t.Fatalf("the tail = %s", got)
	}
	for i, tr := range first {
		if tr.Exec != first[0].ID || tr.MessageID != first[0].MessageID || tr.Flow != "orders" || i > 0 && tr.Position != first[i-1].Next {
			t.Errorf("transition %d = %+v", i, tr)
		}
	}
	exec, messageID := first[0].ID, first[0].MessageID
	failed := first[2]
	if failed.Error == "" || failed.Parent != first[1].ID {
		t.Errorf("the failed step = %+v", failed)
	}

	// Each token opens its own routes only.
	for _, tc := range []struct{ method, path, token string }{
		{http.MethodGet, "/inspect/timeline?exec=" + exec, ""},
		{http.MethodGet, "/inspect/timeline?exec=" + exec, replayToken},
		{http.MethodGet, "/inspect/states/" + failed.ID, replayToken},
		{http.MethodPost, "/replay", inspectToken},
	} {
		if status, data := c.call(tc.method, tc.path, tc.token, map[string]any{"state": failed.ID, "dryRun": true}); status != http.StatusUnauthorized {
			t.Errorf("%s %s with the wrong token = %d %s", tc.method, tc.path, status, data)
		}
	}

	// The timeline of the execution is what the tail saw of it.
	var tl timeline
	c.read(http.MethodGet, "/inspect/timeline?exec="+url.QueryEscape(exec), inspectToken, nil, &tl)
	if tl.Truncated || !slices.Equal(ids(tl.Transitions), ids(first)) {
		t.Errorf("timeline of %s = %s, truncated %v; the tail saw %s", exec, names(tl.Transitions), tl.Truncated, names(first))
	}

	// The failed step, with its input: the message as it failed, and as
	// "key" left it.
	var state struct {
		side
		Parent *side `json:"parent"`
	}
	c.read(http.MethodGet, "/inspect/states/"+failed.ID+"?parent=true", inspectToken, nil, &state)
	m := state.Message
	if state.State != failed.ID || state.Transition == nil || state.Transition.Status != "failed" || state.Transition.Step != "approve" || m == nil {
		t.Fatalf("the failed state = %+v", state.side)
	}
	orderID, _ := m.Headers["orderId"].(string)
	if !strings.HasPrefix(orderID, "order-") || m.Headers["approved"] != nil || m.BodyType == "" ||
		m.Masked == nil || m.Incomplete == nil || len(m.Incomplete) != 0 || m.Truncated == nil {
		t.Errorf("the message as it failed = %+v", m)
	}
	if p := state.Parent; p == nil || p.State != failed.Parent || p.Transition == nil || p.Transition.Step != "key" || p.Message == nil || p.Message.Headers["orderId"] != orderID {
		t.Errorf("its input = %+v", state.Parent)
	}

	// A replay of that state with the header corrected: a dry run, then for
	// real.
	replay := map[string]any{"state": failed.ID, "set": map[string]string{"approved": "yes"}}
	var plan api.ReplayReport
	c.read(http.MethodPost, "/replay", replayToken, map[string]any{"state": failed.ID, "set": replay["set"], "dryRun": true}, &plan)
	if !plan.DryRun || len(plan.Items) != 1 || plan.Items[0].State != failed.ID || plan.Items[0].Step != "approve" || plan.Items[0].Outcome != "" || plan.Items[0].Error != "" {
		t.Fatalf("the dry run = %+v", plan)
	}
	var done api.ReplayReport
	c.read(http.MethodPost, "/replay", replayToken, replay, &done)
	if done.DryRun || len(done.Items) != 1 || done.Items[0].Outcome != api.ReplayCompleted || done.Items[0].MessageID != messageID {
		t.Fatalf("the replay = %+v", done)
	}

	// The tail goes on and sees the replayed execution, from the state it
	// was replayed from to the end of its exchange.
	more, _ := c.tail(cursor, ended(messageID, "exchange.completed", exec))
	var second []transition
	for _, tr := range more {
		if tr.MessageID == messageID && tr.Exec != exec {
			second = append(second, tr)
		}
	}
	if len(second) < 3 || second[0].Status != "replayed" || second[0].Step != "approve" || second[0].Parent != failed.ID || second[0].Exec != second[0].ID ||
		second[len(second)-1].Status != "exchange.completed" {
		t.Fatalf("the replayed execution = %s", names(second))
	}

	// The timeline of the message holds both executions, in log order.
	c.read(http.MethodGet, "/inspect/timeline?message="+url.QueryEscape(messageID), inspectToken, nil, &tl)
	both := append(slices.Clone(first), second...)
	if tl.Truncated || !slices.Equal(ids(tl.Transitions), ids(both)) {
		t.Errorf("timeline of %s = %s; want %s", messageID, names(tl.Transitions), names(both))
	}
	c.read(http.MethodGet, "/inspect/timeline?flow=orders&limit=2&message="+url.QueryEscape(messageID), inspectToken, nil, &tl)
	if !tl.Truncated || !slices.Equal(ids(tl.Transitions), ids(both[:2])) {
		t.Errorf("timeline with limit 2 = %s, truncated %v", names(tl.Transitions), tl.Truncated)
	}
	if status, data := c.call(http.MethodGet, "/inspect/timeline?exec="+exec+"&message="+messageID, inspectToken, nil); status != http.StatusBadRequest || !bytes.Contains(data, []byte(`"error":"invalid"`)) {
		t.Errorf("exec and message = %d %s", status, data)
	}
}

func ids(list []transition) []string {
	out := make([]string, len(list))
	for i, t := range list {
		out[i] = t.ID
	}
	return out
}

func names(list []transition) string {
	out := make([]string, len(list))
	for i, t := range list {
		out[i] = t.String()
	}
	return strings.Join(out, ", ")
}
