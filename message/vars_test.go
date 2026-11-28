package message

import (
	"reflect"
	"sync"
	"testing"
)

func TestVarsHelpers(t *testing.T) {
	m := New("body")
	if v, ok := m.Var("missing"); ok || v != nil {
		t.Fatalf("Var(missing) = (%v, %v), want (nil, false)", v, ok)
	}
	if len(m.VarsCopy()) != 0 {
		t.Fatalf("VarsCopy on empty message = %v, want empty", m.VarsCopy())
	}

	m.SetVar("customerId", "C042")
	if !IsMetadata(Vars) {
		t.Fatalf("Vars %q must have metadata prefix", Vars)
	}
	for _, lookup := range []string{"customerId", "CUSTOMERID", "CustomerId"} {
		v, ok := m.Var(lookup)
		if !ok || v != "C042" {
			t.Errorf("Var(%q) = (%v, %v), want (C042, true)", lookup, v, ok)
		}
	}

	// Updating with different case replaces the prior key rather than duplicating it.
	m.SetVar("CustomerID", "C099")
	cp := m.VarsCopy()
	if len(cp) != 1 || cp["CustomerID"] != "C099" {
		t.Fatalf("VarsCopy after case-folded update = %v, want {CustomerID: C099}", cp)
	}

	// Mutating VarsCopy does not mutate m.
	cp["extra"] = "nope"
	if _, ok := m.Var("extra"); ok {
		t.Fatalf("mutating VarsCopy leaked into message")
	}

	// DeleteVar matches case-insensitively and removes metadata.vars when empty.
	m.DeleteVar("customerid")
	if _, ok := m.Var("CustomerID"); ok {
		t.Fatalf("DeleteVar did not remove variable")
	}
	if _, exists := m[Vars]; exists {
		t.Fatalf("expected metadata.vars key to be cleaned up when empty")
	}

	m.SetVar("a", 1)
	m.SetVar("b", 2)
	m.ClearVars()
	if len(m.VarsCopy()) != 0 {
		t.Fatalf("ClearVars left variables: %v", m.VarsCopy())
	}
}

func TestVarsClonedOnCopyAndChild(t *testing.T) {
	orig := New("root")
	orig.SetVar("k", "v1")

	cp := orig.Copy()
	cp.SetVar("k", "v2")
	cp.SetVar("branchOnly", true)

	child := orig.Child("child-body")
	child.SetVar("k", "v3")
	child.DeleteVar("k")

	if v, ok := orig.Var("k"); !ok || v != "v1" {
		t.Fatalf("orig.Var(k) = (%v, %v), want (v1, true)", v, ok)
	}
	if _, ok := orig.Var("branchOnly"); ok {
		t.Fatalf("Copy mutation leaked branchOnly into orig")
	}
	if !reflect.DeepEqual(cp.VarsCopy(), map[string]any{"k": "v2", "branchOnly": true}) {
		t.Fatalf("cp.VarsCopy() = %v", cp.VarsCopy())
	}
	if len(child.VarsCopy()) != 0 {
		t.Fatalf("child.VarsCopy() = %v, want empty", child.VarsCopy())
	}

	// Concurrent copies mutating variables must not race under -race.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		branch := orig.Copy()
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			branch.SetVar("worker", id)
			branch.SetVar("k", id)
			_ = branch.VarsCopy()
			branch.DeleteVar("worker")
		}(i)
	}
	wg.Wait()
	if v, ok := orig.Var("k"); !ok || v != "v1" {
		t.Fatalf("orig mutated after concurrent branch work: (%v, %v)", v, ok)
	}
}
