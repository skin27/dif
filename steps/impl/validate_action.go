package impl

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"dif/message"
	stepdef "dif/steps/definition"
)

// jsonValidationException is the class Camel's json-validator throws, which the
// platform writes in the body of a message that is not valid. Flows tell the
// two outcomes apart by it ("${bodyAs(String)} contains 'JsonValidationException'").
const jsonValidationException = "org.apache.camel.component.jsonvalidator.JsonValidationException"

// validateAction checks a JSON body against a JSON Schema, given inline or
// in a file. A valid message passes on unchanged; an invalid one fails with
// every problem found, each at its JSON Pointer (or, for jsonvalidator, writes
// JsonValidationException and the problems to the body so a router can branch).
type validateAction struct {
	schema *jsonSchema
	report bool
}

func newValidateAction(_ string, p stepdef.Params) (stepdef.Processor, error) {
	inline, file, res := p["schema"].(string), p["schemaFile"].(string), p["resource"].(string)
	set := 0
	for _, s := range []string{inline, file, res} {
		if s != "" {
			set++
		}
	}
	var data []byte
	switch {
	case set != 1:
		return nil, fmt.Errorf("set one of the options schema and schemaFile (or validate:ref:<name>)")
	case inline != "":
		data = []byte(inline)
	case res != "":
		data = []byte(res)
	default:
		var err error
		if data, err = os.ReadFile(file); err != nil {
			return nil, fmt.Errorf("option schemaFile: %w", err)
		}
	}
	s, err := compileJSONSchema(data)
	if err != nil {
		return nil, err
	}
	return validateAction{schema: s}, nil
}

func (a validateAction) Process(_ context.Context, m message.Message) (message.Message, error) {
	var v any
	if err := json.Unmarshal(bytesOf(m[message.Body]), &v); err != nil {
		if a.report {
			m[message.Body] = fmt.Sprintf("%s: Validation failed: body is not JSON: %v", jsonValidationException, err)
			return m, nil
		}
		return nil, stepdef.Permanent(fmt.Errorf("body is not JSON: %w", err))
	}
	var problems []string
	a.schema.validate(v, "", &problems)
	if problems != nil {
		if a.report {
			m[message.Body] = fmt.Sprintf("%s: Validation failed: %s", jsonValidationException, strings.Join(problems, "; "))
			return m, nil
		}
		return nil, stepdef.Permanent(fmt.Errorf("body is not valid: %s", strings.Join(problems, "; ")))
	}
	return m, nil
}

// newJSONValidator is the jsonvalidator action with its schema from a DIL resource
// (jsonvalidator:ref:<name>), as the option resource. Like xmlvalidator, it writes
// JsonValidationException to the body on invalid JSON or schema violations instead
// of failing the message.
func newJSONValidator(_ string, p stepdef.Params) (stepdef.Processor, error) {
	s, err := compileJSONSchema([]byte(p["resource"].(string)))
	if err != nil {
		return nil, err
	}
	return validateAction{schema: s, report: true}, nil
}
