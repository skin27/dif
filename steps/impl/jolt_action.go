package impl

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"dif/message"
	stepdef "dif/steps/definition"
)

// joltAction transforms a JSON body using a Jolt specification chain
// (shift, default, remove, modify-overwrite-beta, modify-default-beta,
// cardinality). The spec comes from resource (jolt:ref:<name>) or template.
type joltAction struct {
	ops []joltOp
}

type joltOp struct {
	Operation string `json:"operation"`
	Spec      any    `json:"spec"`
}

func newJoltAction(_ string, p stepdef.Params) (stepdef.Processor, error) {
	src := strings.TrimSpace(p["resource"].(string))
	if src == "" {
		src = strings.TrimSpace(p["template"].(string))
	}
	if src == "" {
		return nil, fmt.Errorf("set one of the options resource (jolt:ref:<name>) and template")
	}

	var ops []joltOp
	if strings.HasPrefix(src, "{") {
		var single joltOp
		if err := json.Unmarshal([]byte(src), &single); err != nil {
			return nil, fmt.Errorf("invalid Jolt specification: %w", err)
		}
		ops = []joltOp{single}
	} else {
		if err := json.Unmarshal([]byte(src), &ops); err != nil {
			return nil, fmt.Errorf("invalid Jolt specification: %w", err)
		}
	}
	if len(ops) == 0 {
		return nil, fmt.Errorf("Jolt specification must contain at least one operation")
	}
	for i, op := range ops {
		switch op.Operation {
		case "shift", "default", "remove", "modify-overwrite-beta", "modify-default-beta", "cardinality":
		default:
			return nil, fmt.Errorf("Jolt operation %d: unsupported operation %q", i+1, op.Operation)
		}
	}
	return joltAction{ops: ops}, nil
}

func (a joltAction) Process(_ context.Context, m message.Message) (message.Message, error) {
	body := bytesOf(m[message.Body])
	var data any
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, stepdef.Permanent(fmt.Errorf("jolt: body is not JSON: %w", err))
	}
	var err error
	for _, op := range a.ops {
		data, err = applyJoltOp(op, data)
		if err != nil {
			return nil, fmt.Errorf("jolt (%s): %w", op.Operation, err)
		}
	}
	out, err := json.Marshal(data)
	if err != nil {
		return nil, fmt.Errorf("jolt: marshal result: %w", err)
	}
	m[message.Body] = string(out)
	m[message.ContentType] = "application/json"
	return m, nil
}

func applyJoltOp(op joltOp, input any) (any, error) {
	switch op.Operation {
	case "shift":
		specMap, ok := op.Spec.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("shift spec must be a JSON object")
		}
		return joltShift(specMap, input), nil
	case "default":
		return joltDefault(op.Spec, joltDeepCopy(input)), nil
	case "remove":
		return joltRemove(op.Spec, joltDeepCopy(input)), nil
	case "modify-overwrite-beta":
		return joltModify(op.Spec, joltDeepCopy(input), true), nil
	case "modify-default-beta":
		return joltModify(op.Spec, joltDeepCopy(input), false), nil
	case "cardinality":
		return joltCardinality(op.Spec, joltDeepCopy(input)), nil
	default:
		return nil, fmt.Errorf("unsupported operation %q", op.Operation)
	}
}

// joltFrame tracks matched ancestor keys, wildcard captures, and values during
// a shift traversal. Index 0 is the current matched level, 1 is the parent, etc.
type joltFrame struct {
	key      string
	captures []string // captures[0] is the full key, captures[1..] are '*' groups
	val      any
}

func joltShift(spec map[string]any, input any) any {
	var root any
	frames := []joltFrame{{key: "", captures: []string{""}, val: input}}
	joltShiftWalk(spec, input, frames, &root)
	if root == nil {
		return map[string]any{}
	}
	return root
}

func joltShiftWalk(spec map[string]any, cur any, frames []joltFrame, root *any) {
	// 1. Handle literal constants (#value) and current-value (@) / current-key ($).
	for k, rhs := range spec {
		switch {
		case strings.HasPrefix(k, "#") && len(k) > 1:
			lit := k[1:]
			joltEmitRHS(rhs, lit, frames, root)
		case k == "@":
			joltEmitRHS(rhs, cur, frames, root)
		case k == "$":
			if len(frames) > 0 {
				joltEmitRHS(rhs, frames[0].key, frames, root)
			}
		case strings.HasPrefix(k, "$"):
			if idx, err := strconv.Atoi(k[1:]); err == nil && idx >= 0 && idx < len(frames) {
				joltEmitRHS(rhs, frames[idx].key, frames, root)
			}
		}
	}

	switch node := cur.(type) {
	case map[string]any:
		// First match explicit (non-wildcard) keys, then OR keys, then wildcard patterns, then "*".
		matchedKeys := map[string]bool{}
		for k, rhs := range spec {
			if joltSpecialLHS(k) || strings.Contains(k, "*") || strings.Contains(k, "|") {
				continue
			}
			val, exists := node[k]
			if !exists {
				continue
			}
			matchedKeys[k] = true
			nextFrames := append([]joltFrame{{key: k, captures: []string{k}, val: val}}, frames...)
			joltShiftMatch(rhs, val, nextFrames, root)
		}
		// OR patterns: "a|b|c"
		for k, rhs := range spec {
			if joltSpecialLHS(k) || strings.Contains(k, "*") || !strings.Contains(k, "|") {
				continue
			}
			for _, alt := range strings.Split(k, "|") {
				val, exists := node[alt]
				if !exists {
					continue
				}
				matchedKeys[alt] = true
				nextFrames := append([]joltFrame{{key: alt, captures: []string{alt}, val: val}}, frames...)
				joltShiftMatch(rhs, val, nextFrames, root)
			}
		}
		// Partial wildcard patterns (e.g. "prefix_*")
		for k, rhs := range spec {
			if joltSpecialLHS(k) || k == "*" || !strings.Contains(k, "*") {
				continue
			}
			re := joltWildcardRegex(k)
			for nk, val := range node {
				if matchedKeys[nk] {
					continue
				}
				if m := re.FindStringSubmatch(nk); m != nil {
					matchedKeys[nk] = true
					nextFrames := append([]joltFrame{{key: nk, captures: m, val: val}}, frames...)
					joltShiftMatch(rhs, val, nextFrames, root)
				}
			}
		}
		// Catch-all "*"
		if rhs, ok := spec["*"]; ok {
			for nk, val := range node {
				if matchedKeys[nk] {
					continue
				}
				nextFrames := append([]joltFrame{{key: nk, captures: []string{nk, nk}, val: val}}, frames...)
				joltShiftMatch(rhs, val, nextFrames, root)
			}
		}

	case []any:
		// Explicit array indices first, then "*".
		matchedIdx := map[int]bool{}
		for k, rhs := range spec {
			if joltSpecialLHS(k) || k == "*" {
				continue
			}
			idx, err := strconv.Atoi(k)
			if err != nil || idx < 0 || idx >= len(node) {
				continue
			}
			matchedIdx[idx] = true
			keyStr := strconv.Itoa(idx)
			nextFrames := append([]joltFrame{{key: keyStr, captures: []string{keyStr}, val: node[idx]}}, frames...)
			joltShiftMatch(rhs, node[idx], nextFrames, root)
		}
		if rhs, ok := spec["*"]; ok {
			for idx, val := range node {
				if matchedIdx[idx] {
					continue
				}
				keyStr := strconv.Itoa(idx)
				nextFrames := append([]joltFrame{{key: keyStr, captures: []string{keyStr, keyStr}, val: val}}, frames...)
				joltShiftMatch(rhs, val, nextFrames, root)
			}
		}
	}
}

func joltSpecialLHS(k string) bool {
	return k == "@" || k == "$" || strings.HasPrefix(k, "#") || (strings.HasPrefix(k, "$") && len(k) > 1)
}

func joltWildcardRegex(pattern string) *regexp.Regexp {
	parts := strings.Split(pattern, "*")
	for i, p := range parts {
		parts[i] = regexp.QuoteMeta(p)
	}
	return regexp.MustCompile("^" + strings.Join(parts, "(.*)") + "$")
}

func joltShiftMatch(rhs any, val any, frames []joltFrame, root *any) {
	switch r := rhs.(type) {
	case nil:
		return
	case string:
		joltSetPath(root, r, joltDeepCopy(val), frames)
	case []any:
		for _, item := range r {
			if dest, ok := item.(string); ok {
				joltSetPath(root, dest, joltDeepCopy(val), frames)
			}
		}
	case map[string]any:
		joltShiftWalk(r, val, frames, root)
	}
}

func joltEmitRHS(rhs any, val any, frames []joltFrame, root *any) {
	switch r := rhs.(type) {
	case nil:
		return
	case string:
		joltSetPath(root, r, joltDeepCopy(val), frames)
	case []any:
		for _, item := range r {
			if dest, ok := item.(string); ok {
				joltSetPath(root, dest, joltDeepCopy(val), frames)
			}
		}
	case map[string]any:
		joltShiftWalk(r, val, frames, root)
	}
}

type joltSeg struct {
	key      string
	isArray  bool
	isAppend bool
	idx      int
}

// joltParseDest parses a Jolt RHS path such as "items[&1].name" or "tags[]"
// into resolved path segments.
func joltParseDest(path string, frames []joltFrame) []joltSeg {
	if path == "" {
		return nil
	}
	var segs []joltSeg
	var cur strings.Builder
	flushKey := func() {
		if cur.Len() > 0 {
			segs = append(segs, joltSeg{key: joltResolveRef(cur.String(), frames)})
			cur.Reset()
		}
	}
	for i := 0; i < len(path); i++ {
		ch := path[i]
		if ch == '\\' && i+1 < len(path) {
			i++
			cur.WriteByte(path[i])
			continue
		}
		switch ch {
		case '.':
			flushKey()
		case '[':
			flushKey()
			end := strings.IndexByte(path[i+1:], ']')
			if end < 0 {
				cur.WriteByte(ch)
				continue
			}
			inside := path[i+1 : i+1+end]
			i = i + 1 + end
			if inside == "" {
				segs = append(segs, joltSeg{isArray: true, isAppend: true})
			} else {
				resolved := joltResolveRef(inside, frames)
				if idx, err := strconv.Atoi(resolved); err == nil && idx >= 0 {
					segs = append(segs, joltSeg{isArray: true, idx: idx})
				} else {
					segs = append(segs, joltSeg{key: resolved})
				}
			}
		default:
			cur.WriteByte(ch)
		}
	}
	flushKey()
	return segs
}

var joltRefPattern = regexp.MustCompile(`&\((\d+),(\d+)\)|&(\d*)|@\((\d+),([^)]+)\)`)

// joltResolveRef expands & / &N / &(N,M) / @(N,path) tokens in a destination key segment.
func joltResolveRef(s string, frames []joltFrame) string {
	if !strings.ContainsAny(s, "&@") {
		return s
	}
	return joltRefPattern.ReplaceAllStringFunc(s, func(tok string) string {
		m := joltRefPattern.FindStringSubmatch(tok)
		if m[1] != "" {
			level, _ := strconv.Atoi(m[1])
			group, _ := strconv.Atoi(m[2])
			if level >= 0 && level < len(frames) {
				if group >= 0 && group < len(frames[level].captures) {
					return frames[level].captures[group]
				}
			}
			return ""
		}
		if m[4] != "" {
			level, _ := strconv.Atoi(m[4])
			subpath := m[5]
			if level >= 0 && level < len(frames) {
				if v, ok := joltLookupPath(frames[level].val, subpath); ok {
					return fmt.Sprint(v)
				}
			}
			return ""
		}
		level := 0
		if m[3] != "" {
			level, _ = strconv.Atoi(m[3])
		}
		if level >= 0 && level < len(frames) {
			return frames[level].key
		}
		return ""
	})
}

func joltSetPath(root *any, path string, val any, frames []joltFrame) {
	segs := joltParseDest(path, frames)
	if len(segs) == 0 {
		*root = val
		return
	}
	*root = joltWriteSegs(*root, segs, val)
}

func joltWriteSegs(cur any, segs []joltSeg, val any) any {
	seg := segs[0]
	last := len(segs) == 1

	if seg.isArray {
		arr, _ := cur.([]any)
		if seg.isAppend {
			if last {
				return append(arr, val)
			}
			child := joltWriteSegs(nil, segs[1:], val)
			return append(arr, child)
		}
		for len(arr) <= seg.idx {
			arr = append(arr, nil)
		}
		if last {
			arr[seg.idx] = joltMergeLeaf(arr[seg.idx], val)
		} else {
			arr[seg.idx] = joltWriteSegs(arr[seg.idx], segs[1:], val)
		}
		return arr
	}

	obj, ok := cur.(map[string]any)
	if !ok {
		obj = map[string]any{}
	}
	if last {
		obj[seg.key] = joltMergeLeaf(obj[seg.key], val)
	} else {
		obj[seg.key] = joltWriteSegs(obj[seg.key], segs[1:], val)
	}
	return obj
}

func joltMergeLeaf(existing, val any) any {
	if existing == nil {
		return val
	}
	if arr, ok := existing.([]any); ok {
		return append(arr, val)
	}
	return []any{existing, val}
}

func joltDefault(spec, data any) any {
	switch s := spec.(type) {
	case map[string]any:
		switch d := data.(type) {
		case map[string]any:
			for k, sv := range s {
				if k == "*" {
					for dk, dv := range d {
						d[dk] = joltDefault(sv, dv)
					}
					continue
				}
				if dv, exists := d[k]; !exists || dv == nil {
					d[k] = joltDeepCopy(sv)
				} else {
					d[k] = joltDefault(sv, dv)
				}
			}
			return d
		case []any:
			if star, ok := s["*"]; ok {
				for i := range d {
					d[i] = joltDefault(star, d[i])
				}
			}
			return d
		case nil:
			return joltDeepCopy(s)
		default:
			return data
		}
	case []any:
		if data == nil {
			return joltDeepCopy(s)
		}
		if d, ok := data.([]any); ok {
			for i := 0; i < len(s); i++ {
				if i >= len(d) {
					d = append(d, joltDeepCopy(s[i]))
				} else if d[i] == nil {
					d[i] = joltDeepCopy(s[i])
				} else {
					d[i] = joltDefault(s[i], d[i])
				}
			}
			return d
		}
		return data
	default:
		if data == nil {
			return joltDeepCopy(spec)
		}
		return data
	}
}

func joltRemove(spec, data any) any {
	specMap, ok := spec.(map[string]any)
	if !ok {
		return data
	}
	switch d := data.(type) {
	case map[string]any:
		for k, sv := range specMap {
			if k == "*" {
				if _, isSub := sv.(map[string]any); isSub {
					for dk, dv := range d {
						d[dk] = joltRemove(sv, dv)
					}
				} else {
					for dk := range d {
						delete(d, dk)
					}
				}
				continue
			}
			if _, isSub := sv.(map[string]any); isSub {
				if dv, exists := d[k]; exists {
					d[k] = joltRemove(sv, dv)
				}
			} else {
				delete(d, k)
			}
		}
		return d
	case []any:
		if star, ok := specMap["*"]; ok {
			for i := range d {
				d[i] = joltRemove(star, d[i])
			}
		}
		for k, sv := range specMap {
			if idx, err := strconv.Atoi(k); err == nil && idx >= 0 && idx < len(d) {
				if _, isSub := sv.(map[string]any); isSub {
					d[idx] = joltRemove(sv, d[idx])
				}
			}
		}
		return d
	default:
		return data
	}
}

func joltModify(spec, data any, overwrite bool) any {
	specMap, ok := spec.(map[string]any)
	if !ok {
		return data
	}
	return joltModifyWalk(specMap, data, []any{data}, overwrite)
}

func joltModifyWalk(spec map[string]any, cur any, ancestors []any, overwrite bool) any {
	switch d := cur.(type) {
	case map[string]any:
		for k, sv := range spec {
			if k == "*" {
				if sub, ok := sv.(map[string]any); ok {
					for dk, dv := range d {
						d[dk] = joltModifyWalk(sub, dv, append([]any{dv}, ancestors...), overwrite)
					}
				}
				continue
			}
			if sub, ok := sv.(map[string]any); ok {
				existing, exists := d[k]
				if !exists || existing == nil {
					existing = map[string]any{}
					d[k] = existing
				}
				d[k] = joltModifyWalk(sub, existing, append([]any{existing}, ancestors...), overwrite)
				continue
			}
			if !overwrite {
				if existing, exists := d[k]; exists && existing != nil {
					continue
				}
			}
			if expr, ok := sv.(string); ok && strings.HasPrefix(expr, "=") {
				if res, ok := joltEvalModifier(expr[1:], d, ancestors); ok {
					d[k] = res
				}
			} else if expr, ok := sv.(string); ok && strings.HasPrefix(expr, "@") {
				if res, ok := joltResolveModifyArg(expr, d, ancestors); ok {
					d[k] = res
				}
			} else {
				d[k] = joltDeepCopy(sv)
			}
		}
		return d
	case []any:
		if star, ok := spec["*"]; ok {
			if sub, ok := star.(map[string]any); ok {
				for i, elem := range d {
					d[i] = joltModifyWalk(sub, elem, append([]any{elem}, ancestors...), overwrite)
				}
			}
		}
		return d
	default:
		return cur
	}
}

func joltEvalModifier(expr string, cur any, ancestors []any) (any, bool) {
	expr = strings.TrimSpace(expr)
	open := strings.IndexByte(expr, '(')
	if open < 0 || !strings.HasSuffix(expr, ")") {
		return nil, false
	}
	fn := strings.TrimSpace(expr[:open])
	rawArgs := joltSplitArgs(expr[open+1 : len(expr)-1])
	args := make([]any, 0, len(rawArgs))
	for _, ra := range rawArgs {
		if v, ok := joltResolveModifyArg(strings.TrimSpace(ra), cur, ancestors); ok {
			args = append(args, v)
		}
	}
	switch fn {
	case "toUpper":
		if len(args) == 1 {
			return strings.ToUpper(fmt.Sprint(args[0])), true
		}
	case "toLower":
		if len(args) == 1 {
			return strings.ToLower(fmt.Sprint(args[0])), true
		}
	case "trim":
		if len(args) == 1 {
			return strings.TrimSpace(fmt.Sprint(args[0])), true
		}
	case "concat":
		var b strings.Builder
		for _, a := range args {
			if a != nil {
				b.WriteString(fmt.Sprint(a))
			}
		}
		return b.String(), true
	case "join":
		if len(args) >= 2 {
			sep := fmt.Sprint(args[0])
			var parts []string
			for _, a := range args[1:] {
				if arr, ok := a.([]any); ok {
					for _, el := range arr {
						parts = append(parts, fmt.Sprint(el))
					}
				} else if a != nil {
					parts = append(parts, fmt.Sprint(a))
				}
			}
			return strings.Join(parts, sep), true
		}
	case "split":
		if len(args) == 2 {
			parts := strings.Split(fmt.Sprint(args[1]), fmt.Sprint(args[0]))
			out := make([]any, len(parts))
			for i, p := range parts {
				out[i] = p
			}
			return out, true
		}
	case "toString":
		if len(args) == 1 {
			return fmt.Sprint(args[0]), true
		}
	case "toInteger":
		if len(args) == 1 {
			if n, ok := joltToFloat(args[0]); ok {
				return int64(n), true
			}
		}
	case "toDouble":
		if len(args) == 1 {
			if n, ok := joltToFloat(args[0]); ok {
				return n, true
			}
		}
	case "toBoolean":
		if len(args) == 1 {
			switch x := args[0].(type) {
			case bool:
				return x, true
			case string:
				return strings.EqualFold(x, "true"), true
			}
		}
	case "intSum", "doubleSum":
		var sum float64
		for _, a := range args {
			if arr, ok := a.([]any); ok {
				for _, el := range arr {
					if n, ok := joltToFloat(el); ok {
						sum += n
					}
				}
			} else if n, ok := joltToFloat(a); ok {
				sum += n
			}
		}
		if fn == "intSum" {
			return int64(math.Round(sum)), true
		}
		return sum, true
	case "intSubtract":
		if len(args) == 2 {
			a, okA := joltToFloat(args[0])
			b, okB := joltToFloat(args[1])
			if okA && okB {
				return int64(math.Round(a - b)), true
			}
		}
	case "size":
		if len(args) == 1 {
			switch x := args[0].(type) {
			case string:
				return len([]rune(x)), true
			case []any:
				return len(x), true
			case map[string]any:
				return len(x), true
			}
		}
	case "firstElement":
		if len(args) == 1 {
			if arr, ok := args[0].([]any); ok && len(arr) > 0 {
				return arr[0], true
			}
		}
	case "lastElement":
		if len(args) == 1 {
			if arr, ok := args[0].([]any); ok && len(arr) > 0 {
				return arr[len(arr)-1], true
			}
		}
	case "notNull":
		for _, a := range args {
			if a != nil {
				return a, true
			}
		}
	}
	return nil, false
}

func joltResolveModifyArg(arg string, cur any, ancestors []any) (any, bool) {
	if arg == "" {
		return nil, false
	}
	if (strings.HasPrefix(arg, "'") && strings.HasSuffix(arg, "'")) ||
		(strings.HasPrefix(arg, `"`) && strings.HasSuffix(arg, `"`)) {
		return arg[1 : len(arg)-1], true
	}
	if arg == "@" {
		return cur, true
	}
	if strings.HasPrefix(arg, "@(") && strings.HasSuffix(arg, ")") {
		inner := arg[2 : len(arg)-1]
		levelStr, path, hasComma := strings.Cut(inner, ",")
		if !hasComma {
			return joltLookupPath(cur, inner)
		}
		level, err := strconv.Atoi(strings.TrimSpace(levelStr))
		if err != nil || level < 0 {
			return nil, false
		}
		// Level 1 is cur (ancestors[0]), level 2 is parent (ancestors[1]), etc.
		idx := level - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(ancestors) {
			return nil, false
		}
		return joltLookupPath(ancestors[idx], strings.TrimSpace(path))
	}
	if n, err := strconv.ParseFloat(arg, 64); err == nil {
		return n, true
	}
	if arg == "true" {
		return true, true
	}
	if arg == "false" {
		return false, true
	}
	return joltLookupPath(cur, arg)
}

func joltLookupPath(root any, path string) (any, bool) {
	if path == "" || path == "@" {
		return root, true
	}
	cur := root
	for _, seg := range strings.Split(path, ".") {
		switch node := cur.(type) {
		case map[string]any:
			v, ok := node[seg]
			if !ok {
				return nil, false
			}
			cur = v
		case []any:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(node) {
				return nil, false
			}
			cur = node[idx]
		default:
			return nil, false
		}
	}
	return cur, true
}

func joltSplitArgs(s string) []string {
	var args []string
	var cur strings.Builder
	depth := 0
	var quote byte
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			cur.WriteByte(ch)
			if ch == '\\' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
			} else if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '\'', '"':
			quote = ch
			cur.WriteByte(ch)
		case '(':
			depth++
			cur.WriteByte(ch)
		case ')':
			depth--
			cur.WriteByte(ch)
		case ',':
			if depth == 0 {
				args = append(args, cur.String())
				cur.Reset()
			} else {
				cur.WriteByte(ch)
			}
		default:
			cur.WriteByte(ch)
		}
	}
	if strings.TrimSpace(cur.String()) != "" {
		args = append(args, cur.String())
	}
	return args
}

func joltCardinality(spec, data any) any {
	if mode, ok := spec.(string); ok {
		switch strings.ToUpper(mode) {
		case "ONE":
			if arr, ok := data.([]any); ok {
				if len(arr) == 0 {
					return nil
				}
				return arr[0]
			}
			return data
		case "MANY":
			if data == nil {
				return []any{}
			}
			if _, ok := data.([]any); ok {
				return data
			}
			return []any{data}
		}
		return data
	}
	specMap, ok := spec.(map[string]any)
	if !ok {
		return data
	}
	switch d := data.(type) {
	case map[string]any:
		for k, sv := range specMap {
			if k == "*" {
				for dk, dv := range d {
					d[dk] = joltCardinality(sv, dv)
				}
				continue
			}
			if dv, exists := d[k]; exists {
				d[k] = joltCardinality(sv, dv)
			}
		}
		return d
	case []any:
		if star, ok := specMap["*"]; ok {
			for i := range d {
				d[i] = joltCardinality(star, d[i])
			}
		}
		return d
	default:
		return data
	}
}

func joltToFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case string:
		n, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return n, err == nil
	default:
		return 0, false
	}
}

func joltDeepCopy(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = joltDeepCopy(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = joltDeepCopy(val)
		}
		return out
	default:
		return v
	}
}
