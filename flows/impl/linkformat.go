package impl

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"mime"
	"strings"
	"unicode/utf8"

	flowdef "dif/flows/definition"
	"dif/internal/mapping"
	"dif/message"
	stepdef "dif/steps/definition"

	"gopkg.in/yaml.v3"
)

// linkFormatSpec holds the resolved metadata and runtime validator for a link's
// declared format (either a built-in family or a named dil.core.formats format).
type linkFormatSpec struct {
	name     string // normalized display name: "json", "OrderIn", "common:OrderIn"
	family   string // stepdef.FamilyJSON, ...
	identity string // canonical identity matching flowcheck BodyType.Format; "" for built-ins
	named    bool   // true when resolved from dil.core.formats
	validate func(context.Context, message.Message) error
}

// builtinLinkFamily returns the normalized built-in family name (lowercase) if
// raw names one, or "" otherwise.
func builtinLinkFamily(raw string) string {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return ""
	}
	switch strings.ToLower(raw) {
	case stepdef.FamilyJSON:
		return stepdef.FamilyJSON
	case stepdef.FamilyXML:
		return stepdef.FamilyXML
	case stepdef.FamilyCSV:
		return stepdef.FamilyCSV
	case stepdef.FamilyYAML:
		return stepdef.FamilyYAML
	case stepdef.FamilyText:
		return stepdef.FamilyText
	case stepdef.FamilyBinary:
		return stepdef.FamilyBinary
	}
	return ""
}

// mediaTypeFamily maps a dil.core.formats mediaType to a body family.
func mediaTypeFamily(mediaType string) string {
	m, _, err := mime.ParseMediaType(mediaType)
	if err != nil {
		m = strings.ToLower(strings.TrimSpace(mediaType))
	}
	switch m {
	case "application/json":
		return stepdef.FamilyJSON
	case "application/xml":
		return stepdef.FamilyXML
	case "text/csv":
		return stepdef.FamilyCSV
	case "text/plain":
		return stepdef.FamilyText
	}
	return ""
}

// resolveLinkFormat resolves raw against d's visible dil.core.formats first,
// then against the built-in format families. Errors never quote raw so
// arbitrary or sensitive values are never leaked.
func (d *Document) resolveLinkFormat(raw string) (*linkFormatSpec, error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return nil, fmt.Errorf("unknown link format (want json, xml, csv, yaml, text, binary or a declared format)")
	}
	if d != nil {
		if f, err := d.format(raw); err == nil {
			contract, cerr := mapping.CompileContract(f, d.mappingLimits)
			if cerr != nil {
				return nil, fmt.Errorf("format %q: %w", raw, cerr)
			}
			id := f.Name
			if f.Origin != "" {
				id += " (" + f.Origin + ")"
			}
			return &linkFormatSpec{
				name:     raw,
				family:   mediaTypeFamily(f.MediaType),
				identity: id,
				named:    true,
				validate: func(ctx context.Context, m message.Message) error {
					if err := ctx.Err(); err != nil {
						return err
					}
					if err := contract.Check(ctx, map[string]any(m)); err != nil {
						return &flowdef.ContractError{Kind: "link", Reason: err.Error()}
					}
					return nil
				},
			}, nil
		}
	}
	if fam := builtinLinkFamily(raw); fam != "" {
		return builtinLinkFormatSpec(fam), nil
	}
	return nil, fmt.Errorf("unknown link format (want json, xml, csv, yaml, text, binary or a declared format)")
}

func builtinLinkFormatSpec(fam string) *linkFormatSpec {
	return &linkFormatSpec{
		name:     fam,
		family:   fam,
		validate: builtinLinkValidator(fam),
	}
}

// resolveFlowLinkFormats resolves and validates every link format annotation in
// df, checks inbound/outbound format agreement, and collects ReferenceInfo
// entries for named dil.core.formats references.
func (d *Document) resolveFlowLinkFormats(df dilFlow) (map[string]*linkFormatSpec, []ReferenceInfo, error) {
	specs := map[string]*linkFormatSpec{}
	resolve := func(raw string) (*linkFormatSpec, error) {
		if spec, ok := specs[raw]; ok {
			return spec, nil
		}
		spec, err := d.resolveLinkFormat(raw)
		if err != nil {
			return nil, err
		}
		specs[raw] = spec
		specs[spec.name] = spec
		return spec, nil
	}

	type linkEnd struct {
		step string
		spec *linkFormatSpec
	}
	inByID := map[string]linkEnd{}
	outByID := map[string]linkEnd{}
	var outOrder []string

	for _, s := range df.Steps.Step {
		for _, l := range s.Links.Link {
			if l.Format == "" {
				continue
			}
			spec, err := resolve(l.Format)
			if err != nil {
				return nil, nil, fmt.Errorf("step %s: link %s: %w", s.ID, l.ID, err)
			}
			switch l.Bound {
			case "in":
				inByID[l.ID] = linkEnd{step: s.ID, spec: spec}
			case "out":
				outByID[l.ID] = linkEnd{step: s.ID, spec: spec}
				outOrder = append(outOrder, l.ID)
			}
		}
	}

	// Also track outbound owners for links that only declared format on their inbound end.
	outOwner := map[string]string{}
	for _, s := range df.Steps.Step {
		for _, l := range s.Links.Link {
			if l.Bound == "out" {
				outOwner[l.ID] = s.ID
			}
		}
	}

	var refs []ReferenceInfo
	seenRef := map[string]bool{}
	for _, id := range outOrder {
		out := outByID[id]
		if in, ok := inByID[id]; ok && in.spec.name != out.spec.name {
			return nil, nil, fmt.Errorf("step %s: link %s: inbound and outbound link formats disagree", out.step, id)
		}
		if out.spec.named {
			refs = append(refs, ReferenceInfo{Step: out.step, Kind: "format", Name: out.spec.name})
		}
		seenRef[id] = true
	}
	for id, in := range inByID {
		if seenRef[id] {
			continue
		}
		if in.spec.named {
			stepID := outOwner[id]
			if stepID == "" {
				stepID = in.step
			}
			refs = append(refs, ReferenceInfo{Step: stepID, Kind: "format", Name: in.spec.name})
		}
	}

	if len(specs) == 0 {
		return nil, nil, nil
	}
	return specs, refs, nil
}

func builtinLinkValidator(family string) func(context.Context, message.Message) error {
	return func(ctx context.Context, m message.Message) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var body any
		if m != nil {
			body = m[message.Body]
		}
		if body == nil {
			return &flowdef.ContractError{Kind: "link", Reason: fmt.Sprintf("format %q requires a body", family)}
		}
		var err error
		switch family {
		case stepdef.FamilyJSON:
			err = validateBuiltinJSON(body)
		case stepdef.FamilyXML:
			err = validateBuiltinXML(body)
		case stepdef.FamilyCSV:
			err = validateBuiltinCSV(body)
		case stepdef.FamilyYAML:
			err = validateBuiltinYAML(body)
		case stepdef.FamilyText:
			err = validateBuiltinText(body)
		case stepdef.FamilyBinary:
			err = validateBuiltinBinary(body)
		default:
			err = fmt.Errorf("unsupported format %q", family)
		}
		if err != nil {
			return &flowdef.ContractError{Kind: "link", Reason: fmt.Sprintf("format %q: %s", family, err.Error())}
		}
		return nil
	}
}

func validateBuiltinJSON(body any) error {
	switch x := body.(type) {
	case string:
		if !utf8.ValidString(x) || !json.Valid([]byte(x)) {
			return fmt.Errorf("body is not valid JSON")
		}
		return nil
	case []byte:
		if !utf8.Valid(x) || !json.Valid(x) {
			return fmt.Errorf("body is not valid JSON")
		}
		return nil
	case json.RawMessage:
		if !utf8.Valid(x) || !json.Valid(x) {
			return fmt.Errorf("body is not valid JSON")
		}
		return nil
	case json.Number:
		if !json.Valid([]byte(x)) {
			return fmt.Errorf("body is not valid JSON")
		}
		return nil
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return nil
	case float32:
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return fmt.Errorf("body is not valid JSON")
		}
		return nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return fmt.Errorf("body is not valid JSON")
		}
		return nil
	default:
		if _, err := json.Marshal(x); err != nil {
			return fmt.Errorf("body is not valid JSON")
		}
		return nil
	}
}

func validateBuiltinXML(body any) error {
	data, err := bodyBytes(body)
	if err != nil {
		return err
	}
	if !utf8.Valid(data) {
		return fmt.Errorf("body is not valid UTF-8")
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return fmt.Errorf("body is not valid XML")
	}
	d := xml.NewDecoder(bytes.NewReader(data))
	depth := 0
	roots := 0
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("body is not valid XML")
		}
		switch t := tok.(type) {
		case xml.Directive:
			if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(string(t))), "DOCTYPE") {
				return fmt.Errorf("XML DOCTYPE is not allowed")
			}
		case xml.StartElement:
			if depth == 0 {
				roots++
				if roots > 1 {
					return fmt.Errorf("XML document has multiple root elements")
				}
			}
			depth++
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(t)) > 0 {
				return fmt.Errorf("body is not valid XML")
			}
		}
	}
	if roots != 1 || depth != 0 {
		return fmt.Errorf("body is not valid XML")
	}
	return nil
}

func validateBuiltinCSV(body any) error {
	data, err := bodyBytes(body)
	if err != nil {
		return err
	}
	if !utf8.Valid(data) {
		return fmt.Errorf("body is not valid UTF-8")
	}
	s := strings.TrimPrefix(string(data), "\xef\xbb\xbf")
	if strings.TrimSpace(s) == "" {
		return fmt.Errorf("body is not valid CSV")
	}
	r := csv.NewReader(strings.NewReader(s))
	rows := 0
	for {
		_, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("body is not valid CSV")
		}
		rows++
	}
	if rows == 0 {
		return fmt.Errorf("body is not valid CSV")
	}
	return nil
}

const maxLinkYAMLNodes = 1 << 20

func validateBuiltinYAML(body any) error {
	data, err := bodyBytes(body)
	if err != nil {
		return err
	}
	if !utf8.Valid(data) {
		return fmt.Errorf("body is not valid UTF-8")
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return fmt.Errorf("body is not valid YAML")
	}
	var doc yaml.Node
	if err := yaml.NewDecoder(bytes.NewReader(data)).Decode(&doc); err != nil {
		return fmt.Errorf("body is not valid YAML")
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return fmt.Errorf("body is not valid YAML")
	}
	nodes := 0
	if err := countYAMLNodes(&doc, &nodes, 0); err != nil {
		return err
	}
	return nil
}

func countYAMLNodes(n *yaml.Node, count *int, depth int) error {
	if n == nil {
		return nil
	}
	if depth > 128 {
		return fmt.Errorf("YAML nesting depth exceeded")
	}
	*count++
	if *count > maxLinkYAMLNodes {
		return fmt.Errorf("YAML node limit exceeded")
	}
	if n.Kind == yaml.AliasNode && n.Alias != nil {
		return countYAMLNodes(n.Alias, count, depth+1)
	}
	for _, c := range n.Content {
		if err := countYAMLNodes(c, count, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func validateBuiltinText(body any) error {
	switch x := body.(type) {
	case string:
		if !utf8.ValidString(x) {
			return fmt.Errorf("body is not valid UTF-8 text")
		}
		return nil
	case []byte:
		if !utf8.Valid(x) {
			return fmt.Errorf("body is not valid UTF-8 text")
		}
		return nil
	default:
		return fmt.Errorf("body must be text or UTF-8 bytes")
	}
}

func validateBuiltinBinary(body any) error {
	switch body.(type) {
	case []byte, string:
		return nil
	default:
		return fmt.Errorf("body must be bytes or string")
	}
}

func bodyBytes(body any) ([]byte, error) {
	switch x := body.(type) {
	case string:
		return []byte(x), nil
	case []byte:
		return x, nil
	default:
		return nil, fmt.Errorf("body must be text or bytes")
	}
}
