package api

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dif/message"
)

func TestIntegrationSharedErrorPolicyPrecedenceAndObservability(t *testing.T) {
	src := `integration orders(headers: "scoped", concurrency: 2, tenant: "acme", environment: "staging") {
  on error(errorMessage: "transient", maximumRedeliveries: 1, redeliveryDelay: 0) as int-transient {
    setbody(language: "simple", expression: "int-transient:${header.error.step}")
  }

  on error(maximumRedeliveries: 0, redeliveryDelay: 0) as int-default {
    setbody(language: "simple", expression: "int-default:${header.error.step}")
  }

  flow intake {
    message as in
      -> simplevalidator(expression: "${body} != 'fail'") as check
      -> passthrough as out
  }

  flow precedence {
    message as in
      -> simplevalidator(expression: "${body} != 'step-err'") as first
           catch(redeliveryDelay: 0) as local-catch { setbody(language: "simple", expression: "caught:${header.error.step}") }
      -> simplevalidator(expression: "${body} != 'flow-err'") as second
      -> simplevalidator(expression: "${body} != 'int-err'") as third
      -> passthrough as out

    on error(errorStep: "second", redeliveryDelay: 0) as flow-second {
      setbody(language: "simple", expression: "flow-handler:${header.error.step}")
    }
    on error(errorMessage: "transient", redeliveryDelay: 0) as flow-transient {
      setbody(language: "simple", expression: "flow-transient:${header.error.step}")
    }
  }

  flow overrideAll {
    message as in
      -> simplevalidator(expression: "${body} != 'fail'") as check
      -> passthrough as out

    on error(redeliveryDelay: 0) as own-default {
      setbody(language: "simple", expression: "own-default:${header.error.step}")
    }
  }
}
`
	dir := t.TempDir()
	path := filepath.Join(dir, "orders.dil")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	// InspectProgram verifies FlowInfo.Integration, FromIntegration, and zero handler-shadowed warnings.
	info, err := InspectProgram(path)
	if err != nil {
		t.Fatalf("InspectProgram: %v", err)
	}
	if len(info.Diagnostics) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", info.Diagnostics)
	}
	if len(info.Flows) != 3 {
		t.Fatalf("got %d flows, want 3", len(info.Flows))
	}
	for _, pf := range info.Flows {
		if pf.Flow.Integration != "orders" {
			t.Errorf("flow %s: Integration = %q, want orders", pf.Flow.ID, pf.Flow.Integration)
		}
		if pf.Flow.Concurrency != 2 {
			t.Errorf("flow %s: Concurrency = %d, want 2", pf.Flow.ID, pf.Flow.Concurrency)
		}
	}
	if !info.Flows[0].Flow.Error.FromIntegration || info.Flows[0].Flow.Error.ID != "int-default" {
		t.Errorf("intake Error = %+v", info.Flows[0].Flow.Error)
	}
	if info.Flows[2].Flow.Error.FromIntegration || info.Flows[2].Flow.Error.ID != "own-default" {
		t.Errorf("overrideAll Error = %+v", info.Flows[2].Flow.Error)
	}

	// Load and run in an isolated Runtime to verify runtime precedence and Runtime.ErrorsByGroup.
	rt, err := NewRuntime(ChannelConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	prog, err := rt.LoadProgram(path, nil)
	if err != nil {
		t.Fatalf("LoadProgram: %v", err)
	}
	flows := map[string]*Flow{}
	for _, f := range prog.Flows {
		if err := f.Start(); err != nil {
			t.Fatal(err)
		}
		defer f.Stop()
		flows[f.ID()] = f
	}

	req := func(flowID, body string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		reply, err := flows[flowID].Request(ctx, message.New(body))
		if err != nil {
			t.Fatalf("%s(%q): %v", flowID, body, err)
		}
		s, _ := reply[Body].(string)
		return s
	}

	// 1. intake inherits integration default handler.
	if got := req("intake", "fail"); got != "int-default:check" {
		t.Errorf("intake(fail) = %q, want int-default:check", got)
	}
	// 2. precedence: catch -> flow on error -> integration on error.
	if got := req("precedence", "step-err"); got != "caught:first" {
		t.Errorf("precedence(step-err) = %q, want caught:first", got)
	}
	if got := req("precedence", "flow-err"); got != "flow-handler:second" {
		t.Errorf("precedence(flow-err) = %q, want flow-handler:second", got)
	}
	if got := req("precedence", "int-err"); got != "int-default:third" {
		t.Errorf("precedence(int-err) = %q, want int-default:third", got)
	}
	// 3. overrideAll overrides integration default completely.
	if got := req("overrideAll", "fail"); got != "own-default:check" {
		t.Errorf("overrideAll(fail) = %q, want own-default:check", got)
	}

	// Wait for all 5 handled errors to be recorded in runtime's ErrorRegistry.
	for deadline := time.Now().Add(3 * time.Second); len(rt.ErrorsByGroup("orders", 0)) < 5 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
	}
	recs := rt.ErrorsByGroup("orders", 0)
	if len(recs) != 5 {
		t.Fatalf("ErrorsByGroup(orders) count = %d, want 5 (%+v)", len(recs), recs)
	}
	for _, r := range recs {
		if r.Group != "orders" || r.Outcome != OutcomeHandled {
			t.Errorf("unexpected error record: %+v", r)
		}
	}
	if last2 := rt.ErrorsByGroup("orders", 2); len(last2) != 2 || last2[1].Flow != "overrideAll" {
		t.Errorf("ErrorsByGroup(orders, 2) = %+v", last2)
	}
	if other := rt.ErrorsByGroup("billing", 0); len(other) != 0 {
		t.Errorf("ErrorsByGroup(billing) = %+v, want empty", other)
	}
	if !strings.Contains(recs[0].Handler, "int-default") {
		t.Errorf("first record handler = %q, want int-default", recs[0].Handler)
	}
}
