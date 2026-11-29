package impl

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	stepdef "dif/steps/definition"
)

// A view in dil.core.views is a declarative materialized view over a flow step:
// name, from (<flow>/<step>) or flow+step, status (completed), start (beginning),
// durable (false), key (Simple expression), optional where (Simple boolean
// expression), maxKeys (default 100000), and fields (named reducers).

// View reducer operations.
const (
	ViewOpCount  = "count"
	ViewOpSum    = "sum"
	ViewOpAvg    = "avg"
	ViewOpMin    = "min"
	ViewOpMax    = "max"
	ViewOpFirst  = "first"
	ViewOpLast   = "last"
	ViewOpSet    = "set"
	ViewOpLatest = "latest"
)

// View starting positions.
const (
	ViewStartBeginning = "beginning"
	ViewStartLatest    = "latest"
)

// DefaultViewMaxKeys bounds a view whose declaration does not set maxKeys.
const DefaultViewMaxKeys = 100000

// viewName is the form of a view's name: same rule as storeName (no colon,
// which separates a namespace from a name and a name from a key).
var viewName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,199}$`)

// viewFieldName is the form of a view field name.
var viewFieldName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,199}$`)

// ViewError describes an invalid view declaration.
type ViewError struct {
	View   string
	Field  string
	Reason string
}

func (e *ViewError) Error() string {
	if e.Field != "" {
		return fmt.Sprintf("view %q: %s: %s", e.View, e.Field, e.Reason)
	}
	return fmt.Sprintf("view %q: %s", e.View, e.Reason)
}

// ViewFieldSpec is a single reducer field in a view declaration.
type ViewFieldSpec struct {
	Name  string `json:"name"`
	Op    string `json:"op"`
	Value string `json:"value,omitempty"`
}

// ViewFieldInfo is the safe metadata of a view field (without expressions).
type ViewFieldInfo struct {
	Name string `json:"name"`
	Op   string `json:"op"`
}

// ViewInfo describes a view in dil.core.views without expressions or values.
type ViewInfo struct {
	Name    string          `json:"name"`
	Flow    string          `json:"flow"`
	Step    string          `json:"step"`
	Status  string          `json:"status"`
	Start   string          `json:"start"`
	Durable bool            `json:"durable"`
	MaxKeys int             `json:"maxKeys,omitempty"`
	Fields  []ViewFieldInfo `json:"fields,omitempty"`
}

// ViewSpec is the complete parsed specification of a declared view.
type ViewSpec struct {
	Name    string          `json:"name"`
	Flow    string          `json:"flow"`
	Step    string          `json:"step"`
	Status  string          `json:"status"`
	Start   string          `json:"start"`
	Durable bool            `json:"durable"`
	Key     string          `json:"key"`
	Where   string          `json:"where,omitempty"`
	MaxKeys int             `json:"maxKeys,omitempty"`
	Fields  []ViewFieldSpec `json:"fields"`

	err error // validation error captured during parsing, returned by Validate()
}

// Node returns the source target as <flow>/<step>.
func (v ViewSpec) Node() string { return v.Flow + "/" + v.Step }

// Validate returns the validation error of the view specification, if any.
func (v ViewSpec) Validate() error { return v.err }

// EffectiveMaxKeys returns MaxKeys, or DefaultViewMaxKeys when unset.
func (v ViewSpec) EffectiveMaxKeys() int {
	if v.MaxKeys > 0 {
		return v.MaxKeys
	}
	return DefaultViewMaxKeys
}

// NeedsHistory reports whether the view requires message history to run.
// Durable views and views starting from the beginning read history; in-memory
// views starting at latest can run on live taps without history.
func (v ViewSpec) NeedsHistory() bool {
	return v.Durable || v.Start == ViewStartBeginning
}

// Info returns the safe metadata of v (without expressions).
func (v ViewSpec) Info() ViewInfo {
	fields := make([]ViewFieldInfo, len(v.Fields))
	for i, f := range v.Fields {
		fields[i] = ViewFieldInfo{Name: f.Name, Op: f.Op}
	}
	return ViewInfo{
		Name:    v.Name,
		Flow:    v.Flow,
		Step:    v.Step,
		Status:  v.Status,
		Start:   v.Start,
		Durable: v.Durable,
		MaxKeys: v.MaxKeys,
		Fields:  fields,
	}
}

// StepView returns the lightweight stepdef.View binding for v.
func (v ViewSpec) StepView() stepdef.View {
	return stepdef.View{
		Name:    v.Name,
		Flow:    v.Flow,
		Step:    v.Step,
		Status:  v.Status,
		Start:   v.Start,
		Durable: v.Durable,
		MaxKeys: v.MaxKeys,
	}
}

// Equal reports whether v and other declare the same view configuration.
func (v ViewSpec) Equal(other ViewSpec) bool {
	return v.Name == other.Name &&
		v.Flow == other.Flow &&
		v.Step == other.Step &&
		v.Status == other.Status &&
		v.Start == other.Start &&
		v.Durable == other.Durable &&
		v.Key == other.Key &&
		v.Where == other.Where &&
		v.EffectiveMaxKeys() == other.EffectiveMaxKeys() &&
		slices.Equal(v.Fields, other.Fields)
}

// dilView is a view as written in DIL JSON.
type dilView struct {
	Name   string
	Fields map[string]any // the other fields, as written
}

func (v *dilView) UnmarshalJSON(data []byte) error {
	var all map[string]any
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	name, _ := all["name"].(string)
	delete(all, "name")
	*v = dilView{Name: name, Fields: all}
	return nil
}

func (v dilView) MarshalJSON() ([]byte, error) {
	out := map[string]any{"name": v.Name}
	maps.Copy(out, v.Fields)
	return json.Marshal(out)
}

func (v dilView) parse() ViewSpec {
	out := ViewSpec{
		Name:   v.Name,
		Status: stepdef.NodeCompleted,
		Start:  ViewStartBeginning,
	}
	fail := func(field, reason string) ViewSpec {
		if out.err == nil {
			out.err = &ViewError{View: v.Name, Field: field, Reason: reason}
		}
		return out
	}
	if !viewName.MatchString(v.Name) {
		return fail("name", "the name must be letters, digits, '_', '.' or '-' (no ':')")
	}
	var fromVal, flowVal, stepVal string
	hasFrom, hasFlow, hasStep := false, false, false
	var rawFields any
	hasFields := false

	for _, k := range slices.Sorted(maps.Keys(v.Fields)) {
		val := v.Fields[k]
		switch k {
		case "from":
			s, ok := val.(string)
			if !ok {
				return fail("from", "must be a string <flow>/<step>")
			}
			fromVal, hasFrom = strings.TrimSpace(s), true
		case "flow":
			s, ok := val.(string)
			if !ok {
				return fail("flow", "must be a flow id string")
			}
			flowVal, hasFlow = strings.TrimSpace(s), true
		case "step":
			s, ok := val.(string)
			if !ok {
				return fail("step", "must be a step id string")
			}
			stepVal, hasStep = strings.TrimSpace(s), true
		case "status":
			s, ok := val.(string)
			if !ok {
				return fail("status", "must be one of completed, failed, any")
			}
			s = strings.TrimSpace(s)
			switch s {
			case stepdef.NodeCompleted, stepdef.NodeFailed, stepdef.NodeAny:
				out.Status = s
			default:
				return fail("status", "must be one of completed, failed, any")
			}
		case "start":
			s, ok := val.(string)
			if !ok {
				return fail("start", "must be one of beginning, latest")
			}
			s = strings.TrimSpace(s)
			switch s {
			case ViewStartBeginning, ViewStartLatest:
				out.Start = s
			default:
				return fail("start", "must be one of beginning, latest")
			}
		case "durable":
			switch val {
			case true, "true":
				out.Durable = true
			case false, "false":
				out.Durable = false
			default:
				return fail("durable", "must be true or false")
			}
		case "key":
			s, ok := val.(string)
			if !ok {
				return fail("key", "must be a Simple expression string")
			}
			out.Key = strings.TrimSpace(s)
		case "where":
			s, ok := val.(string)
			if !ok {
				return fail("where", "must be a Simple expression string")
			}
			out.Where = strings.TrimSpace(s)
		case "maxKeys":
			n, err := nonNegativeInt(val)
			if err != nil {
				return fail("maxKeys", err.Error())
			}
			out.MaxKeys = n
		case "fields":
			rawFields, hasFields = val, true
		default:
			return fail(k, "unknown field; a view has name, from (or flow and step), status, start, durable, key, where, maxKeys and fields")
		}
	}

	switch {
	case hasFrom && (hasFlow || hasStep):
		return fail("from", "name the target either with from: \"<flow>/<step>\" or with flow and step, not both")
	case hasFrom:
		fl, st, ok := strings.Cut(fromVal, "/")
		if !ok || fl == "" || st == "" {
			return fail("from", "want \"<flow>/<step>\": the id of a flow, a slash and the id of one of its steps")
		}
		out.Flow, out.Step = fl, st
	case !hasFlow && !hasStep:
		return fail("from", "missing target: set from: \"<flow>/<step>\" or both flow and step")
	case !hasFlow || flowVal == "":
		return fail("flow", "step requires flow: the id of the flow the step is in")
	case !hasStep || stepVal == "":
		return fail("step", "flow requires step: the id of the step to project from")
	default:
		out.Flow, out.Step = flowVal, stepVal
	}

	if out.Key == "" {
		return fail("key", "key expression is required")
	}
	if !hasFields {
		return fail("fields", "at least one field reducer is required")
	}
	fmap, ok := rawFields.(map[string]any)
	if !ok || len(fmap) == 0 {
		return fail("fields", "fields must be a non-empty object mapping field names to {op, value}")
	}

	fields := make([]ViewFieldSpec, 0, len(fmap))
	for _, fname := range slices.Sorted(maps.Keys(fmap)) {
		if fname == "key" {
			return fail("fields.key", `field name "key" is reserved for the row key`)
		}
		if !viewFieldName.MatchString(fname) {
			return fail("fields."+fname, "field name must start with a letter or '_' and hold letters, digits, '_', '.' or '-'")
		}
		specMap, ok := fmap[fname].(map[string]any)
		if !ok {
			return fail("fields."+fname, "must be an object with op and optional value")
		}
		var op, valExpr string
		for _, fk := range slices.Sorted(maps.Keys(specMap)) {
			fv := specMap[fk]
			switch fk {
			case "op":
				s, ok := fv.(string)
				if !ok {
					return fail("fields."+fname+".op", "must be a string")
				}
				op = strings.TrimSpace(s)
			case "value":
				s, ok := fv.(string)
				if !ok {
					return fail("fields."+fname+".value", "must be a Simple expression string")
				}
				valExpr = strings.TrimSpace(s)
			default:
				return fail("fields."+fname+"."+fk, "unknown field option; a field has op and value")
			}
		}
		switch op {
		case ViewOpCount, ViewOpLatest:
			// value is optional
		case ViewOpSum, ViewOpAvg, ViewOpMin, ViewOpMax, ViewOpFirst, ViewOpLast, ViewOpSet:
			if valExpr == "" {
				return fail("fields."+fname+".value", fmt.Sprintf("op %q requires a value expression", op))
			}
		case "":
			return fail("fields."+fname+".op", "op is required")
		default:
			return fail("fields."+fname+".op", fmt.Sprintf("unknown op %q; want count, sum, avg, min, max, first, last, set or latest", op))
		}
		fields = append(fields, ViewFieldSpec{Name: fname, Op: op, Value: valExpr})
	}
	out.Fields = fields
	return out
}

// ViewSpecs returns the parsed view specifications declared in the document.
// Call Validate() on each spec to check for semantic errors.
func (d *Document) ViewSpecs() []ViewSpec {
	out := make([]ViewSpec, 0, len(d.doc.DIL.Core.Views.View))
	for _, v := range d.doc.DIL.Core.Views.View {
		out = append(out, v.parse())
	}
	return out
}

// ViewInfo describes the document's views without expressions.
func (d *Document) ViewInfo() []ViewInfo {
	out := []ViewInfo{}
	for _, v := range d.doc.DIL.Core.Views.View {
		out = append(out, v.parse().Info())
	}
	return out
}

// viewBindings returns the views the document's steps may refer to: its own by
// name, and those of its direct imports as <namespace>:<name>.
func (d *Document) viewBindings() map[string]stepdef.View {
	out := map[string]stepdef.View{}
	for _, v := range d.doc.DIL.Core.Views.View {
		out[v.Name] = v.parse().StepView()
	}
	for _, i := range d.Imports() {
		other := d.imports[i.Namespace]
		if other == nil {
			continue
		}
		for _, v := range other.doc.DIL.Core.Views.View {
			if _, ok := out[i.Namespace+":"+v.Name]; !ok {
				out[i.Namespace+":"+v.Name] = v.parse().StepView()
			}
		}
	}
	return out
}
