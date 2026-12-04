package impl

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"dif/engine"
	flowdef "dif/flows/definition"
	"dif/internal/channels"
	"dif/message"
	stepdef "dif/steps/definition"
)

func TestSetVarAndRemoveVarLanguages(t *testing.T) {
	ctx := context.Background()

	// Default value is ${body} in simple language.
	saveBody := mustProcessor(t, stepdef.Action, "setvar", map[string]any{"name": "orig"}).((stepdef.ActionProcessor))
	m := message.New(`{"customerId":"C042","items":[1,2]}`)
	m, err := saveBody.Process(ctx, m)
	if err != nil {
		t.Fatalf("setvar default: %v", err)
	}
	if v, ok := m.Var("orig"); !ok || v != `{"customerId":"C042","items":[1,2]}` {
		t.Fatalf("orig = (%v, %v)", v, ok)
	}

	// jsonpath extracts scalar and array (stored as plain []any).
	saveID := mustProcessor(t, stepdef.Action, "setvar", map[string]any{"name": "customerId", "language": "jsonpath", "value": "$.customerId"}).(stepdef.ActionProcessor)
	m, err = saveID.Process(ctx, m)
	if err != nil {
		t.Fatalf("setvar jsonpath: %v", err)
	}
	if v, ok := m.Var("CUSTOMERID"); !ok || v != "C042" {
		t.Fatalf("CUSTOMERID = (%v, %v), want (C042, true)", v, ok)
	}
	saveItems := mustProcessor(t, stepdef.Action, "setvar", map[string]any{"name": "items", "language": "jsonpath", "value": "$.items[*]"}).(stepdef.ActionProcessor)
	m, err = saveItems.Process(ctx, m)
	if err != nil {
		t.Fatalf("setvar jsonpath list: %v", err)
	}
	if v, ok := m.Var("items"); !ok {
		t.Fatalf("items missing")
	} else if _, isSlice := v.([]any); !isSlice {
		t.Fatalf("items stored as %T, want []any", v)
	}

	// constant does not interpolate ${...}.
	saveConst := mustProcessor(t, stepdef.Action, "setvar", map[string]any{"name": "literal", "language": "constant", "value": "${var.customerId}"}).(stepdef.ActionProcessor)
	m, err = saveConst.Process(ctx, m)
	if err != nil {
		t.Fatalf("setvar constant: %v", err)
	}
	if v, _ := m.Var("literal"); v != "${var.customerId}" {
		t.Fatalf("constant = %v, want literal ${var.customerId}", v)
	}

	// xpath extracts XML text.
	xmlMsg := message.New(`<order><id>ORD-7</id></order>`)
	saveXML := mustProcessor(t, stepdef.Action, "setvar", map[string]any{"name": "orderId", "language": "xpath", "value": "/order/id"}).(stepdef.ActionProcessor)
	xmlMsg, err = saveXML.Process(ctx, xmlMsg)
	if err != nil {
		t.Fatalf("setvar xpath: %v", err)
	}
	if v, _ := xmlMsg.Var("orderId"); v != "ORD-7" {
		t.Fatalf("xpath orderId = %v, want ORD-7", v)
	}

	// Simple language ${var.x}, ${variable.x}, ${vars.x}, ${vars.size()}, conditions, chains.
	for expr, want := range map[string]string{
		"${var.customerId}":                   "C042",
		"${var.CUSTOMERID}":                   "C042",
		"${variable.customerId}":              "C042",
		"${vars.customerId}":                  "C042",
		"${var['customerId']}":                "C042",
		"${var.customerId} ~> ${lowercase()}": "c042",
		"${var.missing} ?: 'fallback'":        "fallback",
		"${vars.size()}":                      "4",
	} {
		got, err := evalFlowExpr(t, nil, expr, m)
		if err != nil || got != want {
			t.Errorf("simple %q = (%q, %v), want %q", expr, got, err, want)
		}
	}
	// Condition evaluation with ${var.x}.
	flt, err := newRouter(t, stepdef.Router, "filter", map[string]any{"language": "simple", "expression": "${var.customerId} == 'C042'"}, stepdef.Link{})
	if err != nil {
		t.Fatalf("newRouter filter: %v", err)
	}
	routes, err := flt.Route(ctx, m)
	if err != nil || len(routes) != 1 {
		t.Fatalf("filter on ${var.customerId}: routes=%v err=%v", routes, err)
	}

	// removevar: prefix, excludePattern, exact, regex, case-insensitive.
	m.SetVar("tmpOne", "1")
	m.SetVar("tmpKeep", "2")
	m.SetVar("other_99", "3")
	rmPrefix := mustProcessor(t, stepdef.Action, "removevar", map[string]any{"pattern": "TMP*", "excludePattern": "tmpKeep"}).(stepdef.ActionProcessor)
	m, err = rmPrefix.Process(ctx, m)
	if err != nil {
		t.Fatalf("removevar prefix: %v", err)
	}
	if _, ok := m.Var("tmpOne"); ok {
		t.Errorf("tmpOne should have been removed")
	}
	if _, ok := m.Var("tmpKeep"); !ok {
		t.Errorf("tmpKeep should have been excluded")
	}
	rmRegex := mustProcessor(t, stepdef.Action, "removevar", map[string]any{"pattern": "other_\\d+"}).(stepdef.ActionProcessor)
	m, err = rmRegex.Process(ctx, m)
	if err != nil {
		t.Fatalf("removevar regex: %v", err)
	}
	if _, ok := m.Var("other_99"); ok {
		t.Errorf("other_99 should have been removed by regex")
	}

	// Invalid options rejected.
	wantInvalid(t, stepdef.Action, "setvar", map[string]any{"name": "   "}, "variable name is empty")
	wantInvalid(t, stepdef.Action, "removevar", map[string]any{"pattern": ""}, "pattern is empty")
	wantInvalid(t, stepdef.Action, "removevar", map[string]any{"pattern": "("}, "option pattern")
}

func TestSimpleVarReads(t *testing.T) {
	tests := []struct {
		expr      string
		condition bool
		want      string
	}{
		{"${var.customerId}", false, "[[customerId]]"},
		{"${variable.a} ${vars.b} ${var['c']} ${var:d}", false, "[[a] [b] [c] [d]]"},
		{"${var.order.id}", false, "[[order.id order]]"},
		{"${var.a.trim()}", false, "[[a]]"},
		{"${var.${header.which}}", false, "[]"},
		{"${vars} ${vars.size()}", false, "[]"},
		{"${header.a} ${body}", false, "[]"},
		{"${var.tier} == 'vip' && ${variable.retries} < 3", true, "[[tier] [retries]]"},
		{"$init{ $x := 1; $y := ${variable.x}; }init$ $y ${var.outside}", false, "[[outside]]"},
	}
	for _, tc := range tests {
		if got := fmt.Sprint(varReads(tc.expr, tc.condition)); got != tc.want {
			t.Errorf("varReads(%q, %v) = %s, want %s", tc.expr, tc.condition, got, tc.want)
		}
	}
	if got := fmt.Sprint(SimpleVarReads("https://crm.example/customers/${var.customerId}")); got != "[[customerId]]" {
		t.Errorf("SimpleVarReads = %s, want [[customerId]]", got)
	}
	if got := varSetsIn("simple", "$init{ $a := 1; $b := 2; }init$ $a"); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("varSetsIn = %v, want [a b]", got)
	}
}

func TestVarsNeverLeakOnHTTPSAndRestRequestsOrReplies(t *testing.T) {
	ctx := context.Background()

	// 1. Outbound https & rest requests in BOTH open and scoped flows never send variables as HTTP headers.
	for _, scoped := range []bool{false, true} {
		name := "open"
		if scoped {
			name = "scoped"
		}
		t.Run("outbound-"+name, func(t *testing.T) {
			var gotHeaders http.Header
			var gotPath string
			srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
				gotHeaders = r.Header.Clone()
				gotPath = r.URL.Path
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"ok":true}`))
			})

			flow := &flowdef.Flow{ID: "f", ScopedHeaders: scoped}
			httpsAct := mustProcessorWithParams(t, stepdef.Action, "https", map[string]any{
				"path":               srv.URL + "/customers/${var.customerId}",
				"httpMethod":         "GET",
				"trustStoreFile":     testTrustStore,
				"trustStorePassword": testPassword,
			}, stepdef.Params{FlowRuntimeKey: flow}).(stepdef.ActionProcessor)

			m := message.New("req")
			m["X-Visible"] = "yes"
			m.SetVar("customerId", "C042")
			m.SetVar("internalSecret", "never-on-wire")

			out, err := httpsAct.Process(ctx, m)
			if err != nil {
				t.Fatalf("https action: %v", err)
			}
			if gotPath != "/customers/C042" {
				t.Errorf("dynamic URL path = %q, want /customers/C042", gotPath)
			}
			if gotHeaders.Get("X-Visible") != "yes" {
				t.Errorf("X-Visible = %q, want yes", gotHeaders.Get("X-Visible"))
			}
			for k := range gotHeaders {
				lk := strings.ToLower(k)
				if strings.Contains(lk, "var") || strings.Contains(lk, "customerid") || strings.Contains(lk, "internalsecret") {
					t.Errorf("variable leaked into outbound https header %q=%v", k, gotHeaders[k])
				}
			}
			// Variables stay available on m after the https call.
			if v, ok := out.Var("internalSecret"); !ok || v != "never-on-wire" {
				t.Errorf("var lost after https call: (%v, %v)", v, ok)
			}

			// Also verify rest action never leaks vars.
			gotHeaders = nil
			restAct := mustProcessorWithParams(t, stepdef.Action, "rest", map[string]any{
				"host":               srv.URL,
				"path":               "/orders",
				"method":             "post",
				"trustStoreFile":     testTrustStore,
				"trustStorePassword": testPassword,
			}, stepdef.Params{FlowRuntimeKey: flow}).(stepdef.ActionProcessor)
			if _, err := restAct.Process(ctx, m); err != nil {
				t.Fatalf("rest action: %v", err)
			}
			for k := range gotHeaders {
				lk := strings.ToLower(k)
				if strings.Contains(lk, "var") || strings.Contains(lk, "customerid") || strings.Contains(lk, "internalsecret") {
					t.Errorf("variable leaked into outbound rest header %q=%v", k, gotHeaders[k])
				}
			}
		})
	}

	// 2. Inbound rest/https source replies never export flow variables as HTTP response headers.
	addr := freeAddr(t)
	stop, _ := serve(t, "https://"+addr+"/orders", nil, func(m message.Message, reply func(message.Message, error)) error {
		m["X-Reply"] = "ok"
		m.SetVar("internalSecret", "never-in-reply")
		m.SetVar("customerId", "C042")
		m[message.Body] = "done"
		reply(m, nil)
		return nil
	})
	defer stop()

	resp, err := trustingClient(t).Get("https://" + addr + "/orders")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("X-Reply") != "ok" {
		t.Errorf("X-Reply = %q, want ok", resp.Header.Get("X-Reply"))
	}
	for k := range resp.Header {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "var") || strings.Contains(lk, "customerid") || strings.Contains(lk, "internalsecret") {
			t.Errorf("variable leaked into HTTP response header %q=%v", k, resp.Header[k])
		}
	}
}

func TestVarsIsolatedAcrossFlowLinkAndQueueBoundaries(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ch, err := NewChannels(channels.Config{})
	if err != nil {
		t.Fatalf("NewChannels: %v", err)
	}
	defer ch.Close()

	// Target flow B verifies it sees NO vars from Flow A, sets its own var "fromB", and returns body.
	bSrcNode := &flowdef.Node{
		ID:        "b-in",
		Kind:      flowdef.Source,
		URI:       "flowlink:flowB",
		Processor: mustProcessorWithParams(t, stepdef.Source, "flowlink", map[string]any{"flowId": "flowB"}, stepdef.Params{ChannelRuntimeKey: ch}),
	}
	var bSawVarA bool
	bStep := &flowdef.Node{
		ID:   "b-work",
		Kind: flowdef.Action,
		URI:  "setvar",
		Processor: testActionFunc(func(_ context.Context, m message.Message) (message.Message, error) {
			if _, ok := m.Var("fromA"); ok {
				bSawVarA = true
			}
			m.SetVar("fromB", "secret-B")
			m[message.Body] = "reply-from-B"
			return m, nil
		}),
	}
	bSrcNode.Next = []*flowdef.Node{bStep}
	flowB := &flowdef.Flow{ID: "flowB", Source: bSrcNode}

	runnerB := engine.NewRunner(flowB, nil)
	if err := runnerB.Start(); err != nil {
		t.Fatalf("start flowB: %v", err)
	}
	defer runnerB.Stop()

	// Flow A sets "fromA", calls flowB (InOut), then checks "fromA" survives and "fromB" did NOT leak back.
	aSrcNode := &flowdef.Node{ID: "a-in", Kind: flowdef.Source, URI: "message:in"}
	aSetVar := &flowdef.Node{
		ID:        "a-set",
		Kind:      flowdef.Action,
		URI:       "setvar",
		Processor: mustProcessor(t, stepdef.Action, "setvar", map[string]any{"name": "fromA", "language": "constant", "value": "secret-A"}),
	}
	aCallB := &flowdef.Node{
		ID:   "a-call",
		Kind: flowdef.Action,
		URI:  "flowlink",
		Processor: mustProcessorWithParams(t, stepdef.Action, "flowlink", map[string]any{
			"targetFlowId":    "flowB",
			"exchangePattern": "InOut",
			"transport":       "sync",
		}, stepdef.Params{ChannelRuntimeKey: ch}),
	}
	aSrcNode.Next = []*flowdef.Node{aSetVar}
	aSetVar.Next = []*flowdef.Node{aCallB}
	flowA := &flowdef.Flow{ID: "flowA", Source: aSrcNode}

	res, err := engine.Run(ctx, flowA, message.New("start"))
	if err != nil {
		t.Fatalf("run flowA: %v", err)
	}
	if bSawVarA {
		t.Errorf("flowA's variable leaked into flowB across flowlink")
	}
	if res.Message[message.Body] != "reply-from-B" {
		t.Errorf("body = %v, want reply-from-B", res.Message[message.Body])
	}
	if v, ok := res.Message.Var("fromA"); !ok || v != "secret-A" {
		t.Errorf("flowA's variable fromA did not survive InOut flowlink: (%v, %v)", v, ok)
	}
	if _, ok := res.Message.Var("fromB"); ok {
		t.Errorf("flowB's variable fromB leaked back into flowA")
	}

	// Queue boundary: consumer flow must NOT see producer's variables.
	qDone := make(chan bool, 1)
	qSrc := &flowdef.Node{
		ID:        "q-in",
		Kind:      flowdef.Source,
		URI:       "queue:jobs",
		Processor: mustProcessorWithParams(t, stepdef.Source, "queue", map[string]any{"path": "jobs"}, stepdef.Params{ChannelRuntimeKey: ch}),
	}
	qCheck := &flowdef.Node{
		ID:   "q-check",
		Kind: flowdef.Action,
		URI:  "log",
		Processor: testActionFunc(func(_ context.Context, m message.Message) (message.Message, error) {
			_, leaked := m.Var("producerVar")
			qDone <- leaked
			return m, nil
		}),
	}
	qSrc.Next = []*flowdef.Node{qCheck}
	qRunner := engine.NewRunner(&flowdef.Flow{ID: "q-consumer", Source: qSrc}, nil)
	if err := qRunner.Start(); err != nil {
		t.Fatalf("start q-consumer: %v", err)
	}
	defer qRunner.Stop()

	qAct := mustProcessorWithParams(t, stepdef.Action, "queue", map[string]any{
		"path":     "jobs",
		"delivery": "enqueue",
	}, stepdef.Params{ChannelRuntimeKey: ch}).(stepdef.ActionProcessor)
	pm := message.New("job-1")
	pm.SetVar("producerVar", "only-in-producer")
	if _, err := qAct.Process(ctx, pm); err != nil {
		t.Fatalf("queue enqueue: %v", err)
	}
	select {
	case leaked := <-qDone:
		if leaked {
			t.Errorf("producer variable leaked across queue boundary")
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for queue consumer")
	}
}

func TestVarsParallelRouterBranchIsolation(t *testing.T) {
	ctx := context.Background()

	// Parallel split: each branch sets its own variable and reads it back without racing or leaking.
	src := &flowdef.Node{ID: "in", Kind: flowdef.Source, URI: "message:in"}
	setBase := &flowdef.Node{
		ID:        "set-base",
		Kind:      flowdef.Action,
		URI:       "setvar",
		Processor: mustProcessor(t, stepdef.Action, "setvar", map[string]any{"name": "shared", "language": "constant", "value": "base"}),
	}
	var mu sync.Mutex
	seen := map[string]string{}
	branchSet := &flowdef.Node{
		ID:        "branch-set",
		Kind:      flowdef.Action,
		URI:       "setvar",
		Processor: mustProcessor(t, stepdef.Action, "setvar", map[string]any{"name": "part", "language": "simple", "value": "${body}"}),
	}
	branchCheck := &flowdef.Node{
		ID:   "branch-check",
		Kind: flowdef.Action,
		URI:  "log",
		Processor: testActionFunc(func(_ context.Context, m message.Message) (message.Message, error) {
			part, _ := m.Var("part")
			shared, _ := m.Var("shared")
			// Mutate shared inside this branch; sibling branches must still see "base".
			m.SetVar("shared", fmt.Sprintf("mut-%v", part))
			mu.Lock()
			seen[fmt.Sprint(part)] = fmt.Sprint(shared)
			mu.Unlock()
			return m, nil
		}),
	}
	branchSet.Next = []*flowdef.Node{branchCheck}

	var postSplitShared any
	postSplit := &flowdef.Node{
		ID:   "after-split",
		Kind: flowdef.Action,
		URI:  "log",
		Processor: testActionFunc(func(_ context.Context, m message.Message) (message.Message, error) {
			postSplitShared, _ = m.Var("shared")
			return m, nil
		}),
	}
	splitLinks := []stepdef.Link{{Rule: "split"}, {}}
	splitNode := &flowdef.Node{
		ID:    "split",
		Kind:  flowdef.Router,
		URI:   "split",
		Links: splitLinks,
		Next:  []*flowdef.Node{branchSet, postSplit},
		Processor: mustProcessorWithParams(t, stepdef.Router, "split", map[string]any{
			"language":           "tokenize",
			"expression":         ",",
			"parallelProcessing": true,
		}, stepdef.Params{stepdef.Links: splitLinks}),
	}
	src.Next = []*flowdef.Node{setBase}
	setBase.Next = []*flowdef.Node{splitNode}

	_, err := engine.Run(ctx, &flowdef.Flow{ID: "par-split", Source: src}, message.New("a,b,c,d,e,f,g,h"))
	if err != nil {
		t.Fatalf("parallel split: %v", err)
	}
	if len(seen) != 8 {
		t.Fatalf("seen %d branches, want 8: %v", len(seen), seen)
	}
	for k, v := range seen {
		if v != "base" {
			t.Errorf("branch %s saw shared=%q, want base (branch mutation leaked!)", k, v)
		}
	}
	if postSplitShared != "base" {
		t.Errorf("post-split shared = %v, want base", postSplitShared)
	}

	// Parallel recipient list: two concurrent branches mutate variables independently.
	recLinks := []stepdef.Link{{}, {}}
	b1 := &flowdef.Node{
		ID:   "b1",
		Kind: flowdef.Action,
		URI:  "setvar",
		Processor: testActionFunc(func(_ context.Context, m message.Message) (message.Message, error) {
			m.SetVar("branch", "one")
			m.DeleteVar("shared")
			return m, nil
		}),
	}
	b2 := &flowdef.Node{
		ID:   "b2",
		Kind: flowdef.Action,
		URI:  "setvar",
		Processor: testActionFunc(func(_ context.Context, m message.Message) (message.Message, error) {
			m.SetVar("branch", "two")
			if v, ok := m.Var("shared"); !ok || v != "base" {
				return nil, fmt.Errorf("branch 2 expected shared=base, got (%v, %v)", v, ok)
			}
			return m, nil
		}),
	}
	recNode := &flowdef.Node{
		ID:    "rec",
		Kind:  flowdef.Router,
		URI:   "recipient",
		Links: recLinks,
		Next:  []*flowdef.Node{b1, b2},
		Processor: mustProcessorWithParams(t, stepdef.Router, "recipient", map[string]any{
			"parallelProcessing": true,
		}, stepdef.Params{stepdef.Links: recLinks}),
	}
	rSrc := &flowdef.Node{ID: "in", Kind: flowdef.Source, URI: "message:in"}
	rSet := &flowdef.Node{
		ID:        "set",
		Kind:      flowdef.Action,
		URI:       "setvar",
		Processor: mustProcessor(t, stepdef.Action, "setvar", map[string]any{"name": "shared", "language": "constant", "value": "base"}),
	}
	rSrc.Next = []*flowdef.Node{rSet}
	rSet.Next = []*flowdef.Node{recNode}
	if _, err := engine.Run(ctx, &flowdef.Flow{ID: "par-rec", Source: rSrc}, message.New("x")); err != nil {
		t.Fatalf("parallel recipient: %v", err)
	}
}

func mustProcessorWithParams(t *testing.T, kind, uri string, opts map[string]any, bindings stepdef.Params) stepdef.Processor {
	t.Helper()
	n := &flowdef.Node{ID: "test", Kind: kind, URI: uri, Options: opts}
	if links, ok := bindings[stepdef.Links].([]stepdef.Link); ok {
		n.Links = links
		n.Next = make([]*flowdef.Node, len(links))
	}
	if _, bound := bindings[ChannelRuntimeKey]; !bound {
		bindings = maps.Clone(bindings)
		if bindings == nil {
			bindings = stepdef.Params{}
		}
		bindings[ChannelRuntimeKey] = testChannels(t)
	}
	p, err := steps.ProcessorWithParams(n, bindings)
	if err != nil {
		t.Fatalf("processor %s (%s): %v", uri, kind, err)
	}
	return p
}
