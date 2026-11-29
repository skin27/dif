package impl

import (
	"context"
	"testing"

	"dif/internal/channels"
	"dif/message"
	stepdef "dif/steps/definition"
)

func TestStoreCompensateUndoPutAndRemove(t *testing.T) {
	rt, err := NewChannels(channels.Config{})
	if err != nil {
		t.Fatalf("NewChannels: %v", err)
	}
	defer rt.Close()
	st, err := rt.DeclareStore("inventory", channels.StoreConfig{})
	if err != nil {
		t.Fatalf("DeclareStore: %v", err)
	}

	makeProc := func(op, key, val string, comp bool) stepdef.ActionProcessor {
		t.Helper()
		params := stepdef.Params{
			"path":            "inventory",
			"operation":       op,
			"key":             key,
			"value":           val,
			"compensate":      comp,
			ChannelRuntimeKey: rt,
		}
		p, err := newStoreAction("store:inventory", params)
		if err != nil {
			t.Fatalf("newStoreAction(%s): %v", op, err)
		}
		return p.(stepdef.ActionProcessor)
	}

	// 1. Put on absent key -> undo removes the key.
	var undos []func(context.Context) error
	ctx := stepdef.WithUndoRecorder(context.Background(), func(fn func(context.Context) error) {
		undos = append(undos, fn)
	})
	putNew := makeProc("put", "${header.sku}", "10", true)
	m := message.New("")
	m["sku"] = "SKU-NEW"
	if _, err := putNew.Process(ctx, m); err != nil {
		t.Fatalf("putNew: %v", err)
	}
	if v, ok, _ := st.Get("SKU-NEW"); !ok || v != "10" {
		t.Fatalf("expected SKU-NEW=10, got %v (ok=%v)", v, ok)
	}
	if len(undos) != 1 {
		t.Fatalf("expected 1 undo registered, got %d", len(undos))
	}
	if err := undos[0](context.Background()); err != nil {
		t.Fatalf("undo putNew: %v", err)
	}
	if _, ok, _ := st.Get("SKU-NEW"); ok {
		t.Fatalf("expected SKU-NEW to be removed after undo")
	}

	// 2. Put overwriting existing key -> undo restores prior value.
	undos = nil
	if err := st.Put("SKU-1", "50"); err != nil {
		t.Fatalf("seed SKU-1: %v", err)
	}
	m2 := message.New("")
	m2["sku"] = "SKU-1"
	putOverwrite := makeProc("put", "${header.sku}", "45", true)
	if _, err := putOverwrite.Process(ctx, m2); err != nil {
		t.Fatalf("putOverwrite: %v", err)
	}
	if v, ok, _ := st.Get("SKU-1"); !ok || v != "45" {
		t.Fatalf("expected SKU-1=45, got %v (ok=%v)", v, ok)
	}
	if err := undos[0](context.Background()); err != nil {
		t.Fatalf("undo putOverwrite: %v", err)
	}
	if v, ok, _ := st.Get("SKU-1"); !ok || v != "50" {
		t.Fatalf("expected SKU-1 restored to 50, got %v (ok=%v)", v, ok)
	}

	// 3. Remove existing key -> undo restores prior value.
	undos = nil
	rem := makeProc("remove", "${header.sku}", "", true)
	if _, err := rem.Process(ctx, m2); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, ok, _ := st.Get("SKU-1"); ok {
		t.Fatalf("expected SKU-1 removed")
	}
	if len(undos) != 1 {
		t.Fatalf("expected 1 undo for remove, got %d", len(undos))
	}
	if err := undos[0](context.Background()); err != nil {
		t.Fatalf("undo remove: %v", err)
	}
	if v, ok, _ := st.Get("SKU-1"); !ok || v != "50" {
		t.Fatalf("expected SKU-1 restored to 50 after remove undo, got %v (ok=%v)", v, ok)
	}

	// 4. compensate: false registers no undo.
	undos = nil
	putNoComp := makeProc("put", "${header.sku}", "99", false)
	if _, err := putNoComp.Process(ctx, m2); err != nil {
		t.Fatalf("putNoComp: %v", err)
	}
	if len(undos) != 0 {
		t.Fatalf("expected 0 undos when compensate=false, got %d", len(undos))
	}
}
