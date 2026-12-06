package service

import (
	"encoding/base64"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"unicode/utf8"

	"dif/internal/history"
	"dif/internal/redact"
	"dif/message"
)

// Body types of an inspected message: how its body is sent.
const (
	bodyString = "string" // a string, as it is
	bodyBytes  = "bytes"  // bytes that are valid UTF-8, sent as text
	bodyBase64 = "base64" // other bytes, sent as base64
	bodyJSON   = "json"   // a map, list, number or boolean, sent as JSON
	bodyNone   = "none"   // the message has no body
)

// inspectSide is one state of an answer of GET /inspect/states/{id}: the
// state, the transition that made it without its changes, and the message in
// it; or, for a parent that cannot be read, the state and an error code.
type inspectSide struct {
	State      string              `json:"state"`
	Transition *history.Transition `json:"transition,omitempty"`
	Message    *inspectMessage     `json:"message,omitempty"`
	Error      string              `json:"error,omitempty"`
}

// inspectAnswer is the answer with parent=true: parent is null when the
// transition has no parent.
type inspectAnswer struct {
	inspectSide
	Parent *inspectSide `json:"parent"`
}

// inspectMessage is a message as the inspect routes show it: its user headers
// and body, never its metadata, with credential headers masked and values cut
// to the caps.
type inspectMessage struct {
	Headers  map[string]any `json:"headers"`
	Body     any            `json:"body"`
	BodyType string         `json:"bodyType"`
	// Base64 lists the headers, and the paths inside map- and list-valued
	// headers, whose value is sent as base64: bytes that are not UTF-8.
	Base64 []string `json:"base64,omitempty"`
	// Masked lists the headers, and the paths inside map-valued headers,
	// whose value is "***".
	Masked []string `json:"masked"`
	// Incomplete lists the keys the history did not store: absent from
	// headers and body. A metadata key is never named: when any is
	// incomplete the list holds "metadata" once.
	Incomplete []string `json:"incomplete"`
	// Truncated lists the values that were cut or left out.
	Truncated []inspectCut `json:"truncated"`
}

// inspectCut is a value that was cut: Size is how large it is, Kept how much
// of it is sent; Kept 0 for a value left out, because its JSON is larger than
// the cap per value or because the answer budget was spent. A value that is
// not text or bytes, left out because the budget was spent, is not measured:
// its Size is 0.
type inspectCut struct {
	Key  string `json:"key"`
	Size int64  `json:"size"`
	Kept int64  `json:"kept"`
}

// masked is the value a credential takes in an answer.
const masked = "***"

// inspectView makes one side of an answer of the state st. Text and bytes are
// cut to valueBytes, other values whose JSON is larger are left out; budget
// is what remains of the answer budget, shared by the state and its parent,
// and is spent body first, then the headers by name. Once a value does not fit
// in it the budget is spent: that value and every one after it is left out,
// without being encoded. The transition's changes, which hold the values as
// stored, never leave, and neither does metadata, not even by name.
func inspectView(st history.State, valueBytes int, budget *int64) inspectSide {
	t := st.Transition
	t.Changes = nil
	view := &inspectMessage{
		Headers:    map[string]any{},
		Masked:     []string{},
		Incomplete: incompleteKeys(st.Incomplete),
		Truncated:  []inspectCut{},
	}
	// take returns what is sent of v, or false when it is left out; either
	// way what was cut is listed under key.
	take := func(key string, v any) (any, string, bool) {
		if *budget == 0 {
			view.Truncated = append(view.Truncated, inspectCut{Key: key, Size: textSize(v)})
			return nil, kindOf(v), false
		}
		c := capValue(v, valueBytes)
		switch {
		case c.cut && c.kept == 0:
			view.Truncated = append(view.Truncated, inspectCut{Key: key, Size: c.size})
			return nil, c.kind, false
		case c.sent > *budget:
			*budget = 0
			view.Truncated = append(view.Truncated, inspectCut{Key: key, Size: c.size})
			return nil, c.kind, false
		}
		*budget -= c.sent
		if c.cut {
			view.Truncated = append(view.Truncated, inspectCut{Key: key, Size: c.size, Kept: c.kept})
		}
		return c.out, c.kind, true
	}

	view.BodyType = bodyNone
	if body, ok := st.Message[message.Body]; ok && body != nil {
		out, kind, _ := take(message.Body, body)
		view.Body, view.BodyType = out, kind
	}
	keys := make([]string, 0, len(st.Message))
	for k := range st.Message {
		if k != message.Body && !message.IsMetadata(k) { // metadata never leaves
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		v := st.Message[k]
		var nested nestedMarks
		if redact.IsCredentialHeader(k) {
			nested.masked = []string{k}
			v = masked
		} else if *budget > 0 {
			switch v.(type) {
			case map[string]any, message.Message, []any: // bytes at the top follow capValue
				v, _ = nestedView(k, v, &nested)
			}
		}
		out, kind, ok := take(k, v)
		if !ok {
			continue
		}
		view.Headers[k] = out
		view.Masked = append(view.Masked, nested.masked...)
		if kind == bodyBase64 {
			view.Base64 = append(view.Base64, k)
		}
		view.Base64 = append(view.Base64, nested.base64...)
	}
	return inspectSide{State: t.ID, Transition: &t, Message: view}
}

// incompleteKeys is State.Incomplete without the names of metadata keys:
// when any is incomplete, "metadata" stands for them once, so that a client
// still sees that the message is not whole (a replay refuses it).
func incompleteKeys(keys []string) []string {
	out := make([]string, 0, len(keys))
	var meta bool
	for _, k := range keys {
		if message.IsMetadata(k) {
			meta = true
			continue
		}
		out = append(out, k)
	}
	if meta {
		out = append(out, "metadata")
		slices.Sort(out)
		out = slices.Compact(out)
	}
	return out
}

// nestedMarks collects the paths inside a header that nestedView masked or
// sent as base64.
type nestedMarks struct {
	masked, base64 []string
}

// nestedView returns v as a map- or list-valued header is sent: the values of
// keys that name a credential masked, at any depth, and bytes as text when
// they are UTF-8, else as base64. It adds the paths (path, then the keys and
// list indexes, joined by dots) of what it masked or sent as base64 to marks.
// It copies what it changes and leaves v as it is; changed reports whether it
// changed anything.
func nestedView(path string, v any, marks *nestedMarks) (out any, changed bool) {
	switch x := v.(type) {
	case message.Message:
		return nestedView(path, map[string]any(x), marks)
	case map[string]any:
		var copied map[string]any
		for _, k := range slices.Sorted(maps.Keys(x)) {
			child := path + "." + k
			nv, ch := any(masked), true
			if redact.IsCredentialHeader(k) {
				marks.masked = append(marks.masked, child)
			} else {
				nv, ch = nestedView(child, x[k], marks)
			}
			if !ch {
				continue
			}
			if copied == nil {
				copied = maps.Clone(x)
			}
			copied[k] = nv
		}
		if copied == nil {
			return x, false
		}
		return copied, true
	case []any:
		var copied []any
		for i, e := range x {
			nv, ch := nestedView(path+"."+strconv.Itoa(i), e, marks)
			if !ch {
				continue
			}
			if copied == nil {
				copied = slices.Clone(x)
			}
			copied[i] = nv
		}
		if copied == nil {
			return x, false
		}
		return copied, true
	case []byte:
		if utf8.Valid(x) {
			return string(x), true
		}
		marks.base64 = append(marks.base64, path)
		return base64.StdEncoding.EncodeToString(x), true
	}
	return v, false
}

// textSize is the size of text or bytes, without encoding anything; 0 for
// any other value, which would have to be encoded to be measured.
func textSize(v any) int64 {
	switch x := v.(type) {
	case string:
		return int64(len(x))
	case []byte:
		return int64(len(x))
	}
	return 0
}

// kindOf is the body type v would be sent as.
func kindOf(v any) string {
	switch x := v.(type) {
	case string:
		return bodyString
	case []byte:
		if utf8.Valid(x) {
			return bodyBytes
		}
		return bodyBase64
	}
	return bodyJSON
}

// capped is a value as an answer sends it.
type capped struct {
	out  any    // what is sent: a string, or JSON
	kind string // its body type
	sent int64  // the bytes it spends of the answer budget
	size int64  // the size of the value: of the text or bytes, else of its JSON
	kept int64  // how much of it is sent, when cut
	cut  bool   // cut to valueBytes, or left out when kept is 0
}

// capValue makes v what an answer sends: text and bytes cut to valueBytes
// (text on a UTF-8 boundary), any other value as JSON, left out when that is
// larger than valueBytes or cannot be made.
func capValue(v any, valueBytes int) capped {
	switch x := v.(type) {
	case string:
		c := capText(x, valueBytes)
		c.kind = bodyString
		return c
	case []byte:
		if utf8.Valid(x) {
			// Cut before the conversion, so that only what is sent is copied.
			n := min(len(x), valueBytes)
			for n < len(x) && n > 0 && !utf8.RuneStart(x[n]) {
				n--
			}
			c := capped{out: string(x[:n]), kind: bodyBytes, sent: int64(n), size: int64(len(x))}
			if n < len(x) {
				c.cut, c.kept = true, int64(n)
			}
			return c
		}
		c := capped{kind: bodyBase64, size: int64(len(x))}
		raw := x
		if len(raw) > valueBytes {
			raw, c.cut = raw[:valueBytes], true
			c.kept = int64(len(raw))
		}
		text := base64.StdEncoding.EncodeToString(raw)
		c.out, c.sent = text, int64(len(text))
		return c
	}
	data, err := json.Marshal(v)
	if err != nil {
		return capped{kind: bodyJSON, cut: true} // a value without a JSON form, such as NaN
	}
	if len(data) > valueBytes {
		return capped{kind: bodyJSON, size: int64(len(data)), cut: true}
	}
	return capped{out: json.RawMessage(data), kind: bodyJSON, sent: int64(len(data)), size: int64(len(data))}
}

// capText cuts s to at most n bytes, on a UTF-8 boundary.
func capText(s string, n int) capped {
	c := capped{out: s, sent: int64(len(s)), size: int64(len(s))}
	if len(s) <= n {
		return c
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	c.out, c.sent, c.kept, c.cut = s[:n], int64(n), int64(n), true
	return c
}
