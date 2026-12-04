package api

import (
	"context"
	"fmt"

	flowdef "dif/flows/definition"
	flowimpl "dif/flows/impl"
	"dif/internal/dilformat"
	"dif/internal/mapping"
	stepdef "dif/steps/definition"
	stepimpl "dif/steps/impl"
	"dif/steps/registry"
)

func validateProcessorChecks(steps *registry.Registry, checks []flowimpl.ProcessorCheck) error {
	for _, c := range checks {
		if e := steps.ValidateActionTemplate(c.Node, c.Dynamic); e != nil {
			if c.Step != "" {
				return fmt.Errorf("processor %q step %q (%s): %w", c.Name, c.Step, c.Origin, e)
			}
			return fmt.Errorf("processor %q (%s): %w", c.Name, c.Origin, e)
		}
		if e := stepimpl.ValidateFunctionExpressions(c.Node); e != nil {
			return e
		}
	}
	return nil
}
func validatePreparedNode(steps *registry.Registry, n *flowdef.Node) error {
	if err := steps.ValidateRedacted(n); err != nil {
		return err
	}
	if err := stepimpl.ValidateFunctionExpressions(n); err != nil {
		return err
	}
	return nil
}

// parseFlow retains the single-flow API, while preparing new declarations before
// constructing any processor, including definitions that the flow does not use.
func parseFlow(steps *registry.Registry, data []byte, construct func(*flowdef.Node) (stepdef.Processor, error)) (*flowdef.Flow, error) {
	// Documents in DIL text, YAML, or XML are converted to DIL JSON first.
	data, e := dilformat.ToJSON("", "", data)
	if e != nil {
		return nil, e
	}
	d, e := flowimpl.DecodeDocument(data)
	if e != nil {
		return nil, e
	}
	if len(d.Imports()) != 0 {
		return nil, fmt.Errorf("DIL imports require a program loader")
	}
	ctx := context.Background()
	if e = d.PrepareFunctions(ctx, mapping.Limits{}); e != nil {
		return nil, e
	}
	if e = d.PrepareMappings(ctx, mapping.Limits{}); e != nil {
		return nil, e
	}
	if e = d.PrepareServices(ctx, mapping.Limits{}); e != nil {
		return nil, e
	}
	checks, e := d.ProcessorChecks()
	if e != nil {
		return nil, e
	}
	if e = validateProcessorChecks(steps, checks); e != nil {
		return nil, e
	}
	plans, e := d.Plans(nil)
	if e != nil {
		return nil, e
	}
	if len(plans) != 1 {
		return nil, fmt.Errorf("expected exactly one flow, found %d", len(plans))
	}
	if _, e = plans[0].Build(loaderOptions(steps), func(n *flowdef.Node) (stepdef.Processor, error) {
		if err := steps.Validate(n); err != nil {
			return nil, err
		}
		return nil, stepimpl.ValidateFunctionExpressions(n)
	}); e != nil {
		return nil, e
	}
	return plans[0].Build(loaderOptions(steps), construct)
}
