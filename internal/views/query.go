package views

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	stepdef "dif/steps/definition"
)

type predicate struct {
	field string
	op    string // =, ==, !=, >, >=, <, <=, contains
	lit   any
}

// ValidateQuery validates a ViewQuery expression without executing it.
func ValidateQuery(q stepdef.ViewQuery) error {
	if q.Limit < 0 {
		return fmt.Errorf("view query limit must be non-negative, got %d", q.Limit)
	}
	if strings.TrimSpace(q.Where) != "" {
		if _, err := parseWhere(q.Where); err != nil {
			return err
		}
	}
	if s := strings.TrimSpace(q.Sort); s != "" {
		field := strings.TrimLeft(s, "+-")
		if field == "" {
			return fmt.Errorf("view query sort %q has no field name", q.Sort)
		}
	}
	return nil
}

// ExecuteQuery filters, sorts and limits rows according to q.
func ExecuteQuery(rows []map[string]any, q stepdef.ViewQuery) ([]map[string]any, error) {
	if q.Limit < 0 {
		return nil, fmt.Errorf("view query limit must be non-negative, got %d", q.Limit)
	}
	var preds []predicate
	if strings.TrimSpace(q.Where) != "" {
		var err error
		if preds, err = parseWhere(q.Where); err != nil {
			return nil, err
		}
	}

	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if matchPredicates(row, preds) {
			out = append(out, row)
		}
	}

	sortSpec := strings.TrimSpace(q.Sort)
	if sortSpec != "" {
		desc := false
		field := sortSpec
		if strings.HasPrefix(field, "-") {
			desc = true
			field = field[1:]
		} else if strings.HasPrefix(field, "+") {
			field = field[1:]
		}
		if field == "" {
			return nil, fmt.Errorf("view query sort %q has no field name", q.Sort)
		}
		sort.SliceStable(out, func(i, j int) bool {
			va, okA := out[i][field]
			vb, okB := out[j][field]
			nilA := !okA || va == nil
			nilB := !okB || vb == nil
			if nilA && nilB {
				return stringifyValue(out[i]["key"]) < stringifyValue(out[j]["key"])
			}
			if nilA {
				return false // missing/nil values sort last
			}
			if nilB {
				return true
			}
			cmp := compareValues(va, vb)
			if cmp == 0 {
				return stringifyValue(out[i]["key"]) < stringifyValue(out[j]["key"])
			}
			if desc {
				return cmp > 0
			}
			return cmp < 0
		})
	} else {
		sort.SliceStable(out, func(i, j int) bool {
			return stringifyValue(out[i]["key"]) < stringifyValue(out[j]["key"])
		})
	}

	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

func parseWhere(expr string) ([]predicate, error) {
	parts, err := splitConjunction(expr)
	if err != nil {
		return nil, err
	}
	preds := make([]predicate, 0, len(parts))
	for _, part := range parts {
		p, err := parsePredicate(part)
		if err != nil {
			return nil, err
		}
		preds = append(preds, p)
	}
	return preds, nil
}

// splitConjunction splits expr on && outside single/double quotes.
func splitConjunction(expr string) ([]string, error) {
	var parts []string
	var quote byte
	escaped := false
	start := 0
	for i := 0; i < len(expr); i++ {
		ch := expr[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			continue
		}
		if ch == '&' && i+1 < len(expr) && expr[i+1] == '&' {
			seg := strings.TrimSpace(expr[start:i])
			if seg == "" {
				return nil, fmt.Errorf("invalid where clause %q: empty condition around &&", expr)
			}
			parts = append(parts, seg)
			i++
			start = i + 1
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("invalid where clause %q: unterminated string literal", expr)
	}
	tail := strings.TrimSpace(expr[start:])
	if tail == "" {
		return nil, fmt.Errorf("invalid where clause %q: trailing &&", expr)
	}
	parts = append(parts, tail)
	return parts, nil
}

func parsePredicate(s string) (predicate, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return predicate{}, fmt.Errorf("empty where predicate")
	}

	// Scan field name (everything up to whitespace or operator char).
	i := 0
	for i < len(s) && !isSpace(s[i]) && !isOpChar(s[i]) {
		i++
	}
	field := s[:i]
	if field == "" {
		return predicate{}, fmt.Errorf("invalid where predicate %q: missing field name", s)
	}
	rest := strings.TrimSpace(s[i:])
	if rest == "" {
		return predicate{}, fmt.Errorf("invalid where predicate %q: missing operator", s)
	}

	var op string
	switch {
	case strings.HasPrefix(rest, "=="):
		op, rest = "==", rest[2:]
	case strings.HasPrefix(rest, "!="):
		op, rest = "!=", rest[2:]
	case strings.HasPrefix(rest, ">="):
		op, rest = ">=", rest[2:]
	case strings.HasPrefix(rest, "<="):
		op, rest = "<=", rest[2:]
	case strings.HasPrefix(rest, "="):
		op, rest = "=", rest[1:]
	case strings.HasPrefix(rest, ">"):
		op, rest = ">", rest[1:]
	case strings.HasPrefix(rest, "<"):
		op, rest = "<", rest[1:]
	default:
		// Check keyword operator: contains
		if len(rest) > len("contains") && strings.EqualFold(rest[:len("contains")], "contains") && isSpace(rest[len("contains")]) {
			op, rest = "contains", rest[len("contains"):]
		} else {
			return predicate{}, fmt.Errorf("invalid where predicate %q: expected operator (=, ==, !=, >, >=, <, <=, contains)", s)
		}
	}

	rawLit := strings.TrimSpace(rest)
	if rawLit == "" {
		return predicate{}, fmt.Errorf("invalid where predicate %q: missing value after %s", s, op)
	}
	lit, err := parseLiteral(rawLit)
	if err != nil {
		return predicate{}, fmt.Errorf("invalid where predicate %q: %w", s, err)
	}
	return predicate{field: field, op: op, lit: lit}, nil
}

func isSpace(b byte) bool  { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }
func isOpChar(b byte) bool { return b == '=' || b == '!' || b == '>' || b == '<' }

func parseLiteral(raw string) (any, error) {
	if len(raw) >= 2 && (raw[0] == '"' || raw[0] == '\'') {
		q := raw[0]
		if raw[len(raw)-1] != q {
			return nil, fmt.Errorf("unterminated string literal %s", raw)
		}
		var b strings.Builder
		escaped := false
		for i := 1; i < len(raw)-1; i++ {
			ch := raw[i]
			if escaped {
				switch ch {
				case 'n':
					b.WriteByte('\n')
				case 't':
					b.WriteByte('\t')
				case 'r':
					b.WriteByte('\r')
				default:
					b.WriteByte(ch)
				}
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == q {
				return nil, fmt.Errorf("unexpected quote in literal %s", raw)
			}
			b.WriteByte(ch)
		}
		if escaped {
			return nil, fmt.Errorf("trailing escape in literal %s", raw)
		}
		return b.String(), nil
	}
	switch raw {
	case "true":
		return true, nil
	case "false":
		return false, nil
	case "null", "nil":
		return nil, nil
	}
	if n, err := strconv.ParseFloat(raw, 64); err == nil {
		return n, nil
	}
	return raw, nil
}

func matchPredicates(row map[string]any, preds []predicate) bool {
	for _, p := range preds {
		if !matchPredicate(row, p) {
			return false
		}
	}
	return true
}

func matchPredicate(row map[string]any, p predicate) bool {
	val, exists := row[p.field]
	if !exists {
		val = nil
	}
	switch p.op {
	case "=", "==":
		return valuesEqual(val, p.lit)
	case "!=":
		return !valuesEqual(val, p.lit)
	case ">":
		if val == nil || p.lit == nil {
			return false
		}
		return compareValues(val, p.lit) > 0
	case ">=":
		if val == nil || p.lit == nil {
			return false
		}
		return compareValues(val, p.lit) >= 0
	case "<":
		if val == nil || p.lit == nil {
			return false
		}
		return compareValues(val, p.lit) < 0
	case "<=":
		if val == nil || p.lit == nil {
			return false
		}
		return compareValues(val, p.lit) <= 0
	case "contains":
		if val == nil {
			return false
		}
		if items, ok := val.([]any); ok {
			for _, it := range items {
				if valuesEqual(it, p.lit) {
					return true
				}
			}
			return false
		}
		return strings.Contains(stringifyValue(val), stringifyValue(p.lit))
	default:
		return false
	}
}

func valuesEqual(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if na, okA := toNumber(a); okA {
		if nb, okB := toNumber(b); okB {
			return na == nb
		}
	}
	if ba, okA := a.(bool); okA {
		if bb, okB := b.(bool); okB {
			return ba == bb
		}
	}
	return stringifyValue(a) == stringifyValue(b)
}
