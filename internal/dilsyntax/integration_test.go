package dilsyntax

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestIntegrationHandlersAndInheritedOptionsRoundTrip(t *testing.T) {
	src := `integration orders(headers: "scoped", concurrency: 4, tenant: "acme", environment: "prod") {
  on error(errorClass: "*net.OpError", maximumRedeliveries: 2, redeliveryDelay: 100) as net-retry {
    setbody(expression: "retry failed") as net-body
      -> deadletter(deadLetterQueue: "orders.net.DLQ") as net-dlq
  }

  on error(maximumRedeliveries: 3, redeliveryDelay: 250) as orders-dlq {
    deadletter(deadLetterQueue: "orders.DLQ") as dlq
  }

  flow intake {
    rest(method: "post", path: "/orders") as in
      -> queue:orders.validated as enqueue
  }

  flow fulfill(concurrency: 2) {
    queue:orders.validated as in
      -> log as done
  }
}
`
	first, err := Compile("orders.dil", []byte(src))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	printed, err := Print(first)
	if err != nil {
		t.Fatalf("Print: %v", err)
	}
	second, err := Compile("orders.dil", printed)
	if err != nil {
		t.Fatalf("re-Compile: %v\nprinted:\n%s", err, printed)
	}
	var doc1, doc2 any
	if err := json.Unmarshal(first, &doc1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(second, &doc2); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(doc1, doc2) {
		t.Fatalf("round-trip mismatch:\nprinted:\n%s\nfirst:\n%s\nsecond:\n%s", printed, first, second)
	}
	for _, want := range []string{
		`integration orders(headers: "scoped", concurrency: 4, tenant: "acme", environment: "prod") {`,
		`on error(errorClass: "*net.OpError", maximumRedeliveries: 2, redeliveryDelay: 100) as net-retry {`,
		`on error(maximumRedeliveries: 3, redeliveryDelay: 250) as orders-dlq {`,
		`flow intake {`,
		`flow fulfill(concurrency: 2) {`,
	} {
		if !strings.Contains(string(printed), want) {
			t.Errorf("printed missing %q:\n%s", want, printed)
		}
	}
}

func TestIntegrationSourceMapInheritance(t *testing.T) {
	src := `integration shop(headers: "scoped", concurrency: 3, tenant: "acme", environment: "staging") {
  on error(maximumRedeliveries: 2) as shop-err {
    log as log-1
  }

  flow f1 {
    message as in -> log as log-1
  }

  flow f2(concurrency: 8, environment: "prod") {
    message as in -> passthrough as out
  }
}
`
	_, sm, err := CompileWithMap("shop.dil", []byte(src))
	if err != nil {
		t.Fatalf("CompileWithMap: %v", err)
	}

	// f1 inherits all four options from line 1.
	for _, opt := range []string{"headers", "concurrency", "tenant", "environment"} {
		sp, ok := sm.Option("f1", "", opt)
		if !ok || sp.Line != 1 {
			t.Errorf("f1 option %s: got (%v, %v), want line 1", opt, sp, ok)
		}
	}

	// f2 overrides concurrency and environment on line 10, inherits headers and tenant from line 1.
	for opt, wantLine := range map[string]int{
		"headers":     1,
		"tenant":      1,
		"concurrency": 10,
		"environment": 10,
	} {
		sp, ok := sm.Option("f2", "", opt)
		if !ok || sp.Line != wantLine {
			t.Errorf("f2 option %s: got (%v, %v), want line %d", opt, sp, ok, wantLine)
		}
	}

	// Integration handler shop-err maps to line 2 for both flows.
	for _, flow := range []string{"f1", "f2"} {
		sp, ok := sm.Step(flow, "shop-err")
		if !ok || sp.Line != 2 {
			t.Errorf("%s step shop-err: got (%v, %v), want line 2", flow, sp, ok)
		}
		osp, ok := sm.Option(flow, "shop-err", "maximumRedeliveries")
		if !ok || osp.Line != 2 {
			t.Errorf("%s option shop-err.maximumRedeliveries: got (%v, %v), want line 2", flow, osp, ok)
		}
	}

	// f1 already has its own log-1 on line 7, so inherited log-1 is mapped under integration:log-1 on line 3.
	if sp, ok := sm.Step("f1", "log-1"); !ok || sp.Line != 7 {
		t.Errorf("f1 own log-1: got (%v, %v), want line 7", sp, ok)
	}
	if sp, ok := sm.Step("f1", "integration:log-1"); !ok || sp.Line != 3 {
		t.Errorf("f1 inherited integration:log-1: got (%v, %v), want line 3", sp, ok)
	}
	// f2 has no log-1, so inherited log-1 keeps its own id on line 3.
	if sp, ok := sm.Step("f2", "log-1"); !ok || sp.Line != 3 {
		t.Errorf("f2 inherited log-1: got (%v, %v), want line 3", sp, ok)
	}
}

func TestIntegrationStepsAttrRejected(t *testing.T) {
	_, err := Compile("bad.dil", []byte(`integration shop(steps: {}) { flow f { message -> log } }`))
	if err == nil || !strings.Contains(err.Error(), "error handlers are written inside its braces") {
		t.Fatalf("expected error for integration steps attribute, got %v", err)
	}
}
