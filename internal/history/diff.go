package history

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	"dif/internal/channels"
	"dif/message"
)

// Operations of a change, and why a value was left out.
const (
	OpSet    = "set"    // the key got this value
	OpDelete = "delete" // the key was removed
	OpAppend = "append" // the text of the key grew by this text

	OmittedSize = "size" // larger than the limit of the history
	OmittedType = "type" // of a type the encoding does not carry
)

// appendMin is the shortest text for which growth is stored as an append.
const appendMin = 16

// change is a Change as it is stored: the data of a frame is a list of them.
type change struct {
	Key     string          `json:"k"`
	Op      string          `json:"o"`
	Value   json.RawMessage `json:"v,omitempty"` // channels.EncodeValue
	Omitted string          `json:"x,omitempty"`
	Size    int64           `json:"z,omitempty"`
}

// snapshot returns the whole of m as changes: every key set, in the order of
// the keys. The state of the message is not part of it: a reader derives it.
func snapshot(m message.Message, maxValue int) []change {
	keys := make([]string, 0, len(m))
	for k := range m {
		if k != message.State {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	cs := make([]change, len(keys))
	for i, k := range keys {
		cs[i] = encodeChange(k, OpSet, m[k], maxValue)
	}
	return cs
}

// diff returns what changed from before to after, per key of the message, in
// the order of the keys. Values are compared as they are, not deeply copied:
// text and numbers by value, and bytes, maps and lists first by identity. A
// map or list that a step changed in place, rather than replaced, is therefore
// not seen as changed; the flow variables are, because a copy of a message
// has its own.
func diff(before, after message.Message, maxValue int) []change {
	var cs []change
	for k, v := range after {
		if k == message.State {
			continue
		}
		old, had := before[k]
		if had && same(old, v) {
			continue
		}
		if had {
			if o, ok := old.(string); ok && len(o) >= appendMin {
				if n, ok := v.(string); ok && len(n) > len(o) && strings.HasPrefix(n, o) {
					cs = append(cs, encodeChange(k, OpAppend, n[len(o):], maxValue))
					continue
				}
			}
		}
		cs = append(cs, encodeChange(k, OpSet, v, maxValue))
	}
	for k := range before {
		if _, ok := after[k]; !ok && k != message.State {
			cs = append(cs, change{Key: k, Op: OpDelete})
		}
	}
	slices.SortFunc(cs, func(a, b change) int { return strings.Compare(a.Key, b.Key) })
	return cs
}

// encodeChange encodes value v of key k. A value that is too large or of a
// type the encoding does not carry is left out, with why and its size.
func encodeChange(k, op string, v any, maxValue int) change {
	c := change{Key: k, Op: op}
	sized := false // a text or bytes: measured as it is, without encoding it
	switch x := v.(type) {
	case string:
		if sized = true; len(x) > maxValue {
			c.Omitted, c.Size = OmittedSize, int64(len(x))
			return c
		}
	case []byte:
		if sized = true; len(x) > maxValue {
			c.Omitted, c.Size = OmittedSize, int64(len(x))
			return c
		}
	}
	data, err := channels.EncodeValue(v)
	switch {
	case err != nil:
		c.Omitted = OmittedType
	case !sized && len(data) > maxValue: // any other value: measured as it is stored
		c.Omitted, c.Size = OmittedSize, int64(len(data))
	default:
		c.Value = data
	}
	return c
}

// same reports whether a and b are the same value of a message.
func same(a, b any) bool {
	switch x := a.(type) {
	case nil:
		return b == nil
	case string:
		y, ok := b.(string)
		return ok && x == y
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case int:
		y, ok := b.(int)
		return ok && x == y
	case int64:
		y, ok := b.(int64)
		return ok && x == y
	case float64:
		y, ok := b.(float64)
		return ok && x == y
	case []byte:
		y, ok := b.([]byte)
		if !ok || len(x) != len(y) || (x == nil) != (y == nil) {
			return false
		}
		return len(x) == 0 || &x[0] == &y[0] || bytes.Equal(x, y)
	}
	if b == nil {
		return false
	}
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if va.Type() != vb.Type() {
		return false
	}
	switch va.Kind() {
	case reflect.Map, reflect.Pointer, reflect.Chan, reflect.Func, reflect.UnsafePointer:
		if va.UnsafePointer() == vb.UnsafePointer() {
			return true
		}
	case reflect.Slice:
		if va.Len() == vb.Len() && va.UnsafePointer() == vb.UnsafePointer() {
			return true
		}
	}
	if va.Comparable() {
		return a == b
	}
	return reflect.DeepEqual(a, b)
}

// Change is one thing a transition changed in the message: a key that was
// set, deleted, or (a text that only grew) appended to.
type Change struct {
	Key string `json:"key"`
	Op  string `json:"op"` // OpSet, OpDelete or OpAppend
	// Value is the value the key was set to, with the type it had, or the
	// text that was appended; nil for a delete and for an omitted value.
	Value any `json:"value,omitempty"`
	// Omitted is why the value was not stored: OmittedSize or OmittedType;
	// "" when it was. Size is then its size in bytes, as far as known.
	Omitted string `json:"omitted,omitempty"`
	Size    int64  `json:"size,omitempty"`
}

// decodeChanges decodes the data of a frame.
func decodeChanges(data []byte) ([]change, error) {
	if len(data) == 0 {
		return nil, nil
	}
	var cs []change
	if err := json.Unmarshal(data, &cs); err != nil {
		return nil, fmt.Errorf("history: invalid changes: %w", err)
	}
	return cs, nil
}

// publicChanges returns stored changes with their values decoded.
func publicChanges(cs []change) ([]Change, error) {
	if len(cs) == 0 {
		return nil, nil
	}
	out := make([]Change, len(cs))
	for i, c := range cs {
		out[i] = Change{Key: c.Key, Op: c.Op, Omitted: c.Omitted, Size: c.Size}
		if c.Value != nil {
			v, err := channels.DecodeValue(c.Value)
			if err != nil {
				return nil, fmt.Errorf("history: value of %q: %w", c.Key, err)
			}
			out[i].Value = v
		}
	}
	return out, nil
}

// apply makes the changes cs to m. incomplete gets the keys whose value is
// not what it was, because a value was omitted.
func apply(m message.Message, incomplete map[string]bool, cs []change) error {
	for _, c := range cs {
		switch c.Op {
		case OpDelete:
			delete(m, c.Key)
			delete(incomplete, c.Key)
		case OpSet, OpAppend:
			if c.Omitted != "" {
				delete(m, c.Key)
				incomplete[c.Key] = true
				continue
			}
			v, err := channels.DecodeValue(c.Value)
			if err != nil {
				return fmt.Errorf("history: value of %q: %w", c.Key, err)
			}
			if c.Op == OpSet {
				m[c.Key] = v
				delete(incomplete, c.Key)
				continue
			}
			old, isText := m[c.Key].(string)
			suffix, _ := v.(string)
			if !isText && !incomplete[c.Key] {
				return fmt.Errorf("history: append to %q, which is not a text", c.Key)
			}
			if isText {
				m[c.Key] = old + suffix
			}
		default:
			return fmt.Errorf("history: unknown operation %q", c.Op)
		}
	}
	return nil
}

// valueText is a value as the text a search compares it with.
func valueText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}
