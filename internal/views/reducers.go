package views

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	flowimpl "dif/flows/impl"
)

// MaxSetSize bounds the distinct values kept by a "set" reducer per key.
const MaxSetSize = 1000

// fieldState is the internal persisted state of one reduced field in a row.
// Storing Op alongside the accumulator allows offline readers (dif view --dir)
// to materialize persisted rows directly from channels.journal without needing
// the original .dil file.
type fieldState struct {
	Op       string  `json:"op"`
	Count    int64   `json:"count,omitempty"`
	Sum      float64 `json:"sum,omitempty"`
	Val      any     `json:"val,omitempty"`
	HasValue bool    `json:"hasValue,omitempty"`
	Items    []any   `json:"items,omitempty"`
}

// rowState is the internal persisted state of one row in a materialized view.
type rowState struct {
	Key    string                 `json:"key"`
	Order  []string               `json:"order,omitempty"`
	Fields map[string]*fieldState `json:"fields"`
}

func newRowState(key string, specs []flowimpl.ViewFieldSpec) *rowState {
	order := make([]string, len(specs))
	fields := make(map[string]*fieldState, len(specs))
	for i, s := range specs {
		order[i] = s.Name
		fields[s.Name] = &fieldState{Op: s.Op}
	}
	return &rowState{Key: key, Order: order, Fields: fields}
}

func (r *rowState) clone() *rowState {
	if r == nil {
		return nil
	}
	out := &rowState{
		Key:    r.Key,
		Order:  slices.Clone(r.Order),
		Fields: make(map[string]*fieldState, len(r.Fields)),
	}
	for k, f := range r.Fields {
		cp := *f
		cp.Val = deepCopy(f.Val)
		if f.Items != nil {
			cp.Items = make([]any, len(f.Items))
			for i, it := range f.Items {
				cp.Items[i] = deepCopy(it)
			}
		}
		out.Fields[k] = &cp
	}
	return out
}

func (f *fieldState) apply(val any, hasExpr bool) {
	switch f.Op {
	case flowimpl.ViewOpCount:
		if !hasExpr {
			f.Count++
			return
		}
		if val != nil && val != "" {
			f.Count++
		}
	case flowimpl.ViewOpSum:
		if n, ok := toNumber(val); ok {
			f.Sum += n
			f.HasValue = true
		}
	case flowimpl.ViewOpAvg:
		if n, ok := toNumber(val); ok {
			f.Sum += n
			f.Count++
			f.HasValue = true
		}
	case flowimpl.ViewOpMin:
		if val == nil || val == "" {
			return
		}
		cand := normalizeComparable(val)
		if !f.HasValue || compareValues(cand, f.Val) < 0 {
			f.Val = deepCopy(cand)
			f.HasValue = true
		}
	case flowimpl.ViewOpMax:
		if val == nil || val == "" {
			return
		}
		cand := normalizeComparable(val)
		if !f.HasValue || compareValues(cand, f.Val) > 0 {
			f.Val = deepCopy(cand)
			f.HasValue = true
		}
	case flowimpl.ViewOpFirst:
		if !f.HasValue && val != nil {
			f.Val = deepCopy(val)
			f.HasValue = true
		}
	case flowimpl.ViewOpLast:
		if val != nil {
			f.Val = deepCopy(val)
			f.HasValue = true
		}
	case flowimpl.ViewOpSet:
		if val == nil || val == "" {
			return
		}
		if len(f.Items) >= MaxSetSize {
			return
		}
		key := canonicalValueKey(val)
		for _, existing := range f.Items {
			if canonicalValueKey(existing) == key {
				return
			}
		}
		f.Items = append(f.Items, deepCopy(val))
		f.HasValue = true
	case flowimpl.ViewOpLatest:
		f.Val = deepCopy(val)
		f.HasValue = true
	}
}

func (f *fieldState) value() any {
	switch f.Op {
	case flowimpl.ViewOpCount:
		return f.Count
	case flowimpl.ViewOpSum:
		return f.Sum
	case flowimpl.ViewOpAvg:
		if f.Count == 0 {
			return float64(0)
		}
		return f.Sum / float64(f.Count)
	case flowimpl.ViewOpMin, flowimpl.ViewOpMax, flowimpl.ViewOpFirst, flowimpl.ViewOpLast, flowimpl.ViewOpLatest:
		if !f.HasValue {
			return nil
		}
		return deepCopy(f.Val)
	case flowimpl.ViewOpSet:
		out := make([]any, len(f.Items))
		for i, it := range f.Items {
			out[i] = deepCopy(it)
		}
		return out
	default:
		return deepCopy(f.Val)
	}
}

func (r *rowState) materialize() map[string]any {
	out := make(map[string]any, len(r.Fields)+1)
	out["key"] = r.Key
	for name, f := range r.Fields {
		out[name] = f.value()
	}
	return out
}

func toNumber(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return x, true
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case int32:
		return float64(x), true
	case int16:
		return float64(x), true
	case int8:
		return float64(x), true
	case uint:
		return float64(x), true
	case uint64:
		return float64(x), true
	case uint32:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func normalizeComparable(v any) any {
	if n, ok := toNumber(v); ok {
		return n
	}
	return v
}

func compareValues(a, b any) int {
	if a == nil && b == nil {
		return 0
	}
	if a == nil {
		return -1
	}
	if b == nil {
		return 1
	}
	if na, okA := toNumber(a); okA {
		if nb, okB := toNumber(b); okB {
			switch {
			case na < nb:
				return -1
			case na > nb:
				return 1
			default:
				return 0
			}
		}
	}
	if ba, okA := a.(bool); okA {
		if bb, okB := b.(bool); okB {
			switch {
			case !ba && bb:
				return -1
			case ba && !bb:
				return 1
			default:
				return 0
			}
		}
	}
	sa, sb := stringifyValue(a), stringifyValue(b)
	return strings.Compare(sa, sb)
}

func stringifyValue(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	case bool:
		return strconv.FormatBool(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case json.Number:
		return string(x)
	default:
		return fmt.Sprint(x)
	}
}

func canonicalValueKey(v any) string {
	if n, ok := toNumber(v); ok {
		return "n:" + strconv.FormatFloat(n, 'g', -1, 64)
	}
	if b, err := json.Marshal(v); err == nil {
		return "j:" + string(b)
	}
	return "s:" + fmt.Sprint(v)
}

func deepCopy(v any) any {
	switch x := v.(type) {
	case []byte:
		return append([]byte(nil), x...)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = deepCopy(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[k] = deepCopy(item)
		}
		return out
	default:
		return v
	}
}
