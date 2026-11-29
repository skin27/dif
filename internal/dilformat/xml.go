package dilformat

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

type xmlAttr struct {
	name, value string
}

type xmlNode struct {
	name     string
	attrs    []xmlAttr
	children []*xmlNode
	text     strings.Builder
}

func xmlToJSON(name string, data []byte) ([]byte, error) {
	clean := stripBOM(data)
	dec := xml.NewDecoder(bytes.NewReader(clean))

	var (
		stack    []*xmlNode
		root     *xmlNode
		elements int
	)

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var se *xml.SyntaxError
			if errors.As(err, &se) && se.Line > 0 {
				return nil, labelError(name, fmt.Sprintf("invalid XML syntax (line %d)", se.Line))
			}
			return nil, labelError(name, "invalid XML syntax")
		}

		switch t := tok.(type) {
		case xml.Directive:
			upper := strings.ToUpper(string(t))
			if strings.Contains(upper, "DOCTYPE") || strings.Contains(upper, "ENTITY") {
				return nil, labelError(name, "XML DOCTYPE and ENTITY declarations are not allowed")
			}
		case xml.StartElement:
			if root != nil && len(stack) == 0 {
				return nil, labelError(name, "expected a single XML root element")
			}
			if len(stack) >= maxDepth {
				return nil, labelError(name, fmt.Sprintf("XML nesting depth exceeds %d", maxDepth))
			}
			elements++
			if elements > maxNodes {
				return nil, labelError(name, "XML document exceeds maximum element limit")
			}
			node := &xmlNode{name: t.Name.Local}
			seenAttr := make(map[string]bool, len(t.Attr))
			for _, a := range t.Attr {
				if a.Name.Space == "xmlns" || a.Name.Local == "xmlns" {
					continue
				}
				if seenAttr[a.Name.Local] {
					return nil, labelError(name, fmt.Sprintf("duplicate attribute %q on <%s>", a.Name.Local, node.name))
				}
				seenAttr[a.Name.Local] = true
				node.attrs = append(node.attrs, xmlAttr{name: a.Name.Local, value: a.Value})
			}
			if len(stack) > 0 {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, node)
			}
			stack = append(stack, node)
		case xml.EndElement:
			if len(stack) == 0 {
				return nil, labelError(name, "invalid XML syntax")
			}
			node := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				root = node
			}
		case xml.CharData:
			if len(stack) == 0 {
				if len(bytes.TrimSpace(t)) > 0 {
					return nil, labelError(name, "unexpected text outside XML root element")
				}
				continue
			}
			stack[len(stack)-1].text.Write(t)
		case xml.ProcInst, xml.Comment:
			// Safe to ignore standard XML declarations and comments.
		}
	}

	if root == nil {
		return nil, labelError(name, "empty XML document")
	}

	val, err := convertXMLNode(name, root, nil)
	if err != nil {
		return nil, err
	}

	var doc orderedMap
	switch root.name {
	case "dil":
		if _, ok := val.(orderedMap); !ok {
			if s, isStr := val.(string); isStr && strings.TrimSpace(s) == "" {
				val = orderedMap{}
			} else {
				return nil, labelError(name, "<dil> root element must be an object")
			}
		}
		doc = orderedMap{{key: "dil", val: val}}
	case "flow":
		if _, ok := val.(orderedMap); !ok {
			if s, isStr := val.(string); isStr && strings.TrimSpace(s) == "" {
				val = orderedMap{}
			} else {
				return nil, labelError(name, "<flow> root element must be an object")
			}
		}
		doc = orderedMap{{
			key: "dil",
			val: orderedMap{{
				key: "integrations",
				val: orderedMap{{
					key: "integration",
					val: []any{orderedMap{{
						key: "flows",
						val: orderedMap{{
							key: "flow",
							val: []any{val},
						}},
					}}},
				}},
			}},
		}}
	default:
		return nil, labelError(name, fmt.Sprintf("XML root element must be <dil> or <flow>, got <%s>", root.name))
	}

	out, err := marshalNoEscape(doc)
	if err != nil {
		return nil, labelError(name, "cannot encode XML document as JSON")
	}
	return out, nil
}

func convertXMLNode(name string, n *xmlNode, ancestors []string) (any, error) {
	hasAttrs := len(n.attrs) > 0
	hasChildren := len(n.children) > 0
	rawText := n.text.String()
	trimmedText := strings.TrimSpace(rawText)

	if hasChildren && trimmedText != "" {
		return nil, labelError(name, fmt.Sprintf("mixed text and child elements are not supported in <%s>", n.name))
	}

	if !hasAttrs && !hasChildren {
		if trimmedText == "" && isXMLObjectContainer(n.name, ancestors) {
			return orderedMap{}, nil
		}
		return rawText, nil
	}

	obj := make(orderedMap, 0, len(n.attrs)+len(n.children))
	attrSet := make(map[string]bool, len(n.attrs))
	for _, a := range n.attrs {
		attrSet[a.name] = true
		obj.set(a.name, a.value)
	}

	if !hasChildren {
		if trimmedText != "" {
			switch n.name {
			case "resource":
				if attrSet["content"] {
					return nil, labelError(name, `duplicate field "content" in <resource> (set as both attribute and text)`)
				}
				obj.set("content", rawText)
			case "message":
				if attrSet["body"] {
					return nil, labelError(name, `duplicate field "body" in <message> (set as both attribute and text)`)
				}
				obj.set("body", rawText)
			default:
				return nil, labelError(name, fmt.Sprintf("unexpected text content in <%s>", n.name))
			}
		}
		return normalizeXMLObject(name, n.name, obj)
	}

	childAncestors := append(ancestors, n.name)
	var childOrder []string
	grouped := map[string][]any{}
	for _, ch := range n.children {
		if attrSet[ch.name] {
			return nil, labelError(name, fmt.Sprintf("duplicate field %q in <%s> (set as both attribute and element)", ch.name, n.name))
		}
		v, err := convertXMLNode(name, ch, childAncestors)
		if err != nil {
			return nil, err
		}
		if _, exists := grouped[ch.name]; !exists {
			childOrder = append(childOrder, ch.name)
		}
		grouped[ch.name] = append(grouped[ch.name], v)
	}
	for _, k := range childOrder {
		vals := grouped[k]
		if len(vals) == 1 {
			obj.set(k, vals[0])
		} else {
			obj.set(k, vals)
		}
	}
	return normalizeXMLObject(name, n.name, obj)
}

var xmlObjectContainers = map[string]bool{
	"dil":            true,
	"imports":        true,
	"integrations":   true,
	"integration":    true,
	"flows":          true,
	"flow":           true,
	"steps":          true,
	"step":           true,
	"compensate":     true,
	"links":          true,
	"link":           true,
	"options":        true,
	"core":           true,
	"messages":       true,
	"message":        true,
	"headers":        true,
	"header":         true,
	"resources":      true,
	"resource":       true,
	"connections":    true,
	"connection":     true,
	"keys":           true,
	"authentication": true,
	"tls":            true,
	"hostKeys":       true,
	"formats":        true,
	"format":         true,
	"maps":           true,
	"map":            true,
	"functions":      true,
	"function":       true,
	"processors":     true,
	"processor":      true,
	"action":         true,
	"interceptors":   true,
	"interceptor":    true,
	"pointcut":       true,
	"condition":      true,
	"onDeny":         true,
	"services":       true,
	"service":        true,
	"stores":         true,
	"store":          true,
	"views":          true,
	"view":           true,
	"fields":         true,
	"tests":          true,
	"test":           true,
	"input":          true,
	"expect":         true,
}

func isXMLObjectContainer(elem string, ancestors []string) bool {
	if elem == "headers" {
		// Inside test input/mock/expect or message, headers is an object.
		return true
	}
	return xmlObjectContainers[elem]
}

// normalizeXMLObject adjusts known DIL XML structures so they decode cleanly
// into flows/impl structs (concise <flow><step/></flow> shorthand, slice
// fields, and typed bool/int fields in service/connection/test declarations).
func normalizeXMLObject(name, elem string, obj orderedMap) (orderedMap, error) {
	switch elem {
	case "flow":
		if stepVal, hasStep := obj.get("step"); hasStep {
			if _, hasSteps := obj.get("steps"); hasSteps {
				return nil, labelError(name, "flow cannot have both <steps> and direct <step> children")
			}
			obj.deleteKey("step")
			obj.set("steps", orderedMap{{key: "step", val: stepVal}})
		}
	case "function":
		if v, ok := obj.get("parameters"); ok {
			obj.set("parameters", normalizeXMLSlice(v, "parameter"))
		}
	case "processor":
		if v, ok := obj.get("parameters"); ok {
			obj.set("parameters", normalizeXMLSlice(v, "parameter"))
		}
		if v, ok := obj.get("steps"); ok {
			obj.set("steps", normalizeXMLSlice(v, "step"))
		}
	case "service":
		for _, field := range []string{"inputHeaders", "outputHeaders"} {
			if v, ok := obj.get(field); ok {
				items := normalizeXMLSlice(v, "header")
				for i, item := range items {
					if m, ok := item.(orderedMap); ok {
						coerceXMLBoolField(&m, "required")
						items[i] = m
					}
				}
				obj.set(field, items)
			}
		}
	case "connection":
		if v, ok := obj.get("tls"); ok {
			if m, ok := v.(orderedMap); ok {
				coerceXMLBoolField(&m, "implicit")
				coerceXMLBoolField(&m, "enabled")
				obj.set("tls", m)
			}
		}
		if v, ok := obj.get("hostKeys"); ok {
			if m, ok := v.(orderedMap); ok {
				coerceXMLBoolField(&m, "strict")
				obj.set("hostKeys", m)
			}
		}
	case "view":
		coerceXMLBoolField(&obj, "durable")
		coerceXMLIntField(&obj, "maxKeys")
	case "test":
		if v, ok := obj.get("mocks"); ok {
			items := normalizeXMLSlice(v, "mock")
			for i, item := range items {
				if m, ok := item.(orderedMap); ok {
					coerceXMLIntField(&m, "called")
					items[i] = m
				}
			}
			obj.set("mocks", items)
		}
	case "expect":
		if v, ok := obj.get("trailContains"); ok {
			if m, ok := v.(orderedMap); ok && len(m) == 1 {
				if m[0].key == "step" || m[0].key == "item" {
					obj.set("trailContains", m[0].val)
				}
			}
		}
	}
	return obj, nil
}

func normalizeXMLSlice(v any, wrapperChild string) []any {
	switch x := v.(type) {
	case []any:
		return x
	case orderedMap:
		if len(x) == 0 {
			return []any{}
		}
		if len(x) == 1 && x[0].key == wrapperChild {
			return normalizeXMLSlice(x[0].val, "")
		}
		return []any{x}
	case string:
		if strings.TrimSpace(x) == "" {
			return []any{}
		}
		return []any{x}
	case nil:
		return []any{}
	default:
		return []any{x}
	}
}

func coerceXMLBoolField(m *orderedMap, key string) {
	v, ok := m.get(key)
	if !ok {
		return
	}
	s, ok := v.(string)
	if !ok {
		return
	}
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true":
		m.set(key, true)
	case "false":
		m.set(key, false)
	}
}

func coerceXMLIntField(m *orderedMap, key string) {
	v, ok := m.get(key)
	if !ok {
		return
	}
	s, ok := v.(string)
	if !ok {
		return
	}
	trimmed := strings.TrimSpace(s)
	if _, err := strconv.Atoi(trimmed); err == nil {
		m.set(key, json.Number(trimmed))
	}
}

// xmlKeyPriority gives canonical DIL XML element ordering. Any key not listed
// here is emitted afterward in alphabetical order.
var xmlKeyPriority = map[string]int{
	"imports":         1,
	"import":          1,
	"id":              1,
	"name":            2,
	"type":            3,
	"version":         4,
	"path":            5,
	"namespace":       6,
	"uri":             7,
	"bound":           8,
	"rule":            9,
	"language":        10,
	"expression":      11,
	"format":          12,
	"headers":         13,
	"concurrency":     14,
	"tenant":          15,
	"environment":     16,
	"inputMessage":    17,
	"service":         18,
	"partitionBy":     19,
	"history":         19,
	"resume":          19,
	"rollback":        19,
	"body":            20,
	"value":           21,
	"content":         22,
	"mediaType":       23,
	"schemaRef":       24,
	"exchangePattern": 25,
	"exchange":        26,
	"input":           27,
	"output":          28,
	"error":           29,
	"inputHeaders":    30,
	"outputHeaders":   31,
	"returns":         32,
	"parameters":      33,
	"sourceRef":       34,
	"at":              35,
	"mode":            36,
	"scope":           37,
	"pointcut":        38,
	"condition":       39,
	"onDeny":          40,
	"action":          41,
	"durable":         42,
	"ttl":             43,
	"maxKeys":         44,
	"fields":          45,
	"options":         46,
	"keys":            46,
	"authentication":  47,
	"tls":             48,
	"hostKeys":        49,
	"steps":           50,
	"step":            51,
	"compensate":      51,
	"links":           52,
	"link":            53,
	"flows":           54,
	"flow":            55,
	"mocks":           56,
	"expect":          57,
	"integrations":    60,
	"integration":     61,
	"core":            70,
}

func jsonToXML(data []byte) ([]byte, error) {
	v, err := decodeOrderedJSON(data)
	if err != nil {
		return nil, err
	}
	root, ok := v.(orderedMap)
	if !ok {
		return nil, errors.New("document requires a dil object")
	}
	dilVal, ok := root.get("dil")
	if !ok {
		return nil, errors.New("document requires a dil object")
	}
	if _, ok := dilVal.(orderedMap); !ok {
		return nil, errors.New("document requires a dil object")
	}

	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	if err := writeXMLValue(&buf, "dil", dilVal, 0); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeXMLValue(buf *bytes.Buffer, tag string, v any, indent int) error {
	if !isValidXMLName(tag) {
		return fmt.Errorf("cannot represent key %q as an XML element name", tag)
	}
	pad := strings.Repeat("  ", indent)
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		buf.WriteString(pad)
		buf.WriteByte('<')
		buf.WriteString(tag)
		buf.WriteByte('>')
		if err := xml.EscapeText(buf, []byte(x)); err != nil {
			return err
		}
		buf.WriteString("</")
		buf.WriteString(tag)
		buf.WriteString(">\n")
		return nil
	case bool:
		buf.WriteString(pad)
		buf.WriteByte('<')
		buf.WriteString(tag)
		buf.WriteByte('>')
		buf.WriteString(strconv.FormatBool(x))
		buf.WriteString("</")
		buf.WriteString(tag)
		buf.WriteString(">\n")
		return nil
	case json.Number:
		buf.WriteString(pad)
		buf.WriteByte('<')
		buf.WriteString(tag)
		buf.WriteByte('>')
		buf.WriteString(string(x))
		buf.WriteString("</")
		buf.WriteString(tag)
		buf.WriteString(">\n")
		return nil
	case []any:
		if len(x) == 0 && tag == "parameters" {
			buf.WriteString(pad)
			buf.WriteByte('<')
			buf.WriteString(tag)
			buf.WriteString("/>\n")
			return nil
		}
		for _, elem := range x {
			if _, nested := elem.([]any); nested {
				return fmt.Errorf("cannot represent nested array in XML element <%s>", tag)
			}
			if err := writeXMLValue(buf, tag, elem, indent); err != nil {
				return err
			}
		}
		return nil
	case orderedMap:
		if len(x) == 0 {
			buf.WriteString(pad)
			buf.WriteByte('<')
			buf.WriteString(tag)
			buf.WriteString("/>\n")
			return nil
		}
		entries := sortXMLMembers(x)
		buf.WriteString(pad)
		buf.WriteByte('<')
		buf.WriteString(tag)
		buf.WriteString(">\n")
		for _, entry := range entries {
			if err := writeXMLValue(buf, entry.key, entry.val, indent+1); err != nil {
				return err
			}
		}
		buf.WriteString(pad)
		buf.WriteString("</")
		buf.WriteString(tag)
		buf.WriteString(">\n")
		return nil
	default:
		return writeXMLValue(buf, tag, fmt.Sprint(x), indent)
	}
}

func sortXMLMembers(m orderedMap) []orderedMember {
	out := slices.Clone(m)
	slices.SortStableFunc(out, func(a, b orderedMember) int {
		pa, oka := xmlKeyPriority[a.key]
		pb, okb := xmlKeyPriority[b.key]
		switch {
		case oka && okb:
			if pa != pb {
				return pa - pb
			}
			return strings.Compare(a.key, b.key)
		case oka:
			return -1
		case okb:
			return 1
		default:
			return strings.Compare(a.key, b.key)
		}
	})
	return out
}

func isValidXMLName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		if i == 0 {
			if !(r == '_' || r == ':' || unicode.IsLetter(r)) {
				return false
			}
			continue
		}
		if !(r == '_' || r == ':' || r == '-' || r == '.' || unicode.IsLetter(r) || unicode.IsDigit(r)) {
			return false
		}
	}
	return true
}
