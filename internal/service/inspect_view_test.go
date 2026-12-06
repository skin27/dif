package service

import (
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"dif/internal/history"
	"dif/message"
)

// viewJSON makes the side of st with the given caps, and returns it as the
// JSON a client gets, decoded again.
func viewJSON(t *testing.T, st history.State, valueBytes int, budget int64) (map[string]any, string) {
	t.Helper()
	side := inspectView(st, valueBytes, &budget)
	data, err := json.Marshal(side)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out["message"].(map[string]any), string(data)
}

func TestInspectViewBodyTypes(t *testing.T) {
	notUTF8 := []byte{0xff, 0xfe, 0x00, 0x01}
	for _, tc := range []struct {
		name     string
		body     any
		hasBody  bool
		wantType string
		want     any
	}{
		{"string", "order 3", true, bodyString, "order 3"},
		{"bytes that are UTF-8", []byte("ordér 3"), true, bodyBytes, "ordér 3"},
		{"other bytes", notUTF8, true, bodyBase64, base64.StdEncoding.EncodeToString(notUTF8)},
		{"a map", map[string]any{"id": json.Number("3"), "ok": true}, true, bodyJSON, map[string]any{"id": 3.0, "ok": true}},
		{"a list", []any{"a", json.Number("1")}, true, bodyJSON, []any{"a", 1.0}},
		{"a number", json.Number("42"), true, bodyJSON, 42.0},
		{"an int", 7, true, bodyJSON, 7.0},
		{"a boolean", false, true, bodyJSON, false},
		{"nil", nil, true, bodyNone, nil},
		{"no body", nil, false, bodyNone, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := message.Message{"orderId": "order-3"}
			if tc.hasBody {
				m[message.Body] = tc.body
			}
			got, raw := viewJSON(t, history.State{Message: m}, 1<<10, 1<<20)
			if got["bodyType"] != tc.wantType || !reflect.DeepEqual(got["body"], tc.want) {
				t.Errorf("body = %#v (%v), want %#v (%s): %s", got["body"], got["bodyType"], tc.want, tc.wantType, raw)
			}
			if headers := got["headers"].(map[string]any); len(headers) != 1 || headers["orderId"] != "order-3" {
				t.Errorf("headers = %v", headers)
			}
		})
	}

	// A header of bytes follows the same rule, and is listed when it is base64.
	got, raw := viewJSON(t, history.State{Message: message.Message{"text": []byte("plain"), "blob": notUTF8, "n": 3, "list": []string{"a", "b"}}}, 1<<10, 1<<20)
	headers := got["headers"].(map[string]any)
	if headers["text"] != "plain" || headers["blob"] != base64.StdEncoding.EncodeToString(notUTF8) || headers["n"] != 3.0 || !reflect.DeepEqual(headers["list"], []any{"a", "b"}) {
		t.Errorf("headers = %v", headers)
	}
	if !reflect.DeepEqual(got["base64"], []any{"blob"}) {
		t.Errorf("base64 = %v: %s", got["base64"], raw)
	}
}

func TestInspectViewMasksAndLeavesMetadataOut(t *testing.T) {
	nested := map[string]any{
		"user":       "u1",
		"x-api-key":  "dummy-key",
		"deeper":     map[string]any{"Authorization": "Bearer dummy", "kind": "basic"},
		"list":       []any{map[string]any{"Cookie": "dummy-cookie"}, "x"},
		"untouched!": []any{"a"},
	}
	m := message.Message{
		message.Body:          "the body is not masked: Authorization: Bearer in-body",
		"Authorization":       "Bearer dummy-token",
		"proxy-authorization": map[string]any{"any": "thing"},
		"credentials":         nested,
		"orderId":             "order-3",
		message.Inbound:       map[string]any{"Authorization": "Bearer inbound-dummy"},
		message.Vars:          map[string]any{"secret": "var-value"},
		message.OriginalBody:  "original-body-value",
		message.Trail:         "flow:orders",
		message.State:         "1.20.0",
	}
	st := history.State{
		Transition: history.Transition{ID: "1.20.0", Status: "completed", Changes: []history.Change{{Key: "Authorization", Op: history.OpSet, Value: "Bearer dummy-token"}}},
		Message:    m,
		Incomplete: []string{"big"},
	}
	got, raw := viewJSON(t, st, 1<<10, 1<<20)
	headers := got["headers"].(map[string]any)
	if headers["Authorization"] != masked || headers["proxy-authorization"] != masked || headers["orderId"] != "order-3" {
		t.Errorf("headers = %v", headers)
	}
	creds := headers["credentials"].(map[string]any)
	if creds["user"] != "u1" || creds["x-api-key"] != masked || creds["deeper"].(map[string]any)["Authorization"] != masked ||
		creds["deeper"].(map[string]any)["kind"] != "basic" || creds["list"].([]any)[0].(map[string]any)["Cookie"] != masked {
		t.Errorf("credentials = %v", creds)
	}
	wantMasked := []any{"Authorization", "credentials.deeper.Authorization", "credentials.list.0.Cookie", "credentials.x-api-key", "proxy-authorization"}
	if !reflect.DeepEqual(got["masked"], wantMasked) {
		t.Errorf("masked = %v, want %v", got["masked"], wantMasked)
	}
	if !reflect.DeepEqual(got["incomplete"], []any{"big"}) || !reflect.DeepEqual(got["truncated"], []any{}) {
		t.Errorf("incomplete = %v, truncated = %v", got["incomplete"], got["truncated"])
	}
	if got["body"] != m[message.Body] {
		t.Errorf("body = %v", got["body"])
	}
	for _, leak := range []string{"metadata.", "dummy-token", "dummy-key", "Bearer dummy", "dummy-cookie", "inbound-dummy", "var-value", "original-body-value", `"changes"`} {
		if strings.Contains(raw, leak) {
			t.Errorf("the answer holds %q: %s", leak, raw)
		}
	}
	// The state's own message is left as it was.
	if nested["x-api-key"] != "dummy-key" || nested["deeper"].(map[string]any)["Authorization"] != "Bearer dummy" || st.Transition.Changes == nil {
		t.Error("inspectView changed the state it was given")
	}
}

func TestInspectViewCaps(t *testing.T) {
	// Text is cut on a UTF-8 boundary: "é" is two bytes, at bytes 1023 and 1024.
	long := strings.Repeat("a", 1023) + "é" + strings.Repeat("b", 2000)
	got, raw := viewJSON(t, history.State{Message: message.Message{message.Body: long}}, 1<<10, 1<<20)
	if got["body"] != strings.Repeat("a", 1023) || got["bodyType"] != bodyString {
		t.Errorf("cut body = %d bytes: %s", len(got["body"].(string)), raw)
	}
	if want := []any{map[string]any{"key": "body", "size": float64(len(long)), "kept": 1023.0}}; !reflect.DeepEqual(got["truncated"], want) {
		t.Errorf("truncated = %v, want %v", got["truncated"], want)
	}

	// Bytes as base64 are cut before they are encoded; a map whose JSON is
	// larger than the cap is left out.
	blob := append([]byte{0xff}, make([]byte, 3000)...)
	got, raw = viewJSON(t, history.State{Message: message.Message{
		message.Body: map[string]any{"text": strings.Repeat("x", 2000)},
		"blob":       blob,
		"small":      map[string]any{"a": "b"},
	}}, 1<<10, 1<<20)
	headers := got["headers"].(map[string]any)
	if got["body"] != nil || got["bodyType"] != bodyJSON || headers["blob"] != base64.StdEncoding.EncodeToString(blob[:1<<10]) || headers["small"] == nil {
		t.Errorf("answer = %s", raw)
	}
	truncated := got["truncated"].([]any)
	if len(truncated) != 2 || truncated[0].(map[string]any)["key"] != "body" || truncated[0].(map[string]any)["kept"] != 0.0 ||
		truncated[1].(map[string]any)["key"] != "blob" || truncated[1].(map[string]any)["size"] != 3001.0 || truncated[1].(map[string]any)["kept"] != 1024.0 {
		t.Errorf("truncated = %v", truncated)
	}

	// The budget is spent body first, then the headers by name: once a value
	// does not fit, it and everything after it is left out with kept 0.
	m := message.Message{message.Body: strings.Repeat("b", 100)}
	for _, k := range []string{"h1", "h2", "h3", "h4", "h5", "h6"} {
		m[k] = strings.Repeat("v", 100)
	}
	m["h0"] = "" // an empty value costs nothing
	budget := int64(350)
	side := inspectView(history.State{Message: m}, 1<<10, &budget)
	if side.Message.Body == nil || len(side.Message.Headers) != 3 || side.Message.Headers["h1"] == nil || side.Message.Headers["h2"] == nil || side.Message.Headers["h0"] != "" {
		t.Errorf("kept headers = %v", side.Message.Headers)
	}
	want := []inspectCut{{"h3", 100, 0}, {"h4", 100, 0}, {"h5", 100, 0}, {"h6", 100, 0}}
	if !reflect.DeepEqual(side.Message.Truncated, want) || budget != 0 {
		t.Errorf("truncated = %v (budget %d), want %v", side.Message.Truncated, budget, want)
	}
	// What remains is the parent's: a spent budget leaves its values out.
	parent := inspectView(history.State{Message: message.Message{message.Body: "x", "h": "y"}}, 1<<10, &budget)
	if parent.Message.Body != nil || parent.Message.BodyType != bodyString || len(parent.Message.Headers) != 0 || len(parent.Message.Truncated) != 2 {
		t.Errorf("parent after the budget = %+v", parent.Message)
	}
}

// TestInspectViewNestedBytes: bytes inside a map- or list-valued header follow
// the rule of a header of bytes: UTF-8 as text, else base64, listed by path.
func TestInspectViewNestedBytes(t *testing.T) {
	notUTF8 := []byte{0xff, 0xfe}
	got, raw := viewJSON(t, history.State{Message: message.Message{
		"parts": map[string]any{"text": []byte("plain"), "blob": notUTF8, "list": []any{notUTF8, []byte("ok"), "s"}},
		"top":   notUTF8,
	}}, 1<<10, 1<<20)
	parts := got["headers"].(map[string]any)["parts"].(map[string]any)
	b64 := base64.StdEncoding.EncodeToString(notUTF8)
	if parts["text"] != "plain" || parts["blob"] != b64 || !reflect.DeepEqual(parts["list"], []any{b64, "ok", "s"}) {
		t.Errorf("parts = %v", parts)
	}
	if want := []any{"parts.blob", "parts.list.0", "top"}; !reflect.DeepEqual(got["base64"], want) {
		t.Errorf("base64 = %v, want %v: %s", got["base64"], want, raw)
	}
}

// TestInspectViewIncompleteMetadata: an incomplete metadata key is never
// named; "metadata" stands for all of them, once.
func TestInspectViewIncompleteMetadata(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want []any
	}{
		{nil, []any{}},
		{[]string{"big", "body"}, []any{"big", "body"}},
		{[]string{"big", "metadata.inbound", "metadata.vars", "zeta"}, []any{"big", "metadata", "zeta"}},
		{[]string{"metadata.originalbody"}, []any{"metadata"}},
	} {
		got, raw := viewJSON(t, history.State{Message: message.Message{message.Body: "b"}, Incomplete: tc.in}, 1<<10, 1<<20)
		if !reflect.DeepEqual(got["incomplete"], tc.want) || strings.Contains(raw, "metadata.") {
			t.Errorf("incomplete %v = %v, want %v: %s", tc.in, got["incomplete"], tc.want, raw)
		}
	}
}

// countingValue counts how often it is encoded.
type countingValue struct{ calls *int }

func (c countingValue) MarshalJSON() ([]byte, error) {
	*c.calls++
	return []byte(`"value"`), nil
}

// TestInspectViewSpentBudget: once the budget is spent no value is encoded or
// copied any more; each is listed with kept 0, text with its size.
func TestInspectViewSpentBudget(t *testing.T) {
	var calls int
	budget := int64(0)
	side := inspectView(history.State{Message: message.Message{
		message.Body: countingValue{&calls},
		"map":        map[string]any{"v": countingValue{&calls}},
		"text":       "abc",
		"bytes":      []byte{0xff, 0xfe, 0xfd},
	}}, 1<<10, &budget)
	if calls != 0 {
		t.Errorf("%d values were encoded after the budget was spent", calls)
	}
	want := []inspectCut{{"body", 0, 0}, {"bytes", 3, 0}, {"map", 0, 0}, {"text", 3, 0}}
	if !reflect.DeepEqual(side.Message.Truncated, want) || side.Message.Body != nil || len(side.Message.Headers) != 0 || side.Message.BodyType != bodyJSON {
		t.Errorf("truncated = %v, message %+v", side.Message.Truncated, side.Message)
	}
	// With room, the same values are encoded once each.
	budget = 1 << 20
	inspectView(history.State{Message: message.Message{message.Body: countingValue{&calls}}}, 1<<10, &budget)
	if calls != 1 {
		t.Errorf("encoded %d times, want once", calls)
	}
}

// TestInspectViewCutsUTF8Bytes: bytes that are UTF-8 are cut on a rune
// boundary, as text is.
func TestInspectViewCutsUTF8Bytes(t *testing.T) {
	long := []byte(strings.Repeat("a", 1023) + "é" + strings.Repeat("b", 100))
	got, raw := viewJSON(t, history.State{Message: message.Message{message.Body: long}}, 1<<10, 1<<20)
	if got["body"] != strings.Repeat("a", 1023) || got["bodyType"] != bodyBytes {
		t.Errorf("cut bytes = %s", raw)
	}
	if want := []any{map[string]any{"key": "body", "size": float64(len(long)), "kept": 1023.0}}; !reflect.DeepEqual(got["truncated"], want) {
		t.Errorf("truncated = %v, want %v", got["truncated"], want)
	}
	short := []byte("ordér")
	if got, raw := viewJSON(t, history.State{Message: message.Message{message.Body: short}}, 1<<10, 1<<20); got["body"] != "ordér" || len(got["truncated"].([]any)) != 0 {
		t.Errorf("short bytes = %s", raw)
	}
}
