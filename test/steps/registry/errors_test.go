package registry_test

import (
	"errors"
	"reflect"
	"testing"

	flowdef "dif/flows/definition"
	stepdef "dif/steps/definition"
	"dif/steps/registry"
)

// TestTypedErrors: the registry's errors are typed, so a caller can report
// each problem with its option and a suggestion, while their text is what it
// always was.
func TestTypedErrors(t *testing.T) {
	r := testRegistry(t)
	schema := `{"type": "object", "properties": {
		"method": {"type": "string", "enum": ["get", "post"]},
		"count": {"type": "integer", "minimum": 1},
		"flag": {"type": "boolean"},
		"name": {"type": "string"}
	}, "required": ["name"], "additionalProperties": false}`
	if err := r.Register(stepdef.Definition{Name: "web", Kind: stepdef.Action, Schema: []byte(schema), New: newRecorder}); err != nil {
		t.Fatal(err)
	}

	n := &flowdef.Node{ID: "w", Kind: flowdef.Action, URI: "web", Options: map[string]any{
		"methd": "post", "method": "put", "count": 0.0, "flag": "maybe"}}
	err := r.Validate(n)
	const text = `web: option count: 0 is less than 1; option flag: want boolean, got "maybe"; option method: "put" is not one of "get", "post"; unknown option methd; missing required option name`
	if err == nil || err.Error() != text {
		t.Fatalf("err = %v\nwant %s", err, text)
	}
	var options *registry.OptionErrors
	if !errors.As(err, &options) {
		t.Fatalf("%T is no *OptionErrors", err)
	}
	want := []registry.OptionProblem{
		{Option: "count", Kind: registry.OptionRange, Message: "option count: 0 is less than 1"},
		{Option: "flag", Kind: registry.OptionType, Message: `option flag: want boolean, got "maybe"`},
		{Option: "method", Kind: registry.OptionEnum, Message: `option method: "put" is not one of "get", "post"`},
		{Option: "methd", Kind: registry.OptionUnknown, Message: "unknown option methd", Suggestions: []string{"method"}},
		{Option: "name", Kind: registry.OptionMissing, Message: "missing required option name"},
	}
	if !reflect.DeepEqual(options.Problems, want) {
		t.Errorf("problems = %+v\nwant %+v", options.Problems, want)
	}

	// Redacted, the values are omitted from the messages.
	err = r.ValidateRedacted(n)
	if !errors.As(err, &options) || options.Problems[1].Message != "option flag: want boolean, got [value omitted]" {
		t.Errorf("redacted: %v", err)
	}

	for _, tc := range []struct {
		node        flowdef.Node
		text        string
		problem     string
		kinds       []string
		suggestions []string
	}{
		// Steps of the node's own kind are suggested first.
		{flowdef.Node{Kind: flowdef.Action, URI: "weeb:x"}, `no processor for "weeb" (action)`, "no step named weeb", nil, []string{"web"}},
		{flowdef.Node{Kind: flowdef.Action, URI: "recc"}, `no processor for "recc" (action)`, "no step named recc", nil, []string{"rec"}},
		{flowdef.Node{Kind: flowdef.Source, URI: "zzzzzz"}, `no processor for "zzzzzz" (source)`, "no step named zzzzzz", nil, nil},
		// A step of another kind: the kinds it has, no suggestion.
		{flowdef.Node{Kind: flowdef.Source, URI: "rec"}, `no processor for "rec" (source)`, "rec is no source step; it is an action", []string{"action"}, nil},
	} {
		err := r.Validate(&tc.node)
		var unknown *registry.UnknownStepError
		if !errors.As(err, &unknown) || err.Error() != tc.text {
			t.Errorf("%s: %T %v, want %s", tc.node.URI, err, err, tc.text)
			continue
		}
		if unknown.Problem() != tc.problem || !reflect.DeepEqual(unknown.Kinds, tc.kinds) || !reflect.DeepEqual(unknown.Suggestions, tc.suggestions) {
			t.Errorf("%s: %q %q %q", tc.node.URI, unknown.Problem(), unknown.Kinds, unknown.Suggestions)
		}
	}
	if !r.Has("rec", flowdef.Sink) || r.Has("rec", flowdef.Source) {
		t.Error("Has does not follow the kinds a node can use")
	}
}
