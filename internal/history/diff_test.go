package history

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"dif/message"
)

func TestStructuralPatchJSONRoundTrip(t *testing.T) {
	w := openWriter(t, t.TempDir(), Options{SnapshotEvery: 16})

	// Build a realistic JSON object body with sorted compact encoding (as json.Marshal produces).
	makeBody := func(segment, status string, fraudScore float64, legacy bool) string {
		obj := map[string]any{
			"customer": map[string]any{
				"id":      "C042",
				"name":    "Alice Example",
				"segment": segment,
				"address": map[string]any{
					"city":    "Utrecht",
					"country": "NL",
					"street":  "Stationsplein 1",
				},
			},
			"fraudScore": fraudScore,
			"items": []any{
				map[string]any{"sku": "SKU-1", "qty": 2, "price": 19.95},
				map[string]any{"sku": "SKU-2", "qty": 1, "price": 49.50},
			},
			"notes":  strings.Repeat("payload-padding-", 32),
			"order":  "ORD-1001",
			"status": status,
		}
		if legacy {
			obj["legacyFlag"] = true
		}
		b, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	m := message.New(makeBody("standard", "pending", 0.0, true))
	m["orderId"] = "ORD-1001"
	s := newSim(t, w, "orders", m)

	idEnrich := s.step("enrich", func(m message.Message) {
		m[message.Body] = makeBody("premium", "pending", 0.02, false)
	})
	idApprove := s.step("approve", func(m message.Message) {
		m[message.Body] = makeBody("premium", "approved", 0.02, false)
	})
	s.end(StatusExchangeCompleted)

	r := w.Reader()

	// Verify enrich emitted OpPatch with exact nested ops.
	trEnrich, err := r.Get(idEnrich)
	if err != nil {
		t.Fatal(err)
	}
	var bodyChange *Change
	for i := range trEnrich.Changes {
		if trEnrich.Changes[i].Key == message.Body {
			bodyChange = &trEnrich.Changes[i]
		}
	}
	if bodyChange == nil || bodyChange.Op != OpPatch || bodyChange.Format != PatchFormatJSON {
		t.Fatalf("enrich body change = %+v, want OpPatch with format %q", bodyChange, PatchFormatJSON)
	}
	gotOps := map[string]PatchOp{}
	for _, op := range bodyChange.Patch {
		gotOps[op.Path] = op
	}
	if len(gotOps) != 3 {
		t.Fatalf("patch ops = %+v, want 3 ops (customer.segment, fraudScore, legacyFlag)", bodyChange.Patch)
	}
	if op := gotOps["customer.segment"]; op.Op != OpSet || op.Value != "premium" {
		t.Errorf("customer.segment op = %+v", op)
	}
	if op := gotOps["fraudScore"]; op.Op != OpSet || valueText(op.Value) != "0.02" {
		t.Errorf("fraudScore op = %+v", op)
	}
	if op := gotOps["legacyFlag"]; op.Op != OpDelete {
		t.Errorf("legacyFlag op = %+v, want delete", op)
	}

	// Verify exact byte-for-byte message reconstruction at every state.
	for _, id := range s.ids {
		st, err := r.Message(id)
		if err != nil {
			t.Fatalf("Message(%s): %v", id, err)
		}
		if !reflect.DeepEqual(st.Message, s.want[id]) {
			t.Errorf("state %s:\n got body %v\nwant body %v", id, st.Message[message.Body], s.want[id][message.Body])
		}
	}

	// Verify Filter.Where matches nested patched fields.
	hits := all(t, r, Filter{Where: map[string]string{"body.customer.segment": "premium"}})
	if len(hits) != 1 || hits[0].ID != idEnrich {
		t.Errorf("Where(body.customer.segment=premium) = %d hits (%v), want only %s", len(hits), hits, idEnrich)
	}
	hits = all(t, r, Filter{Where: map[string]string{"body.status": "approved"}})
	if len(hits) != 1 || hits[0].ID != idApprove {
		t.Errorf("Where(body.status=approved) = %d hits, want only %s", len(hits), idApprove)
	}
}

func TestStructuralPatchMapRoundTrip(t *testing.T) {
	w := openWriter(t, t.TempDir(), Options{SnapshotEvery: 16})

	makePayload := func(tier string, score int64, keepExtra bool) map[string]any {
		m := map[string]any{
			"customer": map[string]any{
				"id":    "C099",
				"tier":  tier,
				"email": "alice@example.com",
				"bio":   strings.Repeat("map-padding-", 24),
			},
			"score":  score,
			"region": "eu-west",
			"raw":    []byte{1, 2, 3, 4},
		}
		if keepExtra {
			m["temp"] = "remove-me"
		}
		return m
	}

	m := message.New(makePayload("silver", int64(10), true))
	s := newSim(t, w, "maps", m)
	id1 := s.step("upgrade", func(m message.Message) {
		m[message.Body] = makePayload("gold", int64(99), false)
	})
	id2 := s.step("rescore", func(m message.Message) {
		m[message.Body] = makePayload("gold", int64(100), false)
	})
	s.end(StatusExchangeCompleted)

	r := w.Reader()
	tr1, err := r.Get(id1)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr1.Changes) != 1 || tr1.Changes[0].Op != OpPatch || tr1.Changes[0].Format != "" {
		t.Fatalf("map transition changes = %+v, want map OpPatch", tr1.Changes)
	}
	// Reconstruct both states and verify exact Go types (including int64 and []byte).
	for _, id := range []string{s.exec, id1, id2} {
		st, err := r.Message(id)
		if err != nil {
			t.Fatalf("Message(%s): %v", id, err)
		}
		if !reflect.DeepEqual(st.Message, s.want[id]) {
			t.Errorf("state %s:\n got %#v\nwant %#v", id, st.Message, s.want[id])
		}
	}
}

func TestStructuralPatchFallbacks(t *testing.T) {
	w := openWriter(t, t.TempDir(), Options{})

	// 1. Whitespace-formatted JSON string: json.Marshal cannot reproduce exact whitespace -> falls back to OpSet, exact lossless reconstruction.
	pretty1 := "{\n  \"a\": 1,\n  \"pad\": \"" + strings.Repeat("x", 400) + "\"\n}"
	pretty2 := "{\n  \"a\": 2,\n  \"pad\": \"" + strings.Repeat("x", 400) + "\"\n}"
	m := message.New(pretty1)
	s := newSim(t, w, "fallback", m)
	idPretty := s.step("pretty", func(m message.Message) { m[message.Body] = pretty2 })

	// 2. Non-JSON string (XML/plain text) -> falls back to OpSet.
	idXML := s.step("xml", func(m message.Message) { m[message.Body] = "<order><id>1</id></order>" })

	// 3. Map with dotted key -> falls back to OpSet cleanly without ambiguity.
	idDot1 := s.step("dot1", func(m message.Message) {
		m["cfg"] = map[string]any{"a.b": "1", "pad": strings.Repeat("p", 300)}
	})
	idDot2 := s.step("dot2", func(m message.Message) {
		m["cfg"] = map[string]any{"a.b": "2", "pad": strings.Repeat("p", 300)}
	})
	_ = idDot1

	r := w.Reader()
	for _, check := range []struct {
		id, key string
	}{
		{idPretty, message.Body},
		{idXML, message.Body},
		{idDot2, "cfg"},
	} {
		tr, err := r.Get(check.id)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range tr.Changes {
			if c.Key == check.key && c.Op != OpSet {
				t.Errorf("step %s key %s used %q, want fallback OpSet", check.id, check.key, c.Op)
			}
		}
	}
	for _, id := range s.ids {
		st, err := r.Message(id)
		if err != nil {
			t.Fatalf("Message(%s): %v", id, err)
		}
		if !reflect.DeepEqual(st.Message, s.want[id]) {
			t.Errorf("fallback state %s mismatch:\n got %#v\nwant %#v", id, st.Message[message.Body], s.want[id][message.Body])
		}
	}
}

func TestStructuralPatchStorageReduction(t *testing.T) {
	// 20 KB JSON body modified across 10 steps, changing 1 field per step.
	baseObj := map[string]any{
		"blob":   strings.Repeat("0123456789abcdef", 1280), // ~20 KiB
		"status": "step-0",
		"step":   0,
	}
	marshal := func(obj map[string]any) string {
		b, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	dir := t.TempDir()
	w := openWriter(t, dir, Options{SnapshotEvery: 32})
	m := message.New(marshal(baseObj))
	s := newSim(t, w, "bigjson", m)
	for i := 1; i <= 10; i++ {
		i := i
		s.step("s"+string(rune('0'+i)), func(m message.Message) {
			obj := map[string]any{
				"blob":   baseObj["blob"],
				"status": "step-" + string(rune('0'+i)),
				"step":   i,
			}
			m[message.Body] = marshal(obj)
		})
	}
	s.end(StatusExchangeCompleted)
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	stats := w.Stats()
	// Without OpPatch, 11 copies of a 20 KiB body would take > 220 KiB.
	// With OpPatch, 1 snapshot (~21 KiB) + 10 tiny patches (< 5 KiB total) should be well under 40 KiB.
	if stats.Bytes > 40<<10 {
		t.Fatalf("storage with OpPatch = %d bytes, expected dramatic reduction (< 40 KiB)", stats.Bytes)
	}
	// Verify every state reconstructs identically.
	r := w.Reader()
	for _, id := range s.ids {
		st, err := r.Message(id)
		if err != nil {
			t.Fatal(err)
		}
		if st.Message[message.Body] != s.want[id][message.Body] {
			t.Fatalf("reconstructed body mismatch at %s", id)
		}
	}
	// Also verify Timeline scan returns all transitions cleanly.
	tl, err := r.Timeline(context.Background(), Filter{MessageID: text(m, message.MessageID), Changes: true})
	if err != nil || len(tl) != 12 {
		t.Fatalf("Timeline len = %d, err = %v", len(tl), err)
	}
}
