// Package dilformat converts DIF documents between DIL's representations:
// canonical DIL JSON, DIL text (.dil), YAML (.yaml/.yml), and XML (.xml).
//
// Everything downstream of this package (flows/impl, engine, flowcheck, policy)
// reads canonical DIL JSON, keeping the engine and flow model independent of
// any surface syntax.
package dilformat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"dif/internal/dilsyntax"
)

// Format identifies a DIL document representation.
type Format string

const (
	FormatJSON Format = "json"
	FormatDIL  Format = "dil"
	FormatYAML Format = "yaml"
	FormatXML  Format = "xml"
)

// maxDepth caps nesting for YAML and XML decoders to guard against deeply
// nested inputs.
const maxDepth = 64

// maxNodes caps expanded nodes/elements in YAML and XML decoding.
const maxNodes = 100000

// IsFlowFile reports whether a directory entry name is a visible DIL flow file
// (.json, .dil, .yaml, .yml, or .xml, case-insensitive). Hidden dotfiles
// starting with '.' are ignored.
func IsFlowFile(name string) bool {
	if strings.HasPrefix(name, ".") {
		return false
	}
	_, ok := FormatForExt(name)
	return ok
}

// FormatForExt returns the format for a recognized file extension, or false
// when path has no recognized DIL extension.
func FormatForExt(path string) (Format, bool) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".json":
		return FormatJSON, true
	case ".dil":
		return FormatDIL, true
	case ".yaml", ".yml":
		return FormatYAML, true
	case ".xml":
		return FormatXML, true
	default:
		return "", false
	}
}

// ParseFormat parses a target format flag value ("dil", "json", "yaml", "xml").
func ParseFormat(s string) (Format, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "dil":
		return FormatDIL, true
	case "json":
		return FormatJSON, true
	case "yaml":
		return FormatYAML, true
	case "xml":
		return FormatXML, true
	default:
		return "", false
	}
}

// Label returns the human-readable format name used in CLI diagnostics.
func Label(f Format) string {
	switch f {
	case FormatDIL:
		return "text"
	case FormatJSON:
		return "JSON"
	case FormatYAML:
		return "YAML"
	case FormatXML:
		return "XML"
	default:
		return string(f)
	}
}

// Detect identifies the format of data read from path (empty for anonymous
// bytes, URLs, or inline sources). A recognized file extension takes
// precedence; otherwise the leading content is inspected after stripping a
// UTF-8 BOM and whitespace.
func Detect(path string, data []byte) Format {
	if path != "" {
		if f, ok := FormatForExt(path); ok {
			return f
		}
	}
	s := bytes.TrimLeft(stripBOM(data), " \t\r\n")
	if len(s) == 0 {
		return FormatJSON
	}
	switch s[0] {
	case '{':
		return FormatJSON
	case '<':
		return FormatXML
	}
	if isYAMLContent(s) {
		return FormatYAML
	}
	if dilsyntax.IsText(data) {
		return FormatDIL
	}
	return FormatJSON
}

// isYAMLContent reports whether s (already trimmed of BOM and leading
// whitespace) begins with a YAML document marker or top-level "dil:" mapping
// key, ignoring leading blank lines and '#' comment lines.
func isYAMLContent(s []byte) bool {
	rest := s
	for len(rest) > 0 {
		var line []byte
		if idx := bytes.IndexByte(rest, '\n'); idx >= 0 {
			line = rest[:idx]
			rest = rest[idx+1:]
		} else {
			line = rest
			rest = nil
		}
		trimmed := bytes.TrimLeft(line, " \t")
		trimmed = bytes.TrimRight(trimmed, "\r")
		if len(trimmed) == 0 || trimmed[0] == '#' {
			continue
		}
		if hasYAMLTokenPrefix(trimmed, "---") || hasYAMLTokenPrefix(trimmed, "%YAML") || hasYAMLTokenPrefix(trimmed, "dil:") {
			return true
		}
		return false
	}
	return false
}

func hasYAMLTokenPrefix(line []byte, prefix string) bool {
	if !bytes.HasPrefix(line, []byte(prefix)) {
		return false
	}
	if len(line) == len(prefix) {
		return true
	}
	c := line[len(prefix)]
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

// ToJSON converts a DIL document in JSON, .dil text, YAML, or XML into
// canonical DIL JSON. name is used as the diagnostic label in errors.
func ToJSON(name, path string, data []byte) ([]byte, error) {
	switch Detect(path, data) {
	case FormatJSON:
		return data, nil
	case FormatDIL:
		return dilsyntax.Compile(name, data)
	case FormatYAML:
		return yamlToJSON(name, data)
	case FormatXML:
		return xmlToJSON(name, data)
	default:
		return data, nil
	}
}

// ToJSONWithMap converts a DIL document to DIL JSON and, when the input is
// .dil text, also returns its source map. For JSON, YAML, and XML the source
// map is nil.
func ToJSONWithMap(name, path string, data []byte) ([]byte, *dilsyntax.SourceMap, error) {
	if Detect(path, data) == FormatDIL {
		return dilsyntax.CompileWithMap(name, data)
	}
	out, err := ToJSON(name, path, data)
	return out, nil, err
}

// FromJSON converts canonical DIL JSON into target format (dil, json, yaml, or xml).
func FromJSON(data []byte, target Format) ([]byte, error) {
	switch target {
	case FormatDIL:
		return dilsyntax.Print(data)
	case FormatJSON:
		return formatJSON(data)
	case FormatYAML:
		return jsonToYAML(data)
	case FormatXML:
		return jsonToXML(data)
	default:
		return nil, fmt.Errorf("unsupported target format %q", target)
	}
}

func formatJSON(data []byte) ([]byte, error) {
	clean := stripBOM(data)
	if _, err := decodeOrderedJSON(clean); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := json.Indent(&b, bytes.TrimSpace(clean), "", "  "); err != nil {
		return nil, errors.New("invalid JSON document")
	}
	b.WriteByte('\n')
	return b.Bytes(), nil
}

func stripBOM(data []byte) []byte {
	return bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
}

func labelError(name, msg string) error {
	if name != "" {
		return fmt.Errorf("%s: %s", name, msg)
	}
	return errors.New(msg)
}

// orderedMember and orderedMap preserve JSON/YAML/XML key ordering and exact
// numbers during format conversions.
type orderedMember struct {
	key string
	val any
}

type orderedMap []orderedMember

func (m orderedMap) get(key string) (any, bool) {
	for _, entry := range m {
		if entry.key == key {
			return entry.val, true
		}
	}
	return nil, false
}

func (m *orderedMap) set(key string, val any) {
	for i := range *m {
		if (*m)[i].key == key {
			(*m)[i].val = val
			return
		}
	}
	*m = append(*m, orderedMember{key: key, val: val})
}

func (m *orderedMap) deleteKey(key string) {
	for i := range *m {
		if (*m)[i].key == key {
			*m = append((*m)[:i], (*m)[i+1:]...)
			return
		}
	}
}

func (m orderedMap) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, entry := range m {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, err := json.Marshal(entry.key)
		if err != nil {
			return nil, err
		}
		vb, err := marshalNoEscape(entry.val)
		if err != nil {
			return nil, err
		}
		b.Write(kb)
		b.WriteByte(':')
		b.Write(vb)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func marshalNoEscape(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// decodeOrderedJSON decodes a single JSON document preserving object key order
// and numeric precision via json.Number.
func decodeOrderedJSON(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(stripBOM(data)))
	dec.UseNumber()
	v, err := decodeJSONValue(dec, 0)
	if err != nil {
		return nil, errors.New("invalid JSON document")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("expected a single JSON document")
	}
	return v, nil
}

func decodeJSONValue(dec *json.Decoder, depth int) (any, error) {
	if depth > maxDepth {
		return nil, errors.New("JSON nesting depth exceeded")
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	switch delim {
	case '{':
		obj := orderedMap{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key, ok := kt.(string)
			if !ok {
				return nil, errors.New("expected string key")
			}
			val, err := decodeJSONValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			obj.set(key, val)
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return obj, nil
	case '[':
		arr := []any{}
		for dec.More() {
			val, err := decodeJSONValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, val)
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return arr, nil
	default:
		return nil, errors.New("unexpected JSON delimiter")
	}
}
