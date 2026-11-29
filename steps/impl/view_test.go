package impl

import (
	"context"
	"reflect"
	"strings"
	"testing"

	flowdef "dif/flows/definition"
	"dif/internal/channels"
	"dif/message"
	stepdef "dif/steps/definition"
	"dif/steps/registry"
)

type fakeViewReader struct {
	rows map[string]map[string]map[string]any
}

func (f *fakeViewReader) Get(view, key string) (map[string]any, bool, error) {
	v := f.rows[view]
	if v == nil {
		return nil, false, nil
	}
	row, ok := v[key]
	return row, ok, nil
}

func (f *fakeViewReader) List(view string) ([]map[string]any, error) {
	var out []map[string]any
	for _, r := range f.rows[view] {
		out = append(out, r)
	}
	return out, nil
}

func (f *fakeViewReader) Query(view string, q stepdef.ViewQuery) ([]map[string]any, error) {
	out := []map[string]any{{"key": "alice", "total": 520.0, "where": q.Where, "sort": q.Sort, "limit": q.Limit}}
	return out, nil
}

func TestViewActionAndSimpleLookups(t *testing.T) {
	steps := registry.New()
	if err := Register(steps); err != nil {
		t.Fatal(err)
	}
	rt, err := NewChannels(channels.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	vr := &fakeViewReader{
		rows: map[string]map[string]map[string]any{
			"customer-totals": {
				"alice":           {"key": "alice", "orders": int64(4), "total": 520.0},
				"bob@example.com": {"key": "bob@example.com", "orders": int64(1), "total": 50.0},
			},
		},
	}
	rt.SetViews(vr)

	declared := map[string]stepdef.View{
		"customer-totals":     {Name: "customer-totals"},
		"lib:customer-totals": {Name: "customer-totals"},
	}

	makeStep := func(uri string, opts map[string]any) stepdef.ActionProcessor {
		t.Helper()
		node := &flowdef.Node{
			ID:       "v",
			Kind:     stepdef.Action,
			URI:      uri,
			Options:  opts,
			Bindings: stepdef.Params{stepdef.ViewsBinding: declared},
		}
		p, err := steps.ProcessorWithParams(node, stepdef.Params{ChannelRuntimeKey: rt})
		if err != nil {
			t.Fatalf("Processor(%s): %v", uri, err)
		}
		return p.(stepdef.ActionProcessor)
	}

	// get hit -> body
	getStep := makeStep("view:customer-totals", map[string]any{"operation": "get", "key": "${header.customerId}"})
	m := message.New(nil)
	m["customerId"] = "alice"
	out, err := getStep.Process(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	if row, ok := out[message.Body].(map[string]any); !ok || row["total"] != 520.0 {
		t.Fatalf("get body = %#v", out[message.Body])
	}

	// get miss with default -> header
	defStep := makeStep("view:lib:customer-totals", map[string]any{
		"operation":  "get",
		"key":        "${header.customerId}",
		"headerName": "summary",
		"default":    "none",
	})
	m = message.New("orig")
	m["customerId"] = "missing"
	out, err = defStep.Process(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	if out["summary"] != "none" || out[message.Body] != "orig" {
		t.Fatalf("get default = %#v", out)
	}

	// query with where/sort/limit
	qStep := makeStep("view:customer-totals", map[string]any{
		"operation": "query",
		"where":     "total >= ${header.min}",
		"sort":      "-total",
		"limit":     5,
	})
	m = message.New(nil)
	m["min"] = 100
	out, err = qStep.Process(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	rows, ok := out[message.Body].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("query body = %#v", out[message.Body])
	}
	row0 := rows[0].(map[string]any)
	if row0["where"] != "total >= 100" || row0["sort"] != "-total" || row0["limit"] != 5 {
		t.Fatalf("query params = %#v", row0)
	}

	// Simple expression lookups: ${view:<name>:<key>}, ${view:<name>:<key>.<field>},
	// namespaced <ns>:<name>, nested ${header.customerId}, email key with dot, ternary!
	fp := &flowProperties{views: declared, channels: rt}
	for _, tc := range []struct {
		expr string
		cust string
		want any
	}{
		{"${view:customer-totals:${header.customerId}.total}", "alice", 520.0},
		{"${view:lib:customer-totals:${header.customerId}.orders}", "alice", int64(4)},
		{"${view:customer-totals:${header.customerId}.total}", "missing", nil},
		{"${view:customer-totals:bob@example.com.total}", "", 50.0},
		{"${view:customer-totals:bob@example.com}", "", vr.rows["customer-totals"]["bob@example.com"]},
		{"${${view:customer-totals:${header.customerId}.total} >= 500 ? 'vip' : 'standard'}", "alice", "vip"},
		{"${${view:customer-totals:${header.customerId}.total} >= 500 ? 'vip' : 'standard'}", "bob@example.com", "standard"},
	} {
		x, err := compileExpressionIn(fp, "simple", tc.expr)
		if err != nil {
			t.Fatalf("compile(%s): %v", tc.expr, err)
		}
		msg := message.New(nil)
		msg["customerId"] = tc.cust
		got, err := x.value(msg, context.Background())
		if err != nil {
			t.Fatalf("eval(%s): %v", tc.expr, err)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("eval(%s, cust=%q) = %#v, want %#v", tc.expr, tc.cust, got, tc.want)
		}
	}

	// Undeclared view in Simple expression fails at compile time.
	if _, err := compileExpressionIn(fp, "simple", "${view:unknown:alice.total}"); err == nil || !strings.Contains(err.Error(), `view "unknown" not found in dil.core.views`) {
		t.Errorf("expected undeclared view error, got %v", err)
	}
}
