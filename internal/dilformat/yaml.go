package dilformat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

var yamlLinePattern = regexp.MustCompile(`line (\d+)`)

func yamlToJSON(name string, data []byte) ([]byte, error) {
	clean := stripBOM(data)
	dec := yaml.NewDecoder(bytes.NewReader(clean))

	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, labelError(name, "empty YAML document")
		}
		return nil, safeYAMLError(name, err)
	}
	if doc.Kind == 0 {
		return nil, labelError(name, "empty YAML document")
	}

	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, labelError(name, "expected a single YAML document")
		}
		return nil, safeYAMLError(name, err)
	}

	conv := &yamlConverter{name: name}
	val, err := conv.convert(&doc, 0)
	if err != nil {
		return nil, err
	}
	if _, ok := val.(orderedMap); !ok {
		return nil, labelError(name, "YAML document must be a mapping")
	}
	out, err := marshalNoEscape(val)
	if err != nil {
		return nil, labelError(name, "cannot encode YAML document as JSON")
	}
	return out, nil
}

func safeYAMLError(name string, err error) error {
	if m := yamlLinePattern.FindStringSubmatch(err.Error()); len(m) == 2 {
		return labelError(name, fmt.Sprintf("invalid YAML syntax (line %s)", m[1]))
	}
	return labelError(name, "invalid YAML syntax")
}

type yamlConverter struct {
	name  string
	nodes int
}

func (c *yamlConverter) convert(n *yaml.Node, depth int) (any, error) {
	if depth > maxDepth {
		return nil, labelError(c.name, fmt.Sprintf("YAML nesting depth exceeds %d", maxDepth))
	}
	c.nodes++
	if c.nodes > maxNodes {
		return nil, labelError(c.name, "YAML document exceeds maximum node limit")
	}
	if n == nil {
		return nil, nil
	}
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) == 0 {
			return nil, labelError(c.name, "empty YAML document")
		}
		return c.convert(n.Content[0], depth)
	case yaml.AliasNode:
		if n.Alias == nil {
			return nil, labelError(c.name, fmt.Sprintf("unresolved YAML alias at line %d", n.Line))
		}
		return c.convert(n.Alias, depth+1)
	case yaml.MappingNode:
		if len(n.Content)%2 != 0 {
			return nil, labelError(c.name, fmt.Sprintf("invalid YAML mapping at line %d", n.Line))
		}
		obj := make(orderedMap, 0, len(n.Content)/2)
		seen := make(map[string]bool, len(n.Content)/2)
		for i := 0; i < len(n.Content); i += 2 {
			kNode := n.Content[i]
			vNode := n.Content[i+1]
			for kNode != nil && kNode.Kind == yaml.AliasNode {
				kNode = kNode.Alias
			}
			if kNode == nil || kNode.Kind != yaml.ScalarNode || kNode.ShortTag() != "!!str" {
				line := n.Line
				if kNode != nil && kNode.Line > 0 {
					line = kNode.Line
				}
				return nil, labelError(c.name, fmt.Sprintf("YAML mapping key must be a string at line %d", line))
			}
			key := kNode.Value
			if seen[key] {
				return nil, labelError(c.name, fmt.Sprintf("duplicate YAML mapping key at line %d", kNode.Line))
			}
			seen[key] = true
			val, err := c.convert(vNode, depth+1)
			if err != nil {
				return nil, err
			}
			obj = append(obj, orderedMember{key: key, val: val})
		}
		return obj, nil
	case yaml.SequenceNode:
		arr := make([]any, 0, len(n.Content))
		for _, elem := range n.Content {
			val, err := c.convert(elem, depth+1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, val)
		}
		return arr, nil
	case yaml.ScalarNode:
		return c.convertScalar(n)
	default:
		return nil, labelError(c.name, fmt.Sprintf("unsupported YAML node at line %d", n.Line))
	}
}

func (c *yamlConverter) convertScalar(n *yaml.Node) (any, error) {
	switch n.ShortTag() {
	case "!!null":
		return nil, nil
	case "!!bool":
		var b bool
		if err := n.Decode(&b); err != nil {
			return nil, labelError(c.name, fmt.Sprintf("invalid YAML boolean at line %d", n.Line))
		}
		return b, nil
	case "!!int":
		if isPlainJSONInt(n.Value) {
			return json.Number(n.Value), nil
		}
		var i64 int64
		if err := n.Decode(&i64); err == nil {
			return json.Number(strconv.FormatInt(i64, 10)), nil
		}
		var u64 uint64
		if err := n.Decode(&u64); err == nil {
			return json.Number(strconv.FormatUint(u64, 10)), nil
		}
		return nil, labelError(c.name, fmt.Sprintf("invalid YAML integer at line %d", n.Line))
	case "!!float":
		var f float64
		if err := n.Decode(&f); err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, labelError(c.name, fmt.Sprintf("unsupported YAML float value at line %d", n.Line))
		}
		if isPlainJSONNumber(n.Value) {
			return json.Number(n.Value), nil
		}
		return json.Number(strconv.FormatFloat(f, 'g', -1, 64)), nil
	case "!!str", "!!timestamp":
		return n.Value, nil
	default:
		return nil, labelError(c.name, fmt.Sprintf("unsupported YAML scalar type at line %d", n.Line))
	}
}

func isPlainJSONInt(s string) bool {
	if s == "" {
		return false
	}
	i := 0
	if s[0] == '-' {
		i = 1
		if len(s) == 1 {
			return false
		}
	}
	if s[i] == '0' && len(s) > i+1 {
		return false
	}
	for ; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isPlainJSONNumber(s string) bool {
	if s == "" || s[0] == '+' || s[0] == '.' || strings.Contains(s, "_") {
		return false
	}
	return json.Valid([]byte(s))
}

func jsonToYAML(data []byte) ([]byte, error) {
	v, err := decodeOrderedJSON(data)
	if err != nil {
		return nil, err
	}
	root, ok := v.(orderedMap)
	if !ok {
		return nil, errors.New("document requires a dil object")
	}
	if dil, ok := root.get("dil"); !ok {
		return nil, errors.New("document requires a dil object")
	} else if _, isObj := dil.(orderedMap); !isObj {
		return nil, errors.New("document requires a dil object")
	}

	node := valueToYAMLNode(root)
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(node); err != nil {
		return nil, errors.New("cannot encode document as YAML")
	}
	if err := enc.Close(); err != nil {
		return nil, errors.New("cannot encode document as YAML")
	}
	return buf.Bytes(), nil
}

func valueToYAMLNode(v any) *yaml.Node {
	switch x := v.(type) {
	case nil:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}
	case bool:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(x)}
	case json.Number:
		tag := "!!int"
		if strings.ContainsAny(string(x), ".eE") {
			tag = "!!float"
		}
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: string(x)}
	case string:
		n := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: x}
		if useYAMLLiteralStyle(x) {
			n.Style = yaml.LiteralStyle
		}
		return n
	case []any:
		n := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: make([]*yaml.Node, 0, len(x))}
		for _, elem := range x {
			n.Content = append(n.Content, valueToYAMLNode(elem))
		}
		return n
	case orderedMap:
		n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: make([]*yaml.Node, 0, len(x)*2)}
		for _, entry := range x {
			n.Content = append(n.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: entry.key},
				valueToYAMLNode(entry.val),
			)
		}
		return n
	default:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: fmt.Sprint(x)}
	}
}

func useYAMLLiteralStyle(s string) bool {
	if !strings.Contains(s, "\n") {
		return false
	}
	for _, r := range s {
		if r < ' ' && r != '\n' && r != '\t' {
			return false
		}
	}
	return true
}
