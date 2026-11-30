package history

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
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
	OpPatch  = "patch"  // nested fields of a JSON object or map were set or deleted

	// PatchFormatJSON marks an OpPatch whose target value is a JSON-object string.
	PatchFormatJSON = "json"

	OmittedSize = "size" // larger than the limit of the history
	OmittedType = "type" // of a type the encoding does not carry
)

// appendMin is the shortest text for which growth is stored as an append.
const appendMin = 16

// maxPatchDepth bounds recursive map diffing.
const maxPatchDepth = 32

// patchOp is one field-level operation inside an OpPatch change as stored on disk.
type patchOp struct {
	Path  string          `json:"p"`
	Op    string          `json:"o"`
	Value json.RawMessage `json:"v,omitempty"` // channels.EncodeValue
}

// change is a Change as it is stored: the data of a frame is a list of them.
type change struct {
	Key     string          `json:"k"`
	Op      string          `json:"o"`
	Format  string          `json:"f,omitempty"` // PatchFormatJSON for JSON-object string; "" for map[string]any
	Value   json.RawMessage `json:"v,omitempty"` // channels.EncodeValue
	Patch   []patchOp       `json:"p,omitempty"` // nested field operations for OpPatch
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
			if o, ok := old.(string); ok {
				if n, ok := v.(string); ok {
					if len(o) >= appendMin && len(n) > len(o) && strings.HasPrefix(n, o) {
						cs = append(cs, encodeChange(k, OpAppend, n[len(o):], maxValue))
						continue
					}
					if pc, ok := tryPatchJSON(k, o, n, maxValue); ok {
						cs = append(cs, pc)
						continue
					}
				}
			} else if om, ok := old.(map[string]any); ok {
				if nm, ok := v.(map[string]any); ok {
					if pc, ok := tryPatchMap(k, om, nm, maxValue); ok {
						cs = append(cs, pc)
						continue
					}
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

// PatchOp is one field-level change inside an OpPatch Change: a nested path
// (dot-separated, such as "customer.segment") that was set or deleted.
type PatchOp struct {
	Path  string `json:"path"`
	Op    string `json:"op"` // OpSet or OpDelete
	Value any    `json:"value,omitempty"`
}

// Change is one thing a transition changed in the message: a key that was
// set, deleted, appended to, or structurally patched.
type Change struct {
	Key string `json:"key"`
	Op  string `json:"op"` // OpSet, OpDelete, OpAppend or OpPatch
	// Format is PatchFormatJSON ("json") when an OpPatch targets a JSON-object
	// string, and "" when it targets a map[string]any.
	Format string `json:"format,omitempty"`
	// Value is the value the key was set to, with the type it had, or the
	// text that was appended; nil for a delete, patch, and for an omitted value.
	Value any `json:"value,omitempty"`
	// Patch lists the nested field operations of an OpPatch change.
	Patch []PatchOp `json:"patch,omitempty"`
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
		out[i] = Change{Key: c.Key, Op: c.Op, Format: c.Format, Omitted: c.Omitted, Size: c.Size}
		if c.Value != nil {
			v, err := channels.DecodeValue(c.Value)
			if err != nil {
				return nil, fmt.Errorf("history: value of %q: %w", c.Key, err)
			}
			out[i].Value = v
		}
		if len(c.Patch) > 0 {
			ops := make([]PatchOp, len(c.Patch))
			for j, p := range c.Patch {
				ops[j] = PatchOp{Path: p.Path, Op: p.Op}
				if p.Value != nil {
					v, err := channels.DecodeValue(p.Value)
					if err != nil {
						return nil, fmt.Errorf("history: patch value of %q.%s: %w", c.Key, p.Path, err)
					}
					ops[j].Value = v
				}
			}
			out[i].Patch = ops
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
		case OpPatch:
			if c.Omitted != "" {
				delete(m, c.Key)
				incomplete[c.Key] = true
				continue
			}
			if incomplete[c.Key] {
				continue
			}
			if err := applyPatchChange(m, c); err != nil {
				return err
			}
		default:
			return fmt.Errorf("history: unknown operation %q", c.Op)
		}
	}
	return nil
}

func applyPatchChange(m message.Message, c change) error {
	switch c.Format {
	case PatchFormatJSON:
		oldStr, ok := m[c.Key].(string)
		if !ok {
			return fmt.Errorf("history: json patch on %q, which is not a text", c.Key)
		}
		obj, ok := parseJSONObject(oldStr)
		if !ok {
			return fmt.Errorf("history: json patch on %q, which is not a JSON object", c.Key)
		}
		if err := applyPatchOps(obj, c.Patch); err != nil {
			return fmt.Errorf("history: patch %q: %w", c.Key, err)
		}
		b, err := json.Marshal(obj)
		if err != nil {
			return fmt.Errorf("history: marshal patched %q: %w", c.Key, err)
		}
		m[c.Key] = string(b)
		return nil
	case "":
		oldMap, ok := m[c.Key].(map[string]any)
		if !ok || oldMap == nil {
			return fmt.Errorf("history: map patch on %q, which is not a map", c.Key)
		}
		cloned := cloneMap(oldMap)
		if err := applyPatchOps(cloned, c.Patch); err != nil {
			return fmt.Errorf("history: patch %q: %w", c.Key, err)
		}
		m[c.Key] = cloned
		return nil
	default:
		return fmt.Errorf("history: unknown patch format %q", c.Format)
	}
}

func applyPatchOps(root map[string]any, ops []patchOp) error {
	for _, op := range ops {
		parts := strings.Split(op.Path, ".")
		if len(parts) == 0 {
			return fmt.Errorf("empty patch path")
		}
		cur := root
		missingParent := false
		for _, part := range parts[:len(parts)-1] {
			next, ok := cur[part].(map[string]any)
			if !ok || next == nil {
				if op.Op == OpDelete {
					missingParent = true
					break
				}
				next = map[string]any{}
				cur[part] = next
			}
			cur = next
		}
		if missingParent {
			continue
		}
		leaf := parts[len(parts)-1]
		switch op.Op {
		case OpDelete:
			delete(cur, leaf)
		case OpSet:
			v, err := channels.DecodeValue(op.Value)
			if err != nil {
				return fmt.Errorf("path %q: %w", op.Path, err)
			}
			cur[leaf] = v
		default:
			return fmt.Errorf("unknown patch op %q at %q", op.Op, op.Path)
		}
	}
	return nil
}

func cloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		if sub, ok := v.(map[string]any); ok && sub != nil {
			out[k] = cloneMap(sub)
		} else {
			out[k] = v
		}
	}
	return out
}

func parseJSONObject(s string) (map[string]any, bool) {
	if len(s) < 2 || s[0] != '{' {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, false
	}
	return m, true
}

// diffMaps computes recursive dot-separated field operations from oldMap to newMap.
// Returns false if any key is empty, contains a dot, or nesting exceeds maxPatchDepth.
func diffMaps(prefix string, oldMap, newMap map[string]any, ops *[]PatchOp, depth int) bool {
	if depth > maxPatchDepth {
		return false
	}
	for k, nv := range newMap {
		if k == "" || strings.ContainsRune(k, '.') {
			return false
		}
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		ov, had := oldMap[k]
		if had && same(ov, nv) {
			continue
		}
		if had {
			om, ok1 := ov.(map[string]any)
			nm, ok2 := nv.(map[string]any)
			if ok1 && ok2 && om != nil && nm != nil {
				if !diffMaps(path, om, nm, ops, depth+1) {
					return false
				}
				continue
			}
		}
		*ops = append(*ops, PatchOp{Path: path, Op: OpSet, Value: nv})
	}
	for k := range oldMap {
		if k == "" || strings.ContainsRune(k, '.') {
			return false
		}
		if _, ok := newMap[k]; !ok {
			path := k
			if prefix != "" {
				path = prefix + "." + k
			}
			*ops = append(*ops, PatchOp{Path: path, Op: OpDelete})
		}
	}
	return true
}

func encodePatchOps(ops []PatchOp) ([]patchOp, bool) {
	slices.SortFunc(ops, func(a, b PatchOp) int { return strings.Compare(a.Path, b.Path) })
	wire := make([]patchOp, len(ops))
	for i, op := range ops {
		wire[i] = patchOp{Path: op.Path, Op: op.Op}
		if op.Op == OpSet {
			data, err := channels.EncodeValue(op.Value)
			if err != nil {
				return nil, false
			}
			wire[i].Value = data
		}
	}
	return wire, true
}

func tryPatchMap(key string, oldMap, newMap map[string]any, maxValue int) (change, bool) {
	if oldMap == nil || newMap == nil {
		return change{}, false
	}
	var ops []PatchOp
	if !diffMaps("", oldMap, newMap, &ops, 0) || len(ops) == 0 {
		return change{}, false
	}
	wire, ok := encodePatchOps(ops)
	if !ok {
		return change{}, false
	}
	setChange := encodeChange(key, OpSet, newMap, maxValue)
	if setChange.Omitted != "" {
		return change{}, false
	}
	patchChange := change{Key: key, Op: OpPatch, Patch: wire}
	if len(appendChange(nil, patchChange)) >= len(appendChange(nil, setChange)) {
		return change{}, false
	}
	return patchChange, true
}

func tryPatchJSON(key, oldStr, newStr string, maxValue int) (change, bool) {
	if len(oldStr) < 2 || len(newStr) < 2 || oldStr[0] != '{' || newStr[0] != '{' || len(oldStr) > maxValue || len(newStr) > maxValue {
		return change{}, false
	}
	oldMap, ok := parseJSONObject(oldStr)
	if !ok {
		return change{}, false
	}
	newMap, ok := parseJSONObject(newStr)
	if !ok {
		return change{}, false
	}
	var ops []PatchOp
	if !diffMaps("", oldMap, newMap, &ops, 0) || len(ops) == 0 {
		return change{}, false
	}
	wire, ok := encodePatchOps(ops)
	if !ok {
		return change{}, false
	}
	// Verify exact lossless byte-for-byte reconstruction via apply + json.Marshal.
	if err := applyPatchOps(oldMap, wire); err != nil {
		return change{}, false
	}
	rebuilt, err := json.Marshal(oldMap)
	if err != nil || string(rebuilt) != newStr {
		return change{}, false
	}
	setChange := encodeChange(key, OpSet, newStr, maxValue)
	if setChange.Omitted != "" {
		return change{}, false
	}
	patchChange := change{Key: key, Op: OpPatch, Format: PatchFormatJSON, Patch: wire}
	if len(appendChange(nil, patchChange)) >= len(appendChange(nil, setChange)) {
		return change{}, false
	}
	return patchChange, true
}

func decodePatchValue(raw json.RawMessage) (any, error) {
	return channels.DecodeValue(raw)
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
