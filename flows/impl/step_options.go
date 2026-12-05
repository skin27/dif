// Reading the options of a step and resolving what they refer to in dil.core.

package impl

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"unicode/utf8"

	flowdef "dif/flows/definition"
)

// listOptions are the step options that DIL may write as a list of names; the
// steps' schemas only have scalar options, so they get the list as
// comma-separated text.
var listOptions = []string{"forwardHeaders"}

// textLists returns opts with the options of listOptions that are lists of
// strings as comma-separated text. Anything else stays as it is, for the
// step's schema to check.
func textLists(opts map[string]any) map[string]any {
	out, cloned := opts, false
	for _, name := range listOptions {
		list, ok := opts[name].([]any)
		if !ok {
			continue
		}
		parts := make([]string, 0, len(list))
		for _, v := range list {
			s, isText := v.(string)
			if !isText {
				parts = nil
				break
			}
			parts = append(parts, s)
		}
		if parts == nil && len(list) > 0 {
			continue
		}
		if !cloned {
			out, cloned = maps.Clone(opts), true
		}
		out[name] = strings.Join(parts, ",")
	}
	return out
}

// unknownSteps names the steps that DIL exports with the URI "unknown", by
// what only that step has in its type and options.
var unknownSteps = []struct {
	uri   string
	match func(dilStep) bool
}{
	{"deadletter", hasOption("", "deadLetterQueue")},
	{"flowlink", hasOption("", "targetFlowId")},
	{"flowlink", hasOption(flowdef.Source, "transport")},
	{"flv", hasRule("subcollection")},
	{"exceltoxml", hasRule("worksheet")},
	// formtoxml has no options at all, so any other option-less action is taken for it.
	{"formtoxml", func(s dilStep) bool { return s.Type == flowdef.Action && len(s.Options) == 0 }},
}

// hasOption matches a step of the type (any if empty) with the option.
func hasOption(kind, option string) func(dilStep) bool {
	return func(s dilStep) bool {
		_, ok := s.Options[option]
		return ok && (kind == "" || kind == s.Type)
	}
}

// hasRule matches a step whose option rules is a list with a rule that has the key.
func hasRule(key string) func(dilStep) bool {
	return func(s dilStep) bool {
		rules, _ := s.Options["rules"].([]any)
		for _, r := range rules {
			if rule, _ := r.(map[string]any); rule[key] != nil {
				return true
			}
		}
		return false
	}
}

// isCustomEntrySource reports whether uri names a Fluxygen custom step / flow
// component entry action that DIL exports with type "source".
func isCustomEntrySource(uri string) bool {
	name, _, _ := strings.Cut(uri, ":")
	return name == "setbody" || name == "setheaders"
}

// knownURI returns the step's URI; for "unknown", the URI of the step its
// type and options identify, if any.
func knownURI(s dilStep) string {
	if s.URI == "unknown" {
		for _, u := range unknownSteps {
			if u.match(s) {
				return u.uri
			}
		}
	}
	return s.URI
}

// jsonOptionSteps are the steps whose option rules is a list of objects. The
// steps' schemas only have scalar options, so they get the list as JSON text.
var jsonOptionSteps = map[string]bool{"flv": true, "exceltoxml": true}

// stepOptions returns the options and URI of a step that refers to nothing in
// dil.core.
func stepOptions(s dilStep) (map[string]any, string, error) {
	uri := knownURI(s)
	scheme, _, _ := strings.Cut(uri, ":")
	if scheme == "settenantvariable" {
		return decodedValue(s.Options), uri, nil
	}
	if scheme == "https" {
		if cs, ok := s.Options["certificateStore"]; ok && cs != nil {
			if _, isText := cs.(string); !isText {
				data, err := json.Marshal(cs)
				if err != nil {
					return nil, "", err
				}
				opts := maps.Clone(s.Options)
				opts["certificateStore"] = string(data)
				return opts, uri, nil
			}
		}
	}
	if !jsonOptionSteps[scheme] {
		return s.Options, uri, nil
	}
	rules, ok := s.Options["rules"]
	if _, isText := rules.(string); !ok || isText {
		return s.Options, uri, nil
	}
	data, err := json.Marshal(rules)
	if err != nil {
		return nil, "", err
	}
	opts := maps.Clone(s.Options)
	opts["rules"] = string(data)
	return opts, uri, nil
}

// decodedValue returns the options of a settenantvariable step with its value
// as text. DIL carries that value in base64, such as dGVzdA== for test. A value
// that is no base64, or does not decode to text, is already the text itself.
func decodedValue(opts map[string]any) map[string]any {
	v, ok := opts["value"].(string)
	if !ok || v == "" {
		return opts
	}
	raw, err := base64.StdEncoding.DecodeString(v)
	if err != nil || !utf8.Valid(raw) {
		return opts
	}
	for _, r := range string(raw) {
		if r < ' ' && r != '\n' && r != '\r' && r != '\t' {
			return opts
		}
	}
	out := maps.Clone(opts)
	out["value"] = string(raw)
	return out
}

// resolveRefs returns the step's options and URI, resolving what the URI or
// options refer to in dil.core, so the processor needs no knowledge of DIL:
//
//   - <scheme>:message:<name> (such as setheaders) adds the option "headers":
//     that message's headers as a JSON array of {name, value, language}
//   - <scheme>:ref:<name> (such as jsonvalidator) adds the option "resource":
//     that resource's content; the URI becomes <scheme>
//   - option privateKeyUri or keyFileName "ref:<name>" is replaced by that resource's content
func resolveRefs(s dilStep, core coreRefs) (map[string]any, string, error) {
	opts, uri, err := resolveStepURI(s, core)
	if err != nil {
		return nil, "", err
	}
	for _, opt := range []string{"privateKeyUri", "keyFileName"} {
		if ref, ok := opts[opt].(string); ok {
			if name, isRef := strings.CutPrefix(ref, "ref:"); isRef {
				content, found := core.resources[name]
				if !found {
					return nil, "", fmt.Errorf("resource %q not found in dil.core.resources", name)
				}
				out := make(map[string]any, len(opts))
				maps.Copy(out, opts)
				out[opt] = content
				opts = out
			}
		}
	}
	return opts, uri, nil
}

func resolveStepURI(s dilStep, core coreRefs) (map[string]any, string, error) {
	scheme, rest, _ := strings.Cut(s.URI, ":")
	// Mapper and service steps own their full name suffix, including imported
	// namespaces named "ref" or "message". Those are not legacy resource/message URIs.
	if scheme == "mapper" || scheme == "service" || scheme == "store" {
		return s.Options, s.URI, nil
	}
	if name, ok := strings.CutPrefix(rest, "ref:"); ok {
		content, ok := core.resources[name]
		if !ok {
			return nil, "", fmt.Errorf("resource %q not found in dil.core.resources", name)
		}
		opts := make(map[string]any, len(s.Options)+1)
		maps.Copy(opts, s.Options)
		opts["resource"] = content
		return opts, scheme, nil
	}
	name, ok := strings.CutPrefix(rest, "message:")
	if !ok {
		return stepOptions(s)
	}
	m, ok := core.messages[name]
	if !ok {
		return nil, "", fmt.Errorf("message %q not found in dil.core.messages", name)
	}

	headers := make([]map[string]string, 0, len(m.Headers.Header))
	for _, h := range m.Headers.Header {
		headers = append(headers, map[string]string{"name": h.Name, "value": h.Value, "language": h.Language})
	}
	data, err := json.Marshal(headers)
	if err != nil {
		return nil, "", err
	}
	opts := make(map[string]any, len(s.Options)+1)
	maps.Copy(opts, s.Options)
	opts["headers"] = string(data)
	return opts, s.URI, nil
}
