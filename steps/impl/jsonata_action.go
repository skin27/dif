package impl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	jsonata "github.com/blues/jsonata-go"

	"dif/message"
	stepdef "dif/steps/definition"
)

// jsonataAction transforms a JSON body using a JSONata expression
// (github.com/blues/jsonata-go). The expression comes from resource
// (jsonata:ref:<name>) or the query option.
type jsonataAction struct {
	expr *jsonata.Expr
}

func newJSONataAction(_ string, p stepdef.Params) (stepdef.Processor, error) {
	src := strings.TrimSpace(p["resource"].(string))
	if src == "" {
		src = strings.TrimSpace(p["query"].(string))
	}
	if src == "" {
		return nil, fmt.Errorf("set one of the options resource (jsonata:ref:<name>) and query")
	}
	expr, err := jsonata.Compile(src)
	if err != nil {
		return nil, fmt.Errorf("invalid JSONata expression: %w", err)
	}
	return jsonataAction{expr: expr}, nil
}

func (a jsonataAction) Process(_ context.Context, m message.Message) (message.Message, error) {
	body := bytesOf(m[message.Body])
	var input any
	if err := json.Unmarshal(body, &input); err != nil {
		return nil, stepdef.Permanent(fmt.Errorf("jsonata: body is not JSON: %w", err))
	}
	res, err := a.expr.Eval(input)
	if err != nil {
		if errors.Is(err, jsonata.ErrUndefined) {
			m[message.Body] = "null"
			m[message.ContentType] = "application/json"
			return m, nil
		}
		return nil, fmt.Errorf("jsonata: %w", err)
	}
	out, err := json.Marshal(res)
	if err != nil {
		return nil, fmt.Errorf("jsonata: marshal result: %w", err)
	}
	m[message.Body] = string(out)
	m[message.ContentType] = "application/json"
	return m, nil
}
