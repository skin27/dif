package impl

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"dif/message"
	stepdef "dif/steps/definition"
)

// jsltAction transforms a JSON body using a JSLT stylesheet. The stylesheet
// comes from resource (jslt:ref:<name>) or the stylesheet option.
type jsltAction struct {
	prog *jsltProgram
}

func newJSLTAction(_ string, p stepdef.Params) (stepdef.Processor, error) {
	src := strings.TrimSpace(p["resource"].(string))
	if src == "" {
		src = strings.TrimSpace(p["stylesheet"].(string))
	}
	if src == "" {
		return nil, fmt.Errorf("set one of the options resource (jslt:ref:<name>) and stylesheet")
	}
	prog, err := parseJSLT(src)
	if err != nil {
		return nil, fmt.Errorf("invalid JSLT stylesheet: %w", err)
	}
	return jsltAction{prog: prog}, nil
}

func (a jsltAction) Process(_ context.Context, m message.Message) (message.Message, error) {
	body := bytesOf(m[message.Body])
	var input any
	if err := json.Unmarshal(body, &input); err != nil {
		return nil, stepdef.Permanent(fmt.Errorf("jslt: body is not JSON: %w", err))
	}
	env := &jsltEnv{vars: map[string]any{}, funcs: a.prog.funcs}
	val, err := a.prog.eval(input, env)
	if err != nil {
		return nil, fmt.Errorf("jslt: %w", err)
	}
	if val == jsltUndefined {
		val = nil
	}
	out, err := json.Marshal(val)
	if err != nil {
		return nil, fmt.Errorf("jslt: marshal result: %w", err)
	}
	m[message.Body] = string(out)
	m[message.ContentType] = "application/json"
	return m, nil
}

// jsltUndefined marks a missing / omitted value (such as an if without else).
type jsltUndefType struct{}

var jsltUndefined = jsltUndefType{}

// --- Lexer ---

type jsltTokKind int

const (
	jTokEOF jsltTokKind = iota
	jTokIdent
	jTokVar // $ident
	jTokString
	jTokNumber
	jTokTrue
	jTokFalse
	jTokNull
	jTokIf
	jTokElse
	jTokFor
	jTokLet
	jTokDef
	jTokAnd
	jTokOr
	jTokNot
	jTokLBrace   // {
	jTokRBrace   // }
	jTokLBracket // [
	jTokRBracket // ]
	jTokLParen   // (
	jTokRParen   // )
	jTokColon    // :
	jTokComma    // ,
	jTokDot      // .
	jTokStar     // *
	jTokPlus     // +
	jTokMinus    // -
	jTokSlash    // /
	jTokAssign   // =
	jTokEQ       // ==
	jTokNE       // !=
	jTokLT       // <
	jTokLE       // <=
	jTokGT       // >
	jTokGE       // >=
)

type jsltTok struct {
	kind jsltTokKind
	val  string
	pos  int
}

func lexJSLT(src string) ([]jsltTok, error) {
	var toks []jsltTok
	i := 0
	n := len(src)
	for i < n {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '/' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		start := i
		switch c {
		case '{':
			toks = append(toks, jsltTok{jTokLBrace, "{", start})
			i++
		case '}':
			toks = append(toks, jsltTok{jTokRBrace, "}", start})
			i++
		case '[':
			toks = append(toks, jsltTok{jTokLBracket, "[", start})
			i++
		case ']':
			toks = append(toks, jsltTok{jTokRBracket, "]", start})
			i++
		case '(':
			toks = append(toks, jsltTok{jTokLParen, "(", start})
			i++
		case ')':
			toks = append(toks, jsltTok{jTokRParen, ")", start})
			i++
		case ':':
			toks = append(toks, jsltTok{jTokColon, ":", start})
			i++
		case ',':
			toks = append(toks, jsltTok{jTokComma, ",", start})
			i++
		case '.':
			toks = append(toks, jsltTok{jTokDot, ".", start})
			i++
		case '*':
			toks = append(toks, jsltTok{jTokStar, "*", start})
			i++
		case '+':
			toks = append(toks, jsltTok{jTokPlus, "+", start})
			i++
		case '-':
			toks = append(toks, jsltTok{jTokMinus, "-", start})
			i++
		case '/':
			toks = append(toks, jsltTok{jTokSlash, "/", start})
			i++
		case '=':
			if i+1 < n && src[i+1] == '=' {
				toks = append(toks, jsltTok{jTokEQ, "==", start})
				i += 2
			} else {
				toks = append(toks, jsltTok{jTokAssign, "=", start})
				i++
			}
		case '!':
			if i+1 < n && src[i+1] == '=' {
				toks = append(toks, jsltTok{jTokNE, "!=", start})
				i += 2
			} else {
				return nil, fmt.Errorf("unexpected '!' at offset %d", start)
			}
		case '<':
			if i+1 < n && src[i+1] == '=' {
				toks = append(toks, jsltTok{jTokLE, "<=", start})
				i += 2
			} else {
				toks = append(toks, jsltTok{jTokLT, "<", start})
				i++
			}
		case '>':
			if i+1 < n && src[i+1] == '=' {
				toks = append(toks, jsltTok{jTokGE, ">=", start})
				i += 2
			} else {
				toks = append(toks, jsltTok{jTokGT, ">", start})
				i++
			}
		case '"':
			i++
			var sb strings.Builder
			closed := false
			for i < n {
				ch := src[i]
				if ch == '"' {
					i++
					closed = true
					break
				}
				if ch == '\\' {
					i++
					if i >= n {
						return nil, fmt.Errorf("unterminated escape at offset %d", start)
					}
					switch src[i] {
					case '"', '\\', '/':
						sb.WriteByte(src[i])
					case 'b':
						sb.WriteByte('\b')
					case 'f':
						sb.WriteByte('\f')
					case 'n':
						sb.WriteByte('\n')
					case 'r':
						sb.WriteByte('\r')
					case 't':
						sb.WriteByte('\t')
					case 'u':
						if i+4 >= n {
							return nil, fmt.Errorf("invalid unicode escape at offset %d", i)
						}
						code, err := strconv.ParseUint(src[i+1:i+5], 16, 16)
						if err != nil {
							return nil, fmt.Errorf("invalid unicode escape at offset %d", i)
						}
						sb.WriteRune(rune(code))
						i += 4
					default:
						sb.WriteByte(src[i])
					}
					i++
					continue
				}
				sb.WriteByte(ch)
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated string at offset %d", start)
			}
			toks = append(toks, jsltTok{jTokString, sb.String(), start})
		case '$':
			i++
			nameStart := i
			for i < n && isJSLTIdentCont(src, i) {
				i++
			}
			if i == nameStart {
				return nil, fmt.Errorf("expected variable name after '$' at offset %d", start)
			}
			toks = append(toks, jsltTok{jTokVar, src[nameStart:i], start})
		default:
			if c >= '0' && c <= '9' {
				for i < n && src[i] >= '0' && src[i] <= '9' {
					i++
				}
				if i < n && src[i] == '.' && i+1 < n && src[i+1] >= '0' && src[i+1] <= '9' {
					i++
					for i < n && src[i] >= '0' && src[i] <= '9' {
						i++
					}
				}
				if i < n && (src[i] == 'e' || src[i] == 'E') {
					i++
					if i < n && (src[i] == '+' || src[i] == '-') {
						i++
					}
					for i < n && src[i] >= '0' && src[i] <= '9' {
						i++
					}
				}
				toks = append(toks, jsltTok{jTokNumber, src[start:i], start})
				continue
			}
			if isJSLTIdentStart(c) {
				for i < n && isJSLTIdentCont(src, i) {
					i++
				}
				word := src[start:i]
				kind := jTokIdent
				switch word {
				case "true":
					kind = jTokTrue
				case "false":
					kind = jTokFalse
				case "null":
					kind = jTokNull
				case "if":
					kind = jTokIf
				case "else":
					kind = jTokElse
				case "for":
					kind = jTokFor
				case "let":
					kind = jTokLet
				case "def":
					kind = jTokDef
				case "and":
					kind = jTokAnd
				case "or":
					kind = jTokOr
				case "not":
					kind = jTokNot
				}
				toks = append(toks, jsltTok{kind, word, start})
				continue
			}
			return nil, fmt.Errorf("unexpected character %q at offset %d", c, start)
		}
	}
	toks = append(toks, jsltTok{jTokEOF, "", n})
	return toks, nil
}

func isJSLTIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isJSLTIdentCont(src string, i int) bool {
	c := src[i]
	if isJSLTIdentStart(c) || (c >= '0' && c <= '9') {
		return true
	}
	// Allow hyphen inside identifiers (e.g. starts-with, is-string) only when
	// directly followed by a letter/underscore, so `a-b` works as ident while
	// `1-2` or `.a - .b` parses '-' as subtraction.
	if c == '-' && i+1 < len(src) && isJSLTIdentStart(src[i+1]) {
		return true
	}
	return false
}

// --- AST ---

type jsltProgram struct {
	funcs map[string]jsltFuncDef
	lets  []jsltLet
	expr  jsltExpr
}

type jsltFuncDef struct {
	params []string
	lets   []jsltLet
	body   jsltExpr
}

type jsltLet struct {
	name string
	expr jsltExpr
}

type jsltEnv struct {
	parent *jsltEnv
	vars   map[string]any
	funcs  map[string]jsltFuncDef
}

func (e *jsltEnv) child() *jsltEnv {
	return &jsltEnv{parent: e, vars: map[string]any{}, funcs: e.funcs}
}

func (e *jsltEnv) lookup(name string) (any, bool) {
	for cur := e; cur != nil; cur = cur.parent {
		if v, ok := cur.vars[name]; ok {
			return v, true
		}
	}
	return nil, false
}

func (p *jsltProgram) eval(ctx any, env *jsltEnv) (any, error) {
	for _, l := range p.lets {
		v, err := l.expr.eval(ctx, env)
		if err != nil {
			return nil, err
		}
		env.vars[l.name] = v
	}
	return p.expr.eval(ctx, env)
}

type jsltExpr interface {
	eval(ctx any, env *jsltEnv) (any, error)
}

type jsltLit struct{ val any }

func (e jsltLit) eval(any, *jsltEnv) (any, error) { return e.val, nil }

type jsltDot struct{}

func (jsltDot) eval(ctx any, _ *jsltEnv) (any, error) { return ctx, nil }

type jsltVarRef struct{ name string }

func (e jsltVarRef) eval(_ any, env *jsltEnv) (any, error) {
	if v, ok := env.lookup(e.name); ok {
		return v, nil
	}
	return nil, fmt.Errorf("undefined variable $%s", e.name)
}

type jsltField struct {
	target jsltExpr
	key    string
}

func (e jsltField) eval(ctx any, env *jsltEnv) (any, error) {
	v, err := e.target.eval(ctx, env)
	if err != nil {
		return nil, err
	}
	if obj, ok := v.(map[string]any); ok {
		if val, exists := obj[e.key]; exists {
			return val, nil
		}
	}
	return nil, nil
}

type jsltIndex struct {
	target jsltExpr
	index  jsltExpr
	slice  bool
	end    jsltExpr // optional for slice
}

func (e jsltIndex) eval(ctx any, env *jsltEnv) (any, error) {
	v, err := e.target.eval(ctx, env)
	if err != nil {
		return nil, err
	}
	if v == nil || v == jsltUndefined {
		return nil, nil
	}
	if e.slice {
		var start, end int
		hasStart := e.index != nil
		hasEnd := e.end != nil
		if hasStart {
			sv, err := e.index.eval(ctx, env)
			if err != nil {
				return nil, err
			}
			n, ok := jsltAsInt(sv)
			if !ok {
				return nil, fmt.Errorf("slice start must be integer")
			}
			start = n
		}
		if hasEnd {
			ev, err := e.end.eval(ctx, env)
			if err != nil {
				return nil, err
			}
			n, ok := jsltAsInt(ev)
			if !ok {
				return nil, fmt.Errorf("slice end must be integer")
			}
			end = n
		}
		switch x := v.(type) {
		case []any:
			if !hasEnd {
				end = len(x)
			}
			start, end = jsltClampSlice(start, end, len(x))
			return x[start:end], nil
		case string:
			rs := []rune(x)
			if !hasEnd {
				end = len(rs)
			}
			start, end = jsltClampSlice(start, end, len(rs))
			return string(rs[start:end]), nil
		}
		return nil, nil
	}

	idxVal, err := e.index.eval(ctx, env)
	if err != nil {
		return nil, err
	}
	switch x := v.(type) {
	case []any:
		idx, ok := jsltAsInt(idxVal)
		if !ok {
			return nil, fmt.Errorf("array index must be integer")
		}
		if idx < 0 {
			idx = len(x) + idx
		}
		if idx < 0 || idx >= len(x) {
			return nil, nil
		}
		return x[idx], nil
	case string:
		idx, ok := jsltAsInt(idxVal)
		if !ok {
			return nil, fmt.Errorf("string index must be integer")
		}
		rs := []rune(x)
		if idx < 0 {
			idx = len(rs) + idx
		}
		if idx < 0 || idx >= len(rs) {
			return nil, nil
		}
		return string(rs[idx]), nil
	case map[string]any:
		if k, ok := idxVal.(string); ok {
			return x[k], nil
		}
	}
	return nil, nil
}

func jsltClampSlice(start, end, n int) (int, int) {
	if start < 0 {
		start += n
	}
	if end < 0 {
		end += n
	}
	if start < 0 {
		start = 0
	}
	if end > n {
		end = n
	}
	if start > end {
		return end, end
	}
	return start, end
}

type jsltUnary struct {
	op   jsltTokKind
	expr jsltExpr
}

func (e jsltUnary) eval(ctx any, env *jsltEnv) (any, error) {
	v, err := e.expr.eval(ctx, env)
	if err != nil {
		return nil, err
	}
	switch e.op {
	case jTokNot:
		return !jsltTruthy(v), nil
	case jTokMinus:
		n, ok := jsltAsFloat(v)
		if !ok {
			return nil, fmt.Errorf("cannot negate %T", v)
		}
		return -n, nil
	}
	return nil, fmt.Errorf("unknown unary operator")
}

type jsltBinary struct {
	op          jsltTokKind
	left, right jsltExpr
}

func (e jsltBinary) eval(ctx any, env *jsltEnv) (any, error) {
	if e.op == jTokAnd {
		lv, err := e.left.eval(ctx, env)
		if err != nil {
			return nil, err
		}
		if !jsltTruthy(lv) {
			return false, nil
		}
		rv, err := e.right.eval(ctx, env)
		if err != nil {
			return nil, err
		}
		return jsltTruthy(rv), nil
	}
	if e.op == jTokOr {
		lv, err := e.left.eval(ctx, env)
		if err != nil {
			return nil, err
		}
		if jsltTruthy(lv) {
			return true, nil
		}
		rv, err := e.right.eval(ctx, env)
		if err != nil {
			return nil, err
		}
		return jsltTruthy(rv), nil
	}

	lv, err := e.left.eval(ctx, env)
	if err != nil {
		return nil, err
	}
	rv, err := e.right.eval(ctx, env)
	if err != nil {
		return nil, err
	}

	switch e.op {
	case jTokEQ:
		return jsltEqual(lv, rv), nil
	case jTokNE:
		return !jsltEqual(lv, rv), nil
	case jTokLT, jTokLE, jTokGT, jTokGE:
		cmp, ok := jsltCompare(lv, rv)
		if !ok {
			return false, nil
		}
		switch e.op {
		case jTokLT:
			return cmp < 0, nil
		case jTokLE:
			return cmp <= 0, nil
		case jTokGT:
			return cmp > 0, nil
		case jTokGE:
			return cmp >= 0, nil
		}
	case jTokPlus:
		return jsltAdd(lv, rv)
	case jTokMinus:
		a, okA := jsltAsFloat(lv)
		b, okB := jsltAsFloat(rv)
		if !okA || !okB {
			return nil, fmt.Errorf("cannot subtract %T and %T", lv, rv)
		}
		return a - b, nil
	case jTokStar:
		a, okA := jsltAsFloat(lv)
		b, okB := jsltAsFloat(rv)
		if !okA || !okB {
			return nil, fmt.Errorf("cannot multiply %T and %T", lv, rv)
		}
		return a * b, nil
	case jTokSlash:
		a, okA := jsltAsFloat(lv)
		b, okB := jsltAsFloat(rv)
		if !okA || !okB {
			return nil, fmt.Errorf("cannot divide %T and %T", lv, rv)
		}
		if b == 0 {
			return nil, fmt.Errorf("division by zero")
		}
		return a / b, nil
	}
	return nil, fmt.Errorf("unknown binary operator")
}

type jsltIf struct {
	cond, thenExpr, elseExpr jsltExpr
}

func (e jsltIf) eval(ctx any, env *jsltEnv) (any, error) {
	c, err := e.cond.eval(ctx, env)
	if err != nil {
		return nil, err
	}
	if jsltTruthy(c) {
		return e.thenExpr.eval(ctx, env)
	}
	if e.elseExpr != nil {
		return e.elseExpr.eval(ctx, env)
	}
	return jsltUndefined, nil
}

type jsltLetExpr struct {
	lets []jsltLet
	body jsltExpr
}

func (e jsltLetExpr) eval(ctx any, env *jsltEnv) (any, error) {
	sub := env.child()
	for _, l := range e.lets {
		v, err := l.expr.eval(ctx, sub)
		if err != nil {
			return nil, err
		}
		sub.vars[l.name] = v
	}
	return e.body.eval(ctx, sub)
}

type jsltArrayLit struct {
	elems []jsltExpr
}

func (e jsltArrayLit) eval(ctx any, env *jsltEnv) (any, error) {
	out := make([]any, 0, len(e.elems))
	for _, el := range e.elems {
		v, err := el.eval(ctx, env)
		if err != nil {
			return nil, err
		}
		if v == jsltUndefined {
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

type jsltArrayFor struct {
	seq  jsltExpr
	lets []jsltLet
	body jsltExpr
	cond jsltExpr // optional if (...)
}

func (e jsltArrayFor) eval(ctx any, env *jsltEnv) (any, error) {
	seqVal, err := e.seq.eval(ctx, env)
	if err != nil {
		return nil, err
	}
	items := jsltToSeq(seqVal)
	out := make([]any, 0, len(items))
	for _, item := range items {
		sub := env.child()
		for _, l := range e.lets {
			lv, err := l.expr.eval(item, sub)
			if err != nil {
				return nil, err
			}
			sub.vars[l.name] = lv
		}
		if e.cond != nil {
			cv, err := e.cond.eval(item, sub)
			if err != nil {
				return nil, err
			}
			if !jsltTruthy(cv) {
				continue
			}
		}
		v, err := e.body.eval(item, sub)
		if err != nil {
			return nil, err
		}
		if v == jsltUndefined {
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

type jsltObjPair struct {
	keyExpr jsltExpr
	valExpr jsltExpr
}

type jsltObjMatcher struct {
	exclude map[string]bool
	valExpr jsltExpr
}

type jsltObjectLit struct {
	lets    []jsltLet
	pairs   []jsltObjPair
	matcher *jsltObjMatcher
}

func (e jsltObjectLit) eval(ctx any, env *jsltEnv) (any, error) {
	sub := env.child()
	for _, l := range e.lets {
		lv, err := l.expr.eval(ctx, sub)
		if err != nil {
			return nil, err
		}
		sub.vars[l.name] = lv
	}
	out := map[string]any{}
	setKeys := map[string]bool{}
	for _, p := range e.pairs {
		kv, err := p.keyExpr.eval(ctx, sub)
		if err != nil {
			return nil, err
		}
		key := jsltToString(kv)
		setKeys[key] = true
		vv, err := p.valExpr.eval(ctx, sub)
		if err != nil {
			return nil, err
		}
		if vv == jsltUndefined {
			continue
		}
		out[key] = vv
	}
	if e.matcher != nil {
		if obj, ok := ctx.(map[string]any); ok {
			for k, v := range obj {
				if setKeys[k] || e.matcher.exclude[k] {
					continue
				}
				mv, err := e.matcher.valExpr.eval(v, sub)
				if err != nil {
					return nil, err
				}
				if mv == jsltUndefined {
					continue
				}
				out[k] = mv
			}
		}
	}
	return out, nil
}

type jsltObjectFor struct {
	seq     jsltExpr
	lets    []jsltLet
	keyExpr jsltExpr
	valExpr jsltExpr
	cond    jsltExpr
}

func (e jsltObjectFor) eval(ctx any, env *jsltEnv) (any, error) {
	seqVal, err := e.seq.eval(ctx, env)
	if err != nil {
		return nil, err
	}
	items := jsltToSeq(seqVal)
	out := map[string]any{}
	for _, item := range items {
		sub := env.child()
		for _, l := range e.lets {
			lv, err := l.expr.eval(item, sub)
			if err != nil {
				return nil, err
			}
			sub.vars[l.name] = lv
		}
		if e.cond != nil {
			cv, err := e.cond.eval(item, sub)
			if err != nil {
				return nil, err
			}
			if !jsltTruthy(cv) {
				continue
			}
		}
		kv, err := e.keyExpr.eval(item, sub)
		if err != nil {
			return nil, err
		}
		vv, err := e.valExpr.eval(item, sub)
		if err != nil {
			return nil, err
		}
		if vv == jsltUndefined {
			continue
		}
		out[jsltToString(kv)] = vv
	}
	return out, nil
}

type jsltCall struct {
	name string
	args []jsltExpr
}

func (e jsltCall) eval(ctx any, env *jsltEnv) (any, error) {
	vals := make([]any, len(e.args))
	for i, a := range e.args {
		v, err := a.eval(ctx, env)
		if err != nil {
			return nil, err
		}
		if v == jsltUndefined {
			v = nil
		}
		vals[i] = v
	}
	if fn, ok := env.funcs[e.name]; ok {
		if len(vals) != len(fn.params) {
			return nil, fmt.Errorf("function %s expects %d arguments, got %d", e.name, len(fn.params), len(vals))
		}
		sub := env.child()
		for i, pname := range fn.params {
			sub.vars[pname] = vals[i]
		}
		for _, l := range fn.lets {
			lv, err := l.expr.eval(ctx, sub)
			if err != nil {
				return nil, err
			}
			sub.vars[l.name] = lv
		}
		return fn.body.eval(ctx, sub)
	}
	return jsltBuiltin(e.name, vals)
}

// --- Parser ---

type jsltParser struct {
	toks []jsltTok
	pos  int
}

func parseJSLT(src string) (*jsltProgram, error) {
	toks, err := lexJSLT(src)
	if err != nil {
		return nil, err
	}
	p := &jsltParser{toks: toks}
	prog := &jsltProgram{funcs: map[string]jsltFuncDef{}}
	for {
		if p.peek().kind == jTokDef {
			name, fn, err := p.parseDef()
			if err != nil {
				return nil, err
			}
			prog.funcs[name] = fn
		} else if p.peek().kind == jTokLet {
			l, err := p.parseLet()
			if err != nil {
				return nil, err
			}
			prog.lets = append(prog.lets, l)
		} else {
			break
		}
	}
	expr, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != jTokEOF {
		return nil, fmt.Errorf("unexpected token %q at offset %d", p.peek().val, p.peek().pos)
	}
	prog.expr = expr
	return prog, nil
}

func (p *jsltParser) peek() jsltTok { return p.toks[p.pos] }
func (p *jsltParser) next() jsltTok {
	t := p.toks[p.pos]
	if p.pos < len(p.toks)-1 {
		p.pos++
	}
	return t
}
func (p *jsltParser) expect(kind jsltTokKind) (jsltTok, error) {
	t := p.peek()
	if t.kind != kind {
		return jsltTok{}, fmt.Errorf("unexpected token %q at offset %d", t.val, t.pos)
	}
	p.next()
	return t, nil
}

func (p *jsltParser) parseDef() (string, jsltFuncDef, error) {
	p.next() // def
	nameTok, err := p.expect(jTokIdent)
	if err != nil {
		return "", jsltFuncDef{}, err
	}
	if _, err := p.expect(jTokLParen); err != nil {
		return "", jsltFuncDef{}, err
	}
	var params []string
	if p.peek().kind != jTokRParen {
		for {
			pt, err := p.expect(jTokIdent)
			if err != nil {
				return "", jsltFuncDef{}, err
			}
			params = append(params, pt.val)
			if p.peek().kind == jTokComma {
				p.next()
				continue
			}
			break
		}
	}
	if _, err := p.expect(jTokRParen); err != nil {
		return "", jsltFuncDef{}, err
	}
	var lets []jsltLet
	for p.peek().kind == jTokLet {
		l, err := p.parseLet()
		if err != nil {
			return "", jsltFuncDef{}, err
		}
		lets = append(lets, l)
	}
	body, err := p.parseExpr()
	if err != nil {
		return "", jsltFuncDef{}, err
	}
	return nameTok.val, jsltFuncDef{params: params, lets: lets, body: body}, nil
}

func (p *jsltParser) parseLet() (jsltLet, error) {
	p.next() // let
	nameTok, err := p.expect(jTokIdent)
	if err != nil {
		return jsltLet{}, err
	}
	if _, err := p.expect(jTokAssign); err != nil {
		return jsltLet{}, err
	}
	expr, err := p.parseExpr()
	if err != nil {
		return jsltLet{}, err
	}
	return jsltLet{name: nameTok.val, expr: expr}, nil
}

func (p *jsltParser) parseExpr() (jsltExpr, error) {
	if p.peek().kind == jTokLet {
		var lets []jsltLet
		for p.peek().kind == jTokLet {
			l, err := p.parseLet()
			if err != nil {
				return nil, err
			}
			lets = append(lets, l)
		}
		body, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		return jsltLetExpr{lets: lets, body: body}, nil
	}
	if p.peek().kind == jTokIf {
		return p.parseIf()
	}
	return p.parseOr()
}

func (p *jsltParser) parseIf() (jsltExpr, error) {
	p.next() // if
	if _, err := p.expect(jTokLParen); err != nil {
		return nil, err
	}
	cond, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(jTokRParen); err != nil {
		return nil, err
	}
	thenExpr, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	var elseExpr jsltExpr
	if p.peek().kind == jTokElse {
		p.next()
		elseExpr, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
	}
	return jsltIf{cond: cond, thenExpr: thenExpr, elseExpr: elseExpr}, nil
}

func (p *jsltParser) parseOr() (jsltExpr, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == jTokOr {
		p.next()
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		left = jsltBinary{op: jTokOr, left: left, right: right}
	}
	return left, nil
}

func (p *jsltParser) parseAnd() (jsltExpr, error) {
	left, err := p.parseComp()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == jTokAnd {
		p.next()
		right, err := p.parseComp()
		if err != nil {
			return nil, err
		}
		left = jsltBinary{op: jTokAnd, left: left, right: right}
	}
	return left, nil
}

func (p *jsltParser) parseComp() (jsltExpr, error) {
	left, err := p.parseAdd()
	if err != nil {
		return nil, err
	}
	for {
		k := p.peek().kind
		if k != jTokEQ && k != jTokNE && k != jTokLT && k != jTokLE && k != jTokGT && k != jTokGE {
			break
		}
		p.next()
		right, err := p.parseAdd()
		if err != nil {
			return nil, err
		}
		left = jsltBinary{op: k, left: left, right: right}
	}
	return left, nil
}

func (p *jsltParser) parseAdd() (jsltExpr, error) {
	left, err := p.parseMul()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == jTokPlus || p.peek().kind == jTokMinus {
		op := p.next().kind
		right, err := p.parseMul()
		if err != nil {
			return nil, err
		}
		left = jsltBinary{op: op, left: left, right: right}
	}
	return left, nil
}

func (p *jsltParser) parseMul() (jsltExpr, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == jTokStar || p.peek().kind == jTokSlash {
		op := p.next().kind
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		left = jsltBinary{op: op, left: left, right: right}
	}
	return left, nil
}

func (p *jsltParser) parseUnary() (jsltExpr, error) {
	if p.peek().kind == jTokMinus {
		p.next()
		e, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return jsltUnary{op: jTokMinus, expr: e}, nil
	}
	if p.peek().kind == jTokNot {
		// Distinguish unary `not expr` from function call `not(expr)`.
		if p.pos+1 < len(p.toks) && p.toks[p.pos+1].kind == jTokLParen {
			return p.parsePostfix()
		}
		p.next()
		e, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return jsltUnary{op: jTokNot, expr: e}, nil
	}
	return p.parsePostfix()
}

func (p *jsltParser) parsePostfix() (jsltExpr, error) {
	expr, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	for {
		switch p.peek().kind {
		case jTokDot:
			p.next()
			key, err := p.parseKeyName()
			if err != nil {
				return nil, err
			}
			expr = jsltField{target: expr, key: key}
		case jTokLBracket:
			p.next()
			if p.peek().kind == jTokColon {
				p.next()
				var end jsltExpr
				if p.peek().kind != jTokRBracket {
					end, err = p.parseExpr()
					if err != nil {
						return nil, err
					}
				}
				if _, err := p.expect(jTokRBracket); err != nil {
					return nil, err
				}
				expr = jsltIndex{target: expr, slice: true, end: end}
			} else {
				idx, err := p.parseExpr()
				if err != nil {
					return nil, err
				}
				if p.peek().kind == jTokColon {
					p.next()
					var end jsltExpr
					if p.peek().kind != jTokRBracket {
						end, err = p.parseExpr()
						if err != nil {
							return nil, err
						}
					}
					if _, err := p.expect(jTokRBracket); err != nil {
						return nil, err
					}
					expr = jsltIndex{target: expr, index: idx, slice: true, end: end}
				} else {
					if _, err := p.expect(jTokRBracket); err != nil {
						return nil, err
					}
					expr = jsltIndex{target: expr, index: idx}
				}
			}
		default:
			return expr, nil
		}
	}
}

func (p *jsltParser) parseKeyName() (string, error) {
	t := p.peek()
	switch t.kind {
	case jTokIdent, jTokString, jTokTrue, jTokFalse, jTokNull, jTokIf, jTokElse, jTokFor, jTokLet, jTokDef, jTokAnd, jTokOr, jTokNot:
		p.next()
		return t.val, nil
	default:
		return "", fmt.Errorf("expected field name after '.' at offset %d, got %q", t.pos, t.val)
	}
}

func (p *jsltParser) parsePrimary() (jsltExpr, error) {
	t := p.peek()
	switch t.kind {
	case jTokTrue:
		p.next()
		return jsltLit{true}, nil
	case jTokFalse:
		p.next()
		return jsltLit{false}, nil
	case jTokNull:
		p.next()
		return jsltLit{nil}, nil
	case jTokString:
		p.next()
		return jsltLit{t.val}, nil
	case jTokNumber:
		p.next()
		n, err := strconv.ParseFloat(t.val, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid number %q: %w", t.val, err)
		}
		return jsltLit{n}, nil
	case jTokDot:
		p.next()
		// Check whether a field name immediately follows (`.foo` or `."foo"`).
		nt := p.peek()
		if nt.kind == jTokIdent || nt.kind == jTokString ||
			(nt.kind >= jTokTrue && nt.kind <= jTokNot && nt.pos == t.pos+1) {
			key, err := p.parseKeyName()
			if err != nil {
				return nil, err
			}
			return jsltField{target: jsltDot{}, key: key}, nil
		}
		return jsltDot{}, nil
	case jTokVar:
		p.next()
		return jsltVarRef{name: t.val}, nil
	case jTokIdent, jTokNot:
		p.next()
		if p.peek().kind != jTokLParen {
			return nil, fmt.Errorf("unexpected identifier %q at offset %d", t.val, t.pos)
		}
		p.next() // (
		var args []jsltExpr
		if p.peek().kind != jTokRParen {
			for {
				arg, err := p.parseExpr()
				if err != nil {
					return nil, err
				}
				args = append(args, arg)
				if p.peek().kind == jTokComma {
					p.next()
					continue
				}
				break
			}
		}
		if _, err := p.expect(jTokRParen); err != nil {
			return nil, err
		}
		return jsltCall{name: t.val, args: args}, nil
	case jTokLParen:
		p.next()
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(jTokRParen); err != nil {
			return nil, err
		}
		return e, nil
	case jTokLBracket:
		return p.parseArray()
	case jTokLBrace:
		return p.parseObject()
	default:
		return nil, fmt.Errorf("unexpected token %q at offset %d", t.val, t.pos)
	}
}

func (p *jsltParser) parseArray() (jsltExpr, error) {
	p.next() // [
	if p.peek().kind == jTokRBracket {
		p.next()
		return jsltArrayLit{}, nil
	}
	if p.peek().kind == jTokFor {
		p.next()
		if _, err := p.expect(jTokLParen); err != nil {
			return nil, err
		}
		seq, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(jTokRParen); err != nil {
			return nil, err
		}
		var lets []jsltLet
		for p.peek().kind == jTokLet {
			l, err := p.parseLet()
			if err != nil {
				return nil, err
			}
			lets = append(lets, l)
		}
		body, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		var cond jsltExpr
		if p.peek().kind == jTokIf {
			p.next()
			if _, err := p.expect(jTokLParen); err != nil {
				return nil, err
			}
			cond, err = p.parseExpr()
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(jTokRParen); err != nil {
				return nil, err
			}
		}
		if _, err := p.expect(jTokRBracket); err != nil {
			return nil, err
		}
		return jsltArrayFor{seq: seq, lets: lets, body: body, cond: cond}, nil
	}
	var elems []jsltExpr
	for {
		el, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		elems = append(elems, el)
		if p.peek().kind == jTokComma {
			p.next()
			if p.peek().kind == jTokRBracket {
				break
			}
			continue
		}
		break
	}
	if _, err := p.expect(jTokRBracket); err != nil {
		return nil, err
	}
	return jsltArrayLit{elems: elems}, nil
}

func (p *jsltParser) parseObject() (jsltExpr, error) {
	p.next() // {
	if p.peek().kind == jTokRBrace {
		p.next()
		return jsltObjectLit{}, nil
	}
	if p.peek().kind == jTokFor {
		p.next()
		if _, err := p.expect(jTokLParen); err != nil {
			return nil, err
		}
		seq, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(jTokRParen); err != nil {
			return nil, err
		}
		var lets []jsltLet
		for p.peek().kind == jTokLet {
			l, err := p.parseLet()
			if err != nil {
				return nil, err
			}
			lets = append(lets, l)
		}
		keyExpr, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(jTokColon); err != nil {
			return nil, err
		}
		valExpr, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		var cond jsltExpr
		if p.peek().kind == jTokIf {
			p.next()
			if _, err := p.expect(jTokLParen); err != nil {
				return nil, err
			}
			cond, err = p.parseExpr()
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(jTokRParen); err != nil {
				return nil, err
			}
		}
		if _, err := p.expect(jTokRBrace); err != nil {
			return nil, err
		}
		return jsltObjectFor{seq: seq, lets: lets, keyExpr: keyExpr, valExpr: valExpr, cond: cond}, nil
	}

	obj := jsltObjectLit{}
	for p.peek().kind != jTokRBrace {
		for p.peek().kind == jTokLet {
			l, err := p.parseLet()
			if err != nil {
				return nil, err
			}
			obj.lets = append(obj.lets, l)
		}
		if p.peek().kind == jTokRBrace {
			break
		}
		if p.peek().kind == jTokStar {
			p.next()
			exclude := map[string]bool{}
			if p.peek().kind == jTokMinus {
				p.next()
				if p.peek().kind == jTokLBracket {
					p.next()
					for p.peek().kind != jTokRBracket {
						k, err := p.parseKeyName()
						if err != nil {
							return nil, err
						}
						exclude[k] = true
						if p.peek().kind == jTokComma {
							p.next()
							continue
						}
						break
					}
					if _, err := p.expect(jTokRBracket); err != nil {
						return nil, err
					}
				} else {
					for {
						k, err := p.parseKeyName()
						if err != nil {
							return nil, err
						}
						exclude[k] = true
						if p.peek().kind == jTokComma {
							p.next()
							continue
						}
						break
					}
				}
			}
			if _, err := p.expect(jTokColon); err != nil {
				return nil, err
			}
			valExpr, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			obj.matcher = &jsltObjMatcher{exclude: exclude, valExpr: valExpr}
		} else {
			keyExpr, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(jTokColon); err != nil {
				return nil, err
			}
			valExpr, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			obj.pairs = append(obj.pairs, jsltObjPair{keyExpr: keyExpr, valExpr: valExpr})
		}
		if p.peek().kind == jTokComma {
			p.next()
			continue
		}
		break
	}
	if _, err := p.expect(jTokRBrace); err != nil {
		return nil, err
	}
	return obj, nil
}

// --- Runtime helpers & built-in functions ---

func jsltTruthy(v any) bool {
	switch x := v.(type) {
	case nil, jsltUndefType:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	default:
		return true
	}
}

func jsltAsFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	default:
		return 0, false
	}
}

func jsltAsInt(v any) (int, bool) {
	if f, ok := jsltAsFloat(v); ok && f == math.Trunc(f) {
		return int(f), true
	}
	return 0, false
}

func jsltToString(v any) string {
	switch x := v.(type) {
	case nil, jsltUndefType:
		return "null"
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(b)
	}
}

func jsltAdd(lv, rv any) (any, error) {
	if lf, okL := jsltAsFloat(lv); okL {
		if rf, okR := jsltAsFloat(rv); okR {
			return lf + rf, nil
		}
	}
	if _, ok := lv.(string); ok {
		return jsltToString(lv) + jsltToString(rv), nil
	}
	if _, ok := rv.(string); ok {
		return jsltToString(lv) + jsltToString(rv), nil
	}
	if la, okL := lv.([]any); okL {
		if ra, okR := rv.([]any); okR {
			out := make([]any, 0, len(la)+len(ra))
			out = append(out, la...)
			out = append(out, ra...)
			return out, nil
		}
	}
	if lm, okL := lv.(map[string]any); okL {
		if rm, okR := rv.(map[string]any); okR {
			out := make(map[string]any, len(lm)+len(rm))
			for k, v := range lm {
				out[k] = v
			}
			for k, v := range rm {
				out[k] = v
			}
			return out, nil
		}
	}
	return nil, fmt.Errorf("cannot add %T and %T", lv, rv)
}

func jsltEqual(a, b any) bool {
	if a == jsltUndefined {
		a = nil
	}
	if b == jsltUndefined {
		b = nil
	}
	if af, okA := jsltAsFloat(a); okA {
		if bf, okB := jsltAsFloat(b); okB {
			return af == bf
		}
		return false
	}
	ba, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(ba) == string(bb)
}

func jsltCompare(a, b any) (int, bool) {
	if af, okA := jsltAsFloat(a); okA {
		if bf, okB := jsltAsFloat(b); okB {
			switch {
			case af < bf:
				return -1, true
			case af > bf:
				return 1, true
			default:
				return 0, true
			}
		}
	}
	if as, okA := a.(string); okA {
		if bs, okB := b.(string); okB {
			return strings.Compare(as, bs), true
		}
	}
	return 0, false
}

func jsltToSeq(v any) []any {
	switch x := v.(type) {
	case nil, jsltUndefType:
		return nil
	case []any:
		return x
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		out := make([]any, 0, len(keys))
		for _, k := range keys {
			out = append(out, map[string]any{"key": k, "value": x[k]})
		}
		return out
	default:
		return nil
	}
}

func jsltBuiltin(name string, args []any) (any, error) {
	switch name {
	case "not":
		if len(args) != 1 {
			return nil, fmt.Errorf("not() expects 1 argument")
		}
		return !jsltTruthy(args[0]), nil
	case "uppercase":
		if len(args) != 1 {
			return nil, fmt.Errorf("uppercase() expects 1 argument")
		}
		if args[0] == nil {
			return nil, nil
		}
		return strings.ToUpper(jsltToString(args[0])), nil
	case "lowercase":
		if len(args) != 1 {
			return nil, fmt.Errorf("lowercase() expects 1 argument")
		}
		if args[0] == nil {
			return nil, nil
		}
		return strings.ToLower(jsltToString(args[0])), nil
	case "trim":
		if len(args) != 1 {
			return nil, fmt.Errorf("trim() expects 1 argument")
		}
		if args[0] == nil {
			return nil, nil
		}
		return strings.TrimFunc(jsltToString(args[0]), unicode.IsSpace), nil
	case "size":
		if len(args) != 1 {
			return nil, fmt.Errorf("size() expects 1 argument")
		}
		switch x := args[0].(type) {
		case nil:
			return float64(0), nil
		case string:
			return float64(len([]rune(x))), nil
		case []any:
			return float64(len(x)), nil
		case map[string]any:
			return float64(len(x)), nil
		default:
			return nil, fmt.Errorf("size(): unsupported type %T", args[0])
		}
	case "string":
		if len(args) != 1 {
			return nil, fmt.Errorf("string() expects 1 argument")
		}
		return jsltToString(args[0]), nil
	case "number":
		if len(args) < 1 || len(args) > 2 {
			return nil, fmt.Errorf("number() expects 1 or 2 arguments")
		}
		if f, ok := jsltAsFloat(args[0]); ok {
			return f, nil
		}
		if s, ok := args[0].(string); ok {
			if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
				return f, nil
			}
		}
		if len(args) == 2 {
			return args[1], nil
		}
		return nil, fmt.Errorf("number(): cannot convert %v", args[0])
	case "integer":
		if len(args) != 1 {
			return nil, fmt.Errorf("integer() expects 1 argument")
		}
		if f, ok := jsltAsFloat(args[0]); ok {
			return math.Trunc(f), nil
		}
		if s, ok := args[0].(string); ok {
			if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
				return math.Trunc(f), nil
			}
		}
		return nil, fmt.Errorf("integer(): cannot convert %v", args[0])
	case "boolean":
		if len(args) != 1 {
			return nil, fmt.Errorf("boolean() expects 1 argument")
		}
		return jsltTruthy(args[0]), nil
	case "join":
		if len(args) != 2 {
			return nil, fmt.Errorf("join() expects 2 arguments")
		}
		arr, ok := args[0].([]any)
		if !ok {
			if args[0] == nil {
				return nil, nil
			}
			return nil, fmt.Errorf("join(): first argument must be an array")
		}
		sep := jsltToString(args[1])
		parts := make([]string, len(arr))
		for i, el := range arr {
			parts[i] = jsltToString(el)
		}
		return strings.Join(parts, sep), nil
	case "split":
		if len(args) != 2 {
			return nil, fmt.Errorf("split() expects 2 arguments")
		}
		if args[0] == nil {
			return nil, nil
		}
		parts := strings.Split(jsltToString(args[0]), jsltToString(args[1]))
		out := make([]any, len(parts))
		for i, p := range parts {
			out[i] = p
		}
		return out, nil
	case "contains":
		if len(args) != 2 {
			return nil, fmt.Errorf("contains() expects 2 arguments")
		}
		switch seq := args[1].(type) {
		case nil:
			return false, nil
		case string:
			return strings.Contains(seq, jsltToString(args[0])), nil
		case []any:
			for _, el := range seq {
				if jsltEqual(el, args[0]) {
					return true, nil
				}
			}
			return false, nil
		case map[string]any:
			_, ok := seq[jsltToString(args[0])]
			return ok, nil
		default:
			return false, nil
		}
	case "starts-with":
		if len(args) != 2 {
			return nil, fmt.Errorf("starts-with() expects 2 arguments")
		}
		if args[0] == nil {
			return false, nil
		}
		return strings.HasPrefix(jsltToString(args[0]), jsltToString(args[1])), nil
	case "ends-with":
		if len(args) != 2 {
			return nil, fmt.Errorf("ends-with() expects 2 arguments")
		}
		if args[0] == nil {
			return false, nil
		}
		return strings.HasSuffix(jsltToString(args[0]), jsltToString(args[1])), nil
	case "replace":
		if len(args) != 3 {
			return nil, fmt.Errorf("replace() expects 3 arguments")
		}
		if args[0] == nil {
			return nil, nil
		}
		return strings.ReplaceAll(jsltToString(args[0]), jsltToString(args[1]), jsltToString(args[2])), nil
	case "round":
		if len(args) != 1 {
			return nil, fmt.Errorf("round() expects 1 argument")
		}
		f, ok := jsltAsFloat(args[0])
		if !ok {
			return nil, fmt.Errorf("round(): expected number")
		}
		return math.Round(f), nil
	case "floor":
		if len(args) != 1 {
			return nil, fmt.Errorf("floor() expects 1 argument")
		}
		f, ok := jsltAsFloat(args[0])
		if !ok {
			return nil, fmt.Errorf("floor(): expected number")
		}
		return math.Floor(f), nil
	case "ceiling":
		if len(args) != 1 {
			return nil, fmt.Errorf("ceiling() expects 1 argument")
		}
		f, ok := jsltAsFloat(args[0])
		if !ok {
			return nil, fmt.Errorf("ceiling(): expected number")
		}
		return math.Ceil(f), nil
	case "sum":
		if len(args) != 1 {
			return nil, fmt.Errorf("sum() expects 1 argument")
		}
		arr, ok := args[0].([]any)
		if !ok {
			return float64(0), nil
		}
		var total float64
		for _, el := range arr {
			if f, ok := jsltAsFloat(el); ok {
				total += f
			}
		}
		return total, nil
	case "min":
		if len(args) == 2 {
			cmp, ok := jsltCompare(args[0], args[1])
			if ok && cmp <= 0 {
				return args[0], nil
			}
			return args[1], nil
		}
		if len(args) == 1 {
			if arr, ok := args[0].([]any); ok && len(arr) > 0 {
				best := arr[0]
				for _, el := range arr[1:] {
					if cmp, ok := jsltCompare(el, best); ok && cmp < 0 {
						best = el
					}
				}
				return best, nil
			}
			return nil, nil
		}
		return nil, fmt.Errorf("min() expects 1 or 2 arguments")
	case "max":
		if len(args) == 2 {
			cmp, ok := jsltCompare(args[0], args[1])
			if ok && cmp >= 0 {
				return args[0], nil
			}
			return args[1], nil
		}
		if len(args) == 1 {
			if arr, ok := args[0].([]any); ok && len(arr) > 0 {
				best := arr[0]
				for _, el := range arr[1:] {
					if cmp, ok := jsltCompare(el, best); ok && cmp > 0 {
						best = el
					}
				}
				return best, nil
			}
			return nil, nil
		}
		return nil, fmt.Errorf("max() expects 1 or 2 arguments")
	case "flatten":
		if len(args) != 1 {
			return nil, fmt.Errorf("flatten() expects 1 argument")
		}
		arr, ok := args[0].([]any)
		if !ok {
			return nil, nil
		}
		var out []any
		var flat func([]any)
		flat = func(in []any) {
			for _, el := range in {
				if sub, ok := el.([]any); ok {
					flat(sub)
				} else {
					out = append(out, el)
				}
			}
		}
		flat(arr)
		return out, nil
	case "keys":
		if len(args) != 1 {
			return nil, fmt.Errorf("keys() expects 1 argument")
		}
		obj, ok := args[0].(map[string]any)
		if !ok {
			return nil, nil
		}
		ks := make([]string, 0, len(obj))
		for k := range obj {
			ks = append(ks, k)
		}
		slices.Sort(ks)
		out := make([]any, len(ks))
		for i, k := range ks {
			out[i] = k
		}
		return out, nil
	case "is-string":
		_, ok := args[0].(string)
		return ok, nil
	case "is-number":
		_, ok := jsltAsFloat(args[0])
		return ok, nil
	case "is-integer":
		_, ok := jsltAsInt(args[0])
		return ok, nil
	case "is-array":
		_, ok := args[0].([]any)
		return ok, nil
	case "is-object":
		_, ok := args[0].(map[string]any)
		return ok, nil
	case "is-boolean":
		_, ok := args[0].(bool)
		return ok, nil
	case "fallback":
		for _, a := range args {
			if jsltTruthy(a) {
				return a, nil
			}
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("unknown JSLT function %q", name)
	}
}
