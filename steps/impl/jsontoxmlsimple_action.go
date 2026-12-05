package impl

import (
	"context"
	"fmt"
	"strings"

	"dif/message"
	stepdef "dif/steps/definition"
)

// jsonToXMLSimpleAction converts a JSON body to XML the way org.json does,
// the reverse of xmlToJSONSimpleAction:
//
//   - an object member becomes an element named after its key; the member
//     "content" becomes text
//   - an array member becomes one element per item, all named after the key;
//     with changeArrayElements, one element named after the key holding an
//     element arrayElementName per item
//   - null becomes the text null
//   - with addRoot, the result is wrapped in the element rootTag; without it,
//     a top-level object with several members gives several root elements
//
// A key that is not an XML name fails the message when checkJsonKeys;
// otherwise its invalid characters become _.
type jsonToXMLSimpleAction struct {
	addRoot, checkKeys, changeArrayElements bool
	rootTag, arrayElementName               string
	rootTagExpr, arrayElementExpr           *expression
}

func newJSONToXMLSimpleAction(_ string, p stepdef.Params) (stepdef.Processor, error) {
	a := jsonToXMLSimpleAction{
		addRoot:             p["addRoot"].(bool),
		checkKeys:           p["checkJsonKeys"].(bool),
		changeArrayElements: p["changeArrayElements"].(bool),
		rootTag:             p["rootTag"].(string),
		arrayElementName:    p["arrayElementName"].(string),
	}
	if strings.Contains(a.rootTag, "${") {
		x, err := compileExpressionIn(flowOf(p), "simple", a.rootTag)
		if err != nil {
			return nil, fmt.Errorf("option rootTag: %w", err)
		}
		a.rootTagExpr = &x
	} else if !isXMLQName(a.rootTag) {
		return nil, fmt.Errorf("option rootTag: %q is not an XML name", a.rootTag)
	}
	if strings.Contains(a.arrayElementName, "${") {
		x, err := compileExpressionIn(flowOf(p), "simple", a.arrayElementName)
		if err != nil {
			return nil, fmt.Errorf("option arrayElementName: %w", err)
		}
		a.arrayElementExpr = &x
	} else if !isXMLQName(a.arrayElementName) {
		return nil, fmt.Errorf("option arrayElementName: %q is not an XML name", a.arrayElementName)
	}
	return a, nil
}

func (a jsonToXMLSimpleAction) Process(ctx context.Context, m message.Message) (message.Message, error) {
	v, err := readJSON(m[message.Body])
	if err != nil {
		return nil, stepdef.Permanent(err)
	}
	run := &jsonToXMLSimpleRun{action: a, ctx: ctx, m: m}
	var b strings.Builder
	if a.addRoot {
		rootTag := a.rootTag
		if a.rootTagExpr != nil {
			if rootTag, err = a.rootTagExpr.eval(m, ctx); err != nil {
				return nil, fmt.Errorf("option rootTag: %w", err)
			}
			if !isXMLQName(rootTag) {
				return nil, fmt.Errorf("option rootTag: %q is not an XML name", rootTag)
			}
		}
		err = run.element(&b, rootTag, v)
	} else {
		err = run.content(&b, v)
	}
	if err != nil {
		return nil, err
	}
	m[message.Body] = b.String()
	m[message.ContentType] = "application/xml"
	return m, nil
}

type jsonToXMLSimpleRun struct {
	action           jsonToXMLSimpleAction
	ctx              context.Context
	m                message.Message
	arrayElem        string
	arrayElemChecked bool
}

func (r *jsonToXMLSimpleRun) arrayElementName() (string, error) {
	if r.action.arrayElementExpr == nil {
		return r.action.arrayElementName, nil
	}
	if !r.arrayElemChecked {
		name, err := r.action.arrayElementExpr.eval(r.m, r.ctx)
		if err != nil {
			return "", fmt.Errorf("option arrayElementName: %w", err)
		}
		if !isXMLQName(name) {
			return "", fmt.Errorf("option arrayElementName: %q is not an XML name", name)
		}
		r.arrayElem = name
		r.arrayElemChecked = true
	}
	return r.arrayElem, nil
}

// content writes v as the content of an element (used by docconverter).
func (a jsonToXMLSimpleAction) content(b *strings.Builder, v any) error {
	return (&jsonToXMLSimpleRun{action: a}).content(b, v)
}

// content writes v as the content of an element.
func (r *jsonToXMLSimpleRun) content(b *strings.Builder, v any) error {
	switch x := v.(type) {
	case jsonObject:
		for _, mb := range x {
			if mb.key == "content" {
				b.WriteString(xmlTextEscaper.Replace(r.action.text(mb.value)))
				continue
			}
			name, err := r.action.name(mb.key)
			if err != nil {
				return err
			}
			if err := r.element(b, name, mb.value); err != nil {
				return err
			}
		}
		return nil
	case []any:
		elemName, err := r.arrayElementName()
		if err != nil {
			return err
		}
		for _, e := range x {
			if err := r.element(b, elemName, e); err != nil {
				return err
			}
		}
		return nil
	}
	b.WriteString(xmlTextEscaper.Replace(r.action.text(v)))
	return nil
}

// element writes v as the element name; an array as one element per item,
// or with changeArrayElements as one element holding them.
func (r *jsonToXMLSimpleRun) element(b *strings.Builder, name string, v any) error {
	if arr, ok := v.([]any); ok && !r.action.changeArrayElements {
		for _, e := range arr {
			if err := r.element(b, name, e); err != nil {
				return err
			}
		}
		return nil
	}
	var c strings.Builder
	if err := r.content(&c, v); err != nil {
		return err
	}
	if c.Len() == 0 {
		b.WriteString("<" + name + "/>")
	} else {
		b.WriteString("<" + name + ">" + c.String() + "</" + name + ">")
	}
	return nil
}

func (a jsonToXMLSimpleAction) text(v any) string {
	if v == nil {
		return "null"
	}
	return scalarText(v)
}

// name returns key as an element name.
func (a jsonToXMLSimpleAction) name(key string) (string, error) {
	if isXMLQName(key) {
		return key, nil
	}
	if a.checkKeys {
		return "", fmt.Errorf("key %q is not an XML name", key)
	}
	return sanitizeXMLName(key), nil
}

// sanitizeXMLName returns s with every character an XML name cannot hold
// replaced by _, and _ in front if it cannot start one.
func sanitizeXMLName(s string) string {
	b := []rune(s)
	for i, r := range b {
		if !isXMLName("a" + string(r)) {
			b[i] = '_'
		}
	}
	s = string(b)
	if !isXMLName(s) {
		s = "_" + s
	}
	return s
}
