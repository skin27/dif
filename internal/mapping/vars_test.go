package mapping

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

func TestDifmapVarsAndStaticReads(t *testing.T) {
	inFmt := Format{Name: "In", MediaType: "application/json"}
	outFmt := Format{Name: "Out", MediaType: "application/json"}
	plan, err := Compile(context.Background(), Definition{
		Name:     "Merge",
		Input:    "In",
		Output:   "Out",
		Language: "difmap/1",
		Expression: `{
			customer: vars.customerId,
			upper: upper(vars["tier"]),
			nested: vars.order.id,
			raw: vars.rawBytes,
			hasNote: exists(vars.note),
			varCount: size(vars),
			name: payload.name
		}`,
	}, inFmt, outFmt, "test.dil", Limits{})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	wantReads := [][]string{{"customerId"}, {"tier"}, {"order"}, {"rawBytes"}, {"note"}}
	if got := plan.VarReads(); !reflect.DeepEqual(got, wantReads) {
		t.Fatalf("Plan.VarReads() = %v, want %v", got, wantReads)
	}

	vars := map[string]any{
		"CustomerID": "C042", // tests case-insensitive lookup
		"tier":       "gold",
		"order":      map[string]any{"id": "ORD-9"},
		"rawBytes":   []byte("hello"),
	}
	res, err := plan.ApplyWithVars(context.Background(), `{"name":"Alice"}`, "application/json", map[string]any{"X-H": "1"}, vars)
	if err != nil {
		t.Fatalf("ApplyWithVars: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(res), &got); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	want := map[string]any{
		"customer": "C042",
		"upper":    "GOLD",
		"nested":   "ORD-9",
		"raw":      "hello",
		"hasNote":  false,
		"varCount": float64(4),
		"name":     "Alice",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("result = %v, want %v", got, want)
	}

	// EvalExpression also exposes vars from message metadata.vars.
	ev, err := EvalExpression(context.Background(), `vars.customerId ++ "-" ++ payload.name`, `{"name":"Bob"}`, "application/json", map[string]any{
		"metadata.vars": map[string]any{"customerId": "C007"},
	}, Limits{})
	if err != nil || ev != "C007-Bob" {
		t.Fatalf("EvalExpression with vars = (%v, %v), want (C007-Bob, nil)", ev, err)
	}

	// vars is reserved and cannot be shadowed by let or lambda parameters.
	for _, bad := range []string{
		`let vars = 1; vars`,
		`payload.items map (vars) -> vars`,
	} {
		if _, err := Compile(context.Background(), Definition{
			Name: "Bad", Input: "In", Output: "Out", Language: "difmap/1", Expression: bad,
		}, inFmt, outFmt, "test.dil", Limits{}); err == nil {
			t.Errorf("expected error for reserved vars binding in %q", bad)
		}
	}
}
