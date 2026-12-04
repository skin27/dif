package impl_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	flowdef "dif/flows/definition"
	flowimpl "dif/flows/impl"
	"dif/internal/dilformat"
	"dif/internal/dilsyntax"
	"dif/internal/program"
	stepdef "dif/steps/definition"
)

const sampleViewDIL = `view customer-totals {
  from: "orders/charge"
  status: "completed"
  start: "beginning"
  durable: true
  key: "${header.customerId}"
  where: "${header.amount} > 0"
  maxKeys: 500
  fields: {
    orders: { op: "count" }
    total: { op: "sum", value: "${header.amount}" }
    avgOrder: { op: "avg", value: "${header.amount}" }
    minOrder: { op: "min", value: "${header.amount}" }
    maxOrder: { op: "max", value: "${header.amount}" }
    firstOrder: { op: "first", value: "${header.orderId}" }
    lastOrder: { op: "last", value: "${header.orderId}" }
    skus: { op: "set", value: "${header.sku}" }
    snapshot: { op: "latest" }
  }
}

flow orders {
  message as in
    -> passthrough as charge
}
`

func TestViewRoundTripFormats(t *testing.T) {
	jsonData, err := dilformat.ToJSON("sample.dil", "sample.dil", []byte(sampleViewDIL))
	if err != nil {
		t.Fatalf("ToJSON(.dil): %v", err)
	}
	wantDoc, err := flowimpl.DecodeDocument(jsonData)
	if err != nil {
		t.Fatalf("DecodeDocument: %v", err)
	}
	wantSpecs := wantDoc.ViewSpecs()
	if len(wantSpecs) != 1 {
		t.Fatalf("views = %d, want 1", len(wantSpecs))
	}
	v := wantSpecs[0]
	if err := v.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if v.Name != "customer-totals" || v.Flow != "orders" || v.Step != "charge" || !v.Durable || v.MaxKeys != 500 || v.Start != flowimpl.ViewStartBeginning || v.Status != stepdef.NodeCompleted {
		t.Fatalf("unexpected view spec: %+v", v)
	}
	if len(v.Fields) != 9 {
		t.Fatalf("fields = %d, want 9", len(v.Fields))
	}

	// Round-trip through .dil, YAML, and XML.
	for _, format := range []dilformat.Format{dilformat.FormatDIL, dilformat.FormatYAML, dilformat.FormatXML} {
		out, err := dilformat.FromJSON(jsonData, format)
		if err != nil {
			t.Fatalf("FromJSON(%s): %v", format, err)
		}
		back, err := dilformat.ToJSON("roundtrip."+string(format), "roundtrip."+string(format), out)
		if err != nil {
			t.Fatalf("ToJSON(%s): %v\n%s", format, err, out)
		}
		doc, err := flowimpl.DecodeDocument(back)
		if err != nil {
			t.Fatalf("DecodeDocument(%s): %v", format, err)
		}
		gotSpecs := doc.ViewSpecs()
		if len(gotSpecs) != 1 || !gotSpecs[0].Equal(v) {
			t.Errorf("round-trip %s mismatch:\ngot:  %+v\nwant: %+v", format, gotSpecs, v)
		}
	}
}

func TestViewContextualKeyword(t *testing.T) {
	// Using "view" as a flow id or step alias must still parse cleanly.
	src := `flow view {
  message as in
    -> passthrough as view
}
`
	f, err := dilsyntax.Parse("contextual.dil", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if _, err := dilsyntax.Lower("contextual.dil", f); err != nil {
		t.Fatalf("Lower: %v", err)
	}
}

func TestViewValidation(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "valid flow and step options",
			src: `view slash-flow {
  flow: "acme/orders"
  step: "pay/charge"
  status: "any"
  start: "latest"
  key: "${header.id}"
  fields: { n: { op: "count" } }
}`,
		},
		{
			name: "valid block step via from",
			src: `view block-step {
  from: "orders/pay/charge"
  key: "${header.id}"
  fields: { n: { op: "count" } }
}`,
		},
		{
			name: "invalid name with colon",
			src: `view "bad:name" {
  from: "orders/charge"
  key: "${header.id}"
  fields: { n: { op: "count" } }
}`,
			want: "name",
		},
		{
			name: "missing target",
			src: `view v {
  key: "${header.id}"
  fields: { n: { op: "count" } }
}`,
			want: "missing target",
		},
		{
			name: "both from and flow",
			src: `view v {
  from: "orders/charge"
  flow: "orders"
  key: "${header.id}"
  fields: { n: { op: "count" } }
}`,
			want: "not both",
		},
		{
			name: "from without slash",
			src: `view v {
  from: "orders"
  key: "${header.id}"
  fields: { n: { op: "count" } }
}`,
			want: "<flow>/<step>",
		},
		{
			name: "invalid status",
			src: `view v {
  from: "orders/charge"
  status: "done"
  key: "${header.id}"
  fields: { n: { op: "count" } }
}`,
			want: "completed, failed, any",
		},
		{
			name: "invalid start",
			src: `view v {
  from: "orders/charge"
  start: "middle"
  key: "${header.id}"
  fields: { n: { op: "count" } }
}`,
			want: "beginning, latest",
		},
		{
			name: "missing key",
			src: `view v {
  from: "orders/charge"
  fields: { n: { op: "count" } }
}`,
			want: "key expression is required",
		},
		{
			name: "empty fields",
			src: `view v {
  from: "orders/charge"
  key: "${header.id}"
  fields: {}
}`,
			want: "non-empty object",
		},
		{
			name: "reserved field name key",
			src: `view v {
  from: "orders/charge"
  key: "${header.id}"
  fields: { key: { op: "count" } }
}`,
			want: "reserved",
		},
		{
			name: "unknown op",
			src: `view v {
  from: "orders/charge"
  key: "${header.id}"
  fields: { n: { op: "median", value: "${header.x}" } }
}`,
			want: "unknown op",
		},
		{
			name: "sum missing value",
			src: `view v {
  from: "orders/charge"
  key: "${header.id}"
  fields: { total: { op: "sum" } }
}`,
			want: "requires a value expression",
		},
		{
			name: "unknown field",
			src: `view v {
  from: "orders/charge"
  key: "${header.id}"
  bogus: true
  fields: { n: { op: "count" } }
}`,
			want: "unknown field",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, err := dilformat.ToJSON("test.dil", "test.dil", []byte(tc.src))
			if err != nil {
				t.Fatalf("ToJSON: %v", err)
			}
			doc, err := flowimpl.DecodeDocument(data)
			if err != nil {
				t.Fatalf("DecodeDocument: %v", err)
			}
			specs := doc.ViewSpecs()
			if len(specs) != 1 {
				t.Fatalf("specs = %d, want 1", len(specs))
			}
			err = specs[0].Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestImportedViewsAndConflicts(t *testing.T) {
	dir := t.TempDir()
	lib := `view totals {
  from: "orders/charge"
  key: "${header.customerId}"
  fields: {
    orders: { op: "count" }
    total: { op: "sum", value: "${header.amount}" }
  }
}
`
	mainSrc := `import "lib.dil" as lib

flow orders {
  message as in -> passthrough as charge
}

flow api {
  message as in -> view:lib:totals(operation: "get", key: "${header.customerId}") as lookup
}
`
	if err := os.WriteFile(filepath.Join(dir, "lib.dil"), []byte(lib), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.dil"), []byte(mainSrc), 0600); err != nil {
		t.Fatal(err)
	}
	res, err := program.Resolve(context.Background(), []program.Source{{Name: "main.dil", Path: filepath.Join(dir, "main.dil")}}, program.Limits{})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(res.Views) != 1 || res.Views[0].View.Name != "totals" {
		t.Fatalf("resolved views = %+v", res.Views)
	}
	// Verify view binding on the lookup node.
	var bound map[string]stepdef.View
	for _, entry := range res.Flows {
		if entry.Plan.ID != "api" {
			continue
		}
		if _, err := entry.Plan.Build(flowimpl.Options{}, func(n *flowdef.Node) (stepdef.Processor, error) {
			if n.ID == "lookup" {
				bound, _ = n.Bindings[stepdef.ViewsBinding].(map[string]stepdef.View)
			}
			return nil, nil
		}); err != nil {
			t.Fatalf("Build(api): %v", err)
		}
	}
	wantView := stepdef.View{Name: "totals", Flow: "orders", Step: "charge", Status: stepdef.NodeCompleted, Start: flowimpl.ViewStartBeginning}
	if !reflect.DeepEqual(bound["lib:totals"], wantView) {
		t.Errorf("bound[lib:totals] = %+v, want %+v", bound["lib:totals"], wantView)
	}

	// Conflicting view declaration in another file must be rejected.
	conflict := `view totals {
  from: "orders/other"
  key: "${header.customerId}"
  fields: { orders: { op: "count" } }
}
`
	if err := os.WriteFile(filepath.Join(dir, "conflict.dil"), []byte(conflict), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = program.Resolve(context.Background(), []program.Source{
		{Name: "main.dil", Path: filepath.Join(dir, "main.dil")},
		{Name: "conflict.dil", Path: filepath.Join(dir, "conflict.dil")},
	}, program.Limits{})
	if err == nil || !strings.Contains(err.Error(), "conflicting view declaration") {
		t.Errorf("expected conflict error, got: %v", err)
	}
}
