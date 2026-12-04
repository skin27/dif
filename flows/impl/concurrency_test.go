package impl

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

func flowWithOptions(options string) []byte {
	return []byte(`{"dil":{"integrations":{"integration":{"id":"i","flows":{"flow":{"id":"f","options":{` + options + `},"steps":{"step":[` +
		`{"id":"s","type":"source","uri":"message:in","links":{"link":{"id":"l1","bound":"out"}}},` +
		`{"id":"k","type":"sink","uri":"passthrough","links":{"link":{"id":"l1","bound":"in"}}}` +
		`]}}}}}}}`)
}

func TestParseFlowConcurrencyOptions(t *testing.T) {
	valid := []struct {
		name string
		opts string
		want int
	}{
		{"default omitted", "", 0},
		{"int 1", `"concurrency":1`, 1},
		{"int 8", `"concurrency":8`, 8},
		{"string 8", `"concurrency":"8"`, 8},
		{"max 1024", `"concurrency":1024`, 1024},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			f, err := Parse(flowWithOptions(tc.opts), Options{}, newNoop)
			if err != nil {
				t.Fatalf("Parse(%s): %v", tc.opts, err)
			}
			if f.Concurrency != tc.want {
				t.Errorf("Concurrency = %d, want %d", f.Concurrency, tc.want)
			}
		})
	}

	invalid := []string{
		`"concurrency":0`,
		`"concurrency":-2`,
		`"concurrency":1025`,
		`"concurrency":2.5`,
		`"concurrency":"0"`,
		`"concurrency":"1025"`,
		`"concurrency":"fast"`,
		`"concurrency":true`,
	}
	for _, opts := range invalid {
		t.Run("invalid_"+opts, func(t *testing.T) {
			if _, err := Parse(flowWithOptions(opts), Options{}, newNoop); err == nil || !strings.Contains(err.Error(), "options.concurrency") {
				t.Errorf("Parse(%s): err = %v, want options.concurrency error", opts, err)
			}
		})
	}
}

func TestParseFlowPartitionBy(t *testing.T) {
	loader := Options{PartitionKey: func(_ *flowdef.Flow, expr string) (func(context.Context, message.Message) (string, error), error) {
		if expr == "${broken" {
			return nil, errors.New("unclosed ${")
		}
		return func(_ context.Context, m message.Message) (string, error) {
			s, _ := m["customerId"].(string)
			return s, nil
		}, nil
	}}

	f, err := Parse(flowWithOptions(`"concurrency":4,"partitionBy":"${header.customerId}"`), loader, newNoop)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if f.Concurrency != 4 || f.PartitionExpr != "${header.customerId}" || f.PartitionKey == nil {
		t.Fatalf("got concurrency=%d expr=%q key=%v", f.Concurrency, f.PartitionExpr, f.PartitionKey != nil)
	}
	m := message.New("x")
	m["customerId"] = "c-42"
	key, err := f.PartitionKey(context.Background(), m)
	if err != nil || key != "c-42" {
		t.Fatalf("PartitionKey = %q, %v; want c-42", key, err)
	}

	if _, err := Parse(flowWithOptions(`"partitionBy":"   "`), loader, newNoop); err == nil || !strings.Contains(err.Error(), "options.partitionBy") {
		t.Errorf("whitespace partitionBy: err = %v", err)
	}
	if _, err := Parse(flowWithOptions(`"partitionBy":"${broken"`), loader, newNoop); err == nil || !strings.Contains(err.Error(), "options.partitionBy") {
		t.Errorf("broken partitionBy: err = %v", err)
	}
}

// Without a compiler the loader keeps the expression for the static checks
// and builds no key extractor, so the flow runs unpartitioned; an expression
// of blanks is still refused.
func TestParseFlowPartitionByWithoutCompiler(t *testing.T) {
	f, err := Parse(flowWithOptions(`"concurrency":4,"partitionBy":"${header.customerId}"`), Options{}, newNoop)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if f.PartitionExpr != "${header.customerId}" || f.PartitionKey != nil {
		t.Errorf("expr = %q, key = %v; want the expression and no key", f.PartitionExpr, f.PartitionKey != nil)
	}
	if _, err := Parse(flowWithOptions(`"partitionBy":"   "`), Options{}, newNoop); err == nil || !strings.Contains(err.Error(), "options.partitionBy: expression must not be empty") {
		t.Errorf("whitespace partitionBy: err = %v", err)
	}
}

// The loader asks Options.StepKnown, not a package variable, whether a step
// exists: an unknown step's references are left for its processor to report.
func TestParseStepKnown(t *testing.T) {
	bad := flowWithSteps(`{"id":"a","type":"source","uri":"timer","links":{"link":{"id":"b","bound":"out"}}},` +
		`{"id":"b","type":"sink","uri":"nosuchstep:message:nope","links":{"link":{"id":"b","bound":"in"}}}`)
	var asked []string
	loader := Options{StepKnown: func(name, kind string) bool {
		asked = append(asked, name+"/"+kind)
		return name != "nosuchstep"
	}}
	var uri string
	_, err := Parse(bad, loader, func(n *flowdef.Node) (stepdef.Processor, error) {
		if n.ID == "b" {
			uri = n.URI
		}
		return noop{}, nil
	})
	if err != nil {
		t.Fatalf("unknown step: err = %v, want the reference left unresolved", err)
	}
	if uri != "nosuchstep:message:nope" || !slices.Contains(asked, "nosuchstep/sink") {
		t.Errorf("uri = %q, asked = %v; want the URI as written and nosuchstep/sink asked", uri, asked)
	}

	// Without StepKnown every step is known, so the reference fails.
	if _, err := Parse(bad, Options{}, newNoop); err == nil || !strings.Contains(err.Error(), `step b: message "nope" not found`) {
		t.Errorf("no StepKnown: err = %v, want the unresolved message", err)
	}
}

func flowWithSteps(steps string) []byte {
	return []byte(`{"dil":{"integrations":{"integration":{"id":"i","flows":{"flow":{"id":"f","steps":{"step":[` + steps + `]}}}}}}}`)
}
