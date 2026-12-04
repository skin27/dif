package impl

import (
	"encoding/json"
	"strings"
	"testing"

	flowdef "dif/flows/definition"
	"dif/internal/dilsyntax"
	stepdef "dif/steps/definition"
)

type stubProc struct{ id string }

func TestIntegrationDefaultsAndGroupIdentity(t *testing.T) {
	src := `integration orders(headers: "scoped", concurrency: 4, tenant: "acme", environment: "prod") {
  flow inherited {
    message as in -> passthrough as out
  }

  flow overridden(headers: "open", concurrency: 2, tenant: "other", environment: "dev") {
    message as in -> passthrough as out
  }
}
`
	data, err := dilsyntax.Compile("orders.dil", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := DecodeDocument(data)
	if err != nil {
		t.Fatal(err)
	}
	plans, err := doc.Plans(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 2 {
		t.Fatalf("got %d plans, want 2", len(plans))
	}

	makeProc := func(n *flowdef.Node) (stepdef.Processor, error) { return &stubProc{id: n.ID}, nil }

	f1, err := plans[0].Build(Options{}, makeProc)
	if err != nil {
		t.Fatal(err)
	}
	if f1.Integration != "orders" || !f1.ScopedHeaders || f1.Concurrency != 4 || f1.Tenant != "acme" || f1.Environment != "prod" {
		t.Fatalf("inherited flow = %+v", f1)
	}

	f2, err := plans[1].Build(Options{}, makeProc)
	if err != nil {
		t.Fatal(err)
	}
	if f2.Integration != "orders" || f2.ScopedHeaders || f2.Concurrency != 2 || f2.Tenant != "other" || f2.Environment != "dev" {
		t.Fatalf("overridden flow = %+v", f2)
	}
}

func TestIntegrationNameFallback(t *testing.T) {
	raw := `{
		"dil": {
			"integrations": {
				"integration": {
					"name": "billing-name",
					"flows": {
						"flow": {
							"id": "f1",
							"steps": {
								"step": [
									{"id": "s", "type": "source", "uri": "message", "links": {"link": {"id": "l1", "bound": "out"}}},
									{"id": "k", "type": "sink", "uri": "passthrough", "links": {"link": {"id": "l1", "bound": "in"}}}
								]
							}
						}
					}
				}
			}
		}
	}`
	f, err := Parse([]byte(raw), Options{}, func(n *flowdef.Node) (stepdef.Processor, error) { return &stubProc{id: n.ID}, nil })
	if err != nil {
		t.Fatal(err)
	}
	if f.Integration != "billing-name" {
		t.Fatalf("Integration = %q, want billing-name", f.Integration)
	}
}

func TestIntegrationErrorHandlersCloningAndPrecedence(t *testing.T) {
	src := `integration orders {
  on error(errorClass: "*net.OpError", maximumRedeliveries: 2) as int-net {
    passthrough as dlq
  }
  on error(maximumRedeliveries: 3) as int-default {
    passthrough as fallback
  }

  flow f1 {
    message as in
      -> passthrough as dlq
    on error(errorClass: "*net.OpError") as f1-net {
      passthrough as f1-net-sink
    }
  }

  flow f2 {
    message as in -> passthrough as out
  }

  flow f3 {
    message as in -> passthrough as out
    on error as f3-all {
      passthrough as f3-sink
    }
  }
}
`
	data, err := dilsyntax.Compile("orders.dil", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := DecodeDocument(data)
	if err != nil {
		t.Fatal(err)
	}
	plans, err := doc.Plans(nil)
	if err != nil {
		t.Fatal(err)
	}
	makeProc := func(n *flowdef.Node) (stepdef.Processor, error) { return &stubProc{id: n.ID}, nil }

	f1, err := plans[0].Build(Options{}, makeProc)
	if err != nil {
		t.Fatalf("f1 build: %v", err)
	}
	f2, err := plans[1].Build(Options{}, makeProc)
	if err != nil {
		t.Fatalf("f2 build: %v", err)
	}
	f3, err := plans[2].Build(Options{}, makeProc)
	if err != nil {
		t.Fatalf("f3 build: %v", err)
	}

	// f1: [f1-net (flow), int-net (integration)] + int-default (integration); colliding step "dlq" disambiguated.
	if len(f1.Handlers) != 2 || f1.Handlers[0].ID != "f1-net" || f1.Handlers[0].FromIntegration ||
		f1.Handlers[1].ID != "int-net" || !f1.Handlers[1].FromIntegration {
		t.Fatalf("f1.Handlers = %+v", f1.Handlers)
	}
	if f1.Handlers[1].Route == nil || f1.Handlers[1].Route.ID != "integration:dlq" {
		t.Fatalf("f1 int-net route = %+v, want disambiguated id integration:dlq", f1.Handlers[1].Route)
	}
	if f1.Error == nil || f1.Error.ID != "int-default" || !f1.Error.FromIntegration || f1.Error.Redeliveries != 3 {
		t.Fatalf("f1.Error = %+v", f1.Error)
	}

	// f2: [int-net (integration)] + int-default (integration); independent nodes/processors from f1.
	if len(f2.Handlers) != 1 || f2.Handlers[0].ID != "int-net" || !f2.Handlers[0].FromIntegration {
		t.Fatalf("f2.Handlers = %+v", f2.Handlers)
	}
	if f2.Handlers[0].Route.ID != "dlq" {
		t.Fatalf("f2 int-net route id = %q, want dlq", f2.Handlers[0].Route.ID)
	}
	if f1.Error.Route == f2.Error.Route || f1.Error.Route.Processor == f2.Error.Route.Processor {
		t.Fatal("flows in the same integration share error-route node or processor pointers")
	}
	if f1.Error.Route.Flow != f1 || f2.Error.Route.Flow != f2 {
		t.Fatal("error-route nodes do not point to their own Flow")
	}

	// f3: defines its own catch-all on error -> overrides integration handlers completely.
	if len(f3.Handlers) != 0 {
		t.Fatalf("f3.Handlers = %+v, want empty", f3.Handlers)
	}
	if f3.Error == nil || f3.Error.ID != "f3-all" || f3.Error.FromIntegration {
		t.Fatalf("f3.Error = %+v", f3.Error)
	}
}

func TestIntegrationStepValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		doc  map[string]any
		want string
	}{
		{
			name: "two catch-all error steps",
			doc: map[string]any{"dil": map[string]any{"integrations": map[string]any{"integration": map[string]any{
				"id": "orders",
				"steps": map[string]any{"step": []any{
					map[string]any{"id": "e1", "type": "error", "uri": "failedexchange"},
					map[string]any{"id": "e2", "type": "error", "uri": "failedexchange"},
				}},
				"flows": map[string]any{"flow": map[string]any{
					"id": "f1",
					"steps": map[string]any{"step": []any{
						map[string]any{"id": "s", "type": "source", "uri": "message", "links": map[string]any{"link": map[string]any{"id": "l1", "bound": "out"}}},
						map[string]any{"id": "k", "type": "sink", "uri": "passthrough", "links": map[string]any{"link": map[string]any{"id": "l1", "bound": "in"}}},
					}},
				}},
			}}}},
			want: "more than one error step that takes every error",
		},
		{
			name: "source step in integration",
			doc: map[string]any{"dil": map[string]any{"integrations": map[string]any{"integration": map[string]any{
				"id": "orders",
				"steps": map[string]any{"step": []any{
					map[string]any{"id": "s0", "type": "source", "uri": "message"},
				}},
				"flows": map[string]any{"flow": map[string]any{
					"id": "f1",
					"steps": map[string]any{"step": []any{
						map[string]any{"id": "s", "type": "source", "uri": "message", "links": map[string]any{"link": map[string]any{"id": "l1", "bound": "out"}}},
						map[string]any{"id": "k", "type": "sink", "uri": "passthrough", "links": map[string]any{"link": map[string]any{"id": "l1", "bound": "in"}}},
					}},
				}},
			}}}},
			want: "cannot have a source step",
		},
		{
			name: "unreachable step in integration",
			doc: map[string]any{"dil": map[string]any{"integrations": map[string]any{"integration": map[string]any{
				"id": "orders",
				"steps": map[string]any{"step": []any{
					map[string]any{"id": "e1", "type": "error", "uri": "failedexchange"},
					map[string]any{"id": "orphan", "type": "sink", "uri": "passthrough", "links": map[string]any{"link": map[string]any{"id": "l99", "bound": "in"}}},
				}},
				"flows": map[string]any{"flow": map[string]any{
					"id": "f1",
					"steps": map[string]any{"step": []any{
						map[string]any{"id": "s", "type": "source", "uri": "message", "links": map[string]any{"link": map[string]any{"id": "l1", "bound": "out"}}},
						map[string]any{"id": "k", "type": "sink", "uri": "passthrough", "links": map[string]any{"link": map[string]any{"id": "l1", "bound": "in"}}},
					}},
				}},
			}}}},
			want: "not reachable from an error step",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.doc)
			if err != nil {
				t.Fatal(err)
			}
			doc, err := DecodeDocument(raw)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := doc.Plans(nil); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Plans err = %v, want containing %q", err, tc.want)
			}
		})
	}
}
