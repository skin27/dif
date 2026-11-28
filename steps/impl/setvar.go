package impl

import (
	"context"
	"fmt"
	"strings"

	"dif/message"
	stepdef "dif/steps/definition"
)

// setVarAction sets one flow-scoped variable to the value of an expression.
type setVarAction struct {
	name  string
	value expression
}

func newSetVarAction(_ string, p stepdef.Params) (stepdef.Processor, error) {
	name := p["name"].(string)
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("option name: variable name is empty")
	}
	value, err := compileValue(flowOf(p), p["language"].(string), p["value"].(string), false)
	if err != nil {
		return nil, err
	}
	return setVarAction{name: name, value: value}, nil
}

func (a setVarAction) Process(ctx context.Context, m message.Message) (message.Message, error) {
	v, err := a.value.value(m, ctx)
	if err != nil {
		return nil, err
	}
	m.SetVar(a.name, storable(v))
	return m, nil
}

// removeVarAction removes flow-scoped variables whose name matches pattern and
// not excludePattern.
type removeVarAction struct {
	pattern, exclude headerPattern
}

func newRemoveVarAction(_ string, p stepdef.Params) (stepdef.Processor, error) {
	rawPattern := p["pattern"].(string)
	if strings.TrimSpace(rawPattern) == "" {
		return nil, fmt.Errorf("option pattern: pattern is empty")
	}
	pattern, err := compileHeaderPattern(rawPattern)
	if err != nil {
		return nil, fmt.Errorf("option pattern: %w", err)
	}
	exclude, err := compileHeaderPattern(p["excludePattern"].(string))
	if err != nil {
		return nil, fmt.Errorf("option excludePattern: %w", err)
	}
	return removeVarAction{pattern: pattern, exclude: exclude}, nil
}

func (a removeVarAction) Process(_ context.Context, m message.Message) (message.Message, error) {
	for k := range m.VarsCopy() {
		if a.pattern.match(k) && !a.exclude.match(k) {
			m.DeleteVar(k)
		}
	}
	return m, nil
}
