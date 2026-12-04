package impl

import (
	"context"
	"fmt"
	"strings"

	"dif/message"
	stepdef "dif/steps/definition"
)

// Views are declarative materialized views declared in dil.core.views.
// The view:<name> action queries a view (get, list, query), and
// ${view:<name>:<key>} / ${view:<name>:<key>.<field>} reads a row or field in
// the Simple language.

func declaredViews(p stepdef.Params) (map[string]stepdef.View, bool) {
	views, ok := p[stepdef.ViewsBinding].(map[string]stepdef.View)
	return views, ok
}

func resolveViewName(p stepdef.Params, name string) (string, error) {
	if views, ok := declaredViews(p); ok {
		d, exists := views[name]
		if !exists {
			return "", fmt.Errorf("view %q not found in dil.core.views", name)
		}
		if d.Name != "" {
			return d.Name, nil
		}
		return name, nil
	}
	return name, nil
}

type viewAction struct {
	viewName  string
	operation string
	reader    stepdef.ViewReader
	channels  *Channels
	key       expression
	hasKey    bool
	where     expression
	hasWhere  bool
	sort      expression
	hasSort   bool
	limit     int
	header    string
	fallback  *expression
}

func newViewAction(_ string, p stepdef.Params) (stepdef.Processor, error) {
	rawName, _ := p["path"].(string)
	if rawName == "" {
		return nil, fmt.Errorf("no view name: want view:<name>")
	}
	canonical, err := resolveViewName(p, rawName)
	if err != nil {
		return nil, err
	}
	op := optString(p, "operation")
	if op == "" {
		op = "get"
	}
	// The views are read through the bound reader, else through those of the
	// step's runtime, which it then needs.
	a := &viewAction{viewName: canonical, operation: op, header: optString(p, "headerName")}
	if vr, ok := p[stepdef.ViewReaderBinding].(stepdef.ViewReader); ok && vr != nil {
		a.reader = vr
	} else if a.channels, err = channelRuntime(p); err != nil {
		return nil, err
	}
	flow := flowOf(p)
	if a.header != "" {
		if err := checkHeaderName(a.header); err != nil {
			return nil, err
		}
	}
	if keyExpr := optString(p, "key"); keyExpr != "" {
		if a.key, err = compileExpressionIn(flow, "simple", keyExpr); err != nil {
			return nil, fmt.Errorf("option key: %w", err)
		}
		a.hasKey = true
	}
	if op == "get" && !a.hasKey {
		return nil, fmt.Errorf("operation get requires option key")
	}
	if whereExpr := optString(p, "where"); whereExpr != "" {
		if a.where, err = compileExpressionIn(flow, "simple", whereExpr); err != nil {
			return nil, fmt.Errorf("option where: %w", err)
		}
		a.hasWhere = true
	}
	if sortExpr := optString(p, "sort"); sortExpr != "" {
		if a.sort, err = compileExpressionIn(flow, "simple", sortExpr); err != nil {
			return nil, fmt.Errorf("option sort: %w", err)
		}
		a.hasSort = true
	}
	if lim, ok := p["limit"].(int); ok {
		if lim < 0 {
			return nil, fmt.Errorf("option limit must be non-negative")
		}
		a.limit = lim
	}
	if def, ok := p["default"].(string); ok {
		x, err := compileExpressionIn(flow, "simple", def)
		if err != nil {
			return nil, fmt.Errorf("option default: %w", err)
		}
		a.fallback = &x
	}
	return a, nil
}

func (a *viewAction) getReader() (stepdef.ViewReader, error) {
	if a.reader != nil {
		return a.reader, nil
	}
	if a.channels != nil {
		if vr := a.channels.Views(); vr != nil {
			return vr, nil
		}
	}
	return nil, fmt.Errorf("view %q: no view runtime is attached", a.viewName)
}

func (a *viewAction) Process(ctx context.Context, m message.Message) (message.Message, error) {
	vr, err := a.getReader()
	if err != nil {
		return nil, err
	}
	var result any
	switch a.operation {
	case "get":
		key, err := a.key.eval(m, ctx)
		if err != nil {
			return nil, err
		}
		if key == "" {
			return nil, fmt.Errorf("view %s: the key is empty", a.viewName)
		}
		row, found, err := vr.Get(a.viewName, key)
		if err != nil {
			return nil, err
		}
		if !found {
			if a.fallback == nil {
				return m, nil
			}
			v, err := a.fallback.value(m, ctx)
			if err != nil {
				return nil, err
			}
			result = plainValue(v)
		} else {
			result = row
		}
	case "list":
		rows, err := vr.List(a.viewName)
		if err != nil {
			return nil, err
		}
		result = rowsToSlice(rows)
	case "query":
		q := stepdef.ViewQuery{Limit: a.limit}
		if a.hasWhere {
			if q.Where, err = a.where.eval(m, ctx); err != nil {
				return nil, err
			}
		}
		if a.hasSort {
			if q.Sort, err = a.sort.eval(m, ctx); err != nil {
				return nil, err
			}
		}
		rows, err := vr.Query(a.viewName, q)
		if err != nil {
			return nil, err
		}
		result = rowsToSlice(rows)
	default:
		return nil, fmt.Errorf("view %s: unknown operation %q", a.viewName, a.operation)
	}
	if a.header != "" {
		m[a.header] = result
	} else {
		m[message.Body] = result
	}
	return m, nil
}

func rowsToSlice(rows []map[string]any) []any {
	out := make([]any, len(rows))
	for i, r := range rows {
		out[i] = r
	}
	return out
}

// isViewFieldToken reports whether s looks like a view field identifier after a
// dot in ${view:<name>:<key>.<field>}.
func isViewFieldToken(s string) bool {
	if s == "" || strings.ContainsAny(s, string([]rune{phOpen, phClose})) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if i > 0 && !isAlpha && !isDigit && c != '-' {
			return false
		}
	}
	return true
}

// viewReference compiles ${view:<name>:<key>} and ${view:<name>:<key>.<field>},
// supporting imported <namespace>:<name> references and nested expressions such
// as ${view:customer-totals:${header.customerId}.total}.
func (c *compiler) viewReference(b *block, rest string) (evalFn, error) {
	name, keyAndField, ok := strings.Cut(rest, ":")
	var views map[string]stepdef.View
	var rt *Channels
	if c.flow != nil {
		views, rt = c.flow.views, c.flow.channels
	}
	// <namespace>:<name>:<key>[.<field>] when the flow sees a view by that name.
	if second, after, more := strings.Cut(keyAndField, ":"); ok && more && views != nil {
		if _, declared := views[name+":"+second]; declared {
			name, keyAndField = name+":"+second, after
		}
	}
	if !ok || name == "" || keyAndField == "" || strings.ContainsAny(name, string([]rune{phOpen, phClose})) {
		return nil, unsupported(b, "write ${view:<name>:<key>} or ${view:<name>:<key>.<field>}, with the view's name as it is")
	}

	canonical := name
	if views != nil {
		d, declared := views[name]
		if !declared {
			return nil, fmt.Errorf("%s: view %q not found in dil.core.views", b.src, name)
		}
		if d.Name != "" {
			canonical = d.Name
		}
	}

	// Split optional trailing .<field> outside nested placeholder tokens.
	keyText := keyAndField
	field := ""
	if dot := strings.LastIndexByte(keyAndField, '.'); dot > 0 && dot < len(keyAndField)-1 {
		cand := keyAndField[dot+1:]
		if isViewFieldToken(cand) {
			keyText = keyAndField[:dot]
			field = cand
		}
	}

	keyFn, err := c.template(b, keyText)
	if err != nil {
		return nil, err
	}
	var fullKeyFn evalFn
	if field != "" {
		if fullKeyFn, err = c.template(b, keyAndField); err != nil {
			return nil, err
		}
	}
	if rt == nil { // the views are those of the step's runtime
		return c.noRuntime(b)
	}

	return func(e *env) (any, error) {
		vr := rt.Views()
		if vr == nil {
			return nil, fmt.Errorf("%s: view %q has no view runtime", b.src, canonical)
		}
		k, err := keyFn(e)
		if err != nil {
			return nil, err
		}
		key := render(k)
		if key == "" {
			return nil, nil
		}
		row, found, err := vr.Get(canonical, key)
		if err != nil {
			return nil, err
		}
		if found {
			if field != "" {
				return row[field], nil
			}
			return row, nil
		}
		// If keyAndField contained a literal dot (e.g. an email key without a
		// field suffix), check whether the full text matches a row key.
		if field != "" && fullKeyFn != nil {
			fk, ferr := fullKeyFn(e)
			if ferr == nil {
				if fullRow, ok, gerr := vr.Get(canonical, render(fk)); gerr == nil && ok {
					return fullRow, nil
				}
			}
		}
		return nil, nil
	}, nil
}

// viewEffect describes what the view step does for static checks (flowcheck).
func viewEffect(p stepdef.Params) *stepdef.Effect {
	e := keepAll
	for _, opt := range []string{"key", "where", "sort"} {
		if s := optString(p, opt); s != "" {
			e.Reads = append(e.Reads, readsIn("simple", s, false)...)
			e.ReadsVars = append(e.ReadsVars, varReadsIn("simple", s, false)...)
		}
	}
	def, hasDefault := p["default"].(string)
	if hasDefault {
		e.Reads = append(e.Reads, readsIn("simple", def, false)...)
		e.ReadsVars = append(e.ReadsVars, varReadsIn("simple", def, false)...)
	}
	op := optString(p, "operation")
	if op == "" {
		op = "get"
	}
	header := optString(p, "headerName")
	switch op {
	case "get":
		if header == "" {
			e.KeepBody = false
		} else if hasDefault {
			e.Sets = []string{header}
		} else {
			e.MaySet = []string{header}
		}
	case "list", "query":
		if header == "" {
			e.KeepBody = false
		} else {
			e.Sets = []string{header}
		}
	default:
		return nil
	}
	return &e
}
