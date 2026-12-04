package impl

import (
	"context"
	"strings"
	"testing"

	"dif/internal/mapping"
)

func TestImplicitSequentialLinksBasic(t *testing.T) {
	// Linear flow without explicit links, step IDs, or step types.
	doc := `{
		"dil": {
			"integrations": {
				"integration": {
					"flows": {
						"flow": {
							"id": "linear",
							"name": "Linear",
							"steps": {
								"step": [
									{"uri": "message:in"},
									{"uri": "setbody", "options": {"expression": "ok"}},
									{"uri": "passthrough"}
								]
							}
						}
					}
				}
			}
		}
	}`
	f, err := Parse([]byte(doc), Options{}, newNoop)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if f.Source == nil || f.Source.ID != "message-1" || f.Source.Kind != "source" {
		t.Fatalf("source = %+v, want id=message-1 kind=source", f.Source)
	}
	if len(f.Source.Next) != 1 {
		t.Fatalf("source next = %d, want 1", len(f.Source.Next))
	}
	mid := f.Source.Next[0]
	if mid.ID != "setbody-1" || mid.Kind != "action" {
		t.Fatalf("mid = %+v, want id=setbody-1 kind=action", mid)
	}
	if len(mid.Next) != 1 {
		t.Fatalf("mid next = %d, want 1", len(mid.Next))
	}
	sink := mid.Next[0]
	if sink.ID != "passthrough-1" || sink.Kind != "sink" || len(sink.Next) != 0 {
		t.Fatalf("sink = %+v, want id=passthrough-1 kind=sink next=0", sink)
	}
}

func TestImplicitSequentialLinksPreservesExplicitIDsAndErrorHandler(t *testing.T) {
	doc := `{
		"dil": {
			"integrations": {
				"integration": {
					"flows": {
						"flow": {
							"id": "with-err",
							"steps": {
								"step": [
									{"id": "s1", "type": "source", "uri": "message:in"},
									{"id": "s2", "uri": "passthrough"},
									{"uri": "passthrough"},
									{"id": "err", "type": "error", "uri": "failedexchange"}
								]
							}
						}
					}
				}
			}
		}
	}`
	f, err := Parse([]byte(doc), Options{}, newNoop)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if f.Source.ID != "s1" || f.Source.Next[0].ID != "s2" || f.Source.Next[0].Next[0].ID != "passthrough-1" {
		t.Fatalf("unexpected chain: %s -> %s -> %s", f.Source.ID, f.Source.Next[0].ID, f.Source.Next[0].Next[0].ID)
	}
	if f.Error == nil || f.Error.ID != "err" {
		t.Fatalf("error handler = %+v, want err", f.Error)
	}
}

func TestImplicitSequentialLinksDoesNotTriggerOnPartialOrRouterOrSingle(t *testing.T) {
	cases := []struct {
		name string
		doc  string
		want string
	}{
		{
			name: "partially linked flow still fails",
			doc: flow(
				`{"id":"a","type":"source","uri":"message:in","links":{"link":{"id":"l1","bound":"out"}}},` +
					`{"id":"b","type":"sink","uri":"passthrough"}`,
			),
			want: "sink step needs 1 inbound and 0 outbound links, has 0 and 0",
		},
		{
			name: "router flow without links still fails",
			doc: flow(
				`{"id":"a","type":"source","uri":"message:in"},` +
					`{"id":"r","type":"router","uri":"content"},` +
					`{"id":"b","type":"sink","uri":"passthrough"}`,
			),
			want: "source step needs 0 inbound and 1 outbound links, has 0 and 0",
		},
		{
			name: "single non-error step without links still fails",
			doc:  flow(`{"id":"a","type":"source","uri":"message:in"}`),
			want: "source step needs 0 inbound and 1 outbound links, has 0 and 0",
		},
		{
			name: "explicit invalid step type preserved and fails",
			doc: flow(
				`{"id":"a","type":"source","uri":"message:in"},` +
					`{"id":"b","type":"bogus","uri":"passthrough"}`,
			),
			want: `unknown step type "bogus"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.doc), Options{}, newNoop)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestImplicitSequentialLinksWithProcessorBlockAndInterceptorAndIntegrationError(t *testing.T) {
	doc := `{
		"dil": {
			"core": {
				"processors": {
					"processor": {
						"name": "enrich",
						"parameters": [],
						"steps": [
							{"id": "one", "uri": "setbody", "options": {"expression": "a"}},
							{"id": "two", "uri": "passthrough"}
						]
					}
				},
				"interceptors": {
					"interceptor": {
						"name": "audit",
						"at": "before",
						"mode": "transform",
						"pointcut": {"uris": "passthrough"},
						"action": {"uri": "passthrough"}
					}
				}
			},
			"integrations": {
				"integration": {
					"id": "orders",
					"steps": {
						"step": [
							{"id": "shared-err", "type": "error", "uri": "failedexchange", "links": {"link": {"id": "e1", "bound": "out"}}},
							{"id": "err-sink", "type": "sink", "uri": "passthrough", "links": {"link": {"id": "e1", "bound": "in"}}}
						]
					},
					"flows": {
						"flow": {
							"id": "order-flow",
							"steps": {
								"step": [
									{"id": "in", "uri": "message:in"},
									{"id": "call", "uri": "processor:enrich"},
									{"id": "out", "uri": "passthrough"}
								]
							}
						}
					}
				}
			}
		}
	}`

	d, err := DecodeDocument([]byte(doc))
	if err != nil {
		t.Fatalf("DecodeDocument: %v", err)
	}
	d.BindScope("orders.json", nil)
	if err := d.PrepareFunctions(context.Background(), mapping.Limits{}); err != nil {
		t.Fatalf("PrepareFunctions: %v", err)
	}
	if err := d.PrepareMappings(context.Background(), mapping.Limits{}); err != nil {
		t.Fatalf("PrepareMappings: %v", err)
	}
	if err := d.PrepareServices(context.Background(), mapping.Limits{}); err != nil {
		t.Fatalf("PrepareServices: %v", err)
	}
	plans, err := d.Plans(nil)
	if err != nil {
		t.Fatalf("Plans: %v", err)
	}
	if len(plans) != 1 {
		t.Fatalf("len(plans) = %d, want 1", len(plans))
	}
	f, err := plans[0].Build(Options{}, newNoop)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	// Expect chain: in -> call/one -> call/two -> intercept:audit:out -> out
	var ids []string
	for cur := f.Source; cur != nil; {
		ids = append(ids, cur.ID)
		if len(cur.Next) == 0 {
			break
		}
		cur = cur.Next[0]
	}
	want := []string{"in", "call/one", "call/two", "intercept:audit:out", "out"}
	if strings.Join(ids, " -> ") != strings.Join(want, " -> ") {
		t.Fatalf("chain = %v, want %v", ids, want)
	}
	if f.Error == nil || f.Error.ID != "shared-err" || f.Error.Route == nil || f.Error.Route.ID != "err-sink" {
		t.Fatalf("integration error handler not preserved: %+v", f.Error)
	}
}
