package impl

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	flowdef "dif/flows/definition"
	"dif/internal/mapping"
	"dif/message"
	stepdef "dif/steps/definition"
)

func nopProcessor(*flowdef.Node) (stepdef.Processor, error) { return nil, nil }

func TestLinkFormatBuiltinsAndNormalization(t *testing.T) {
	raw := `{
  "dil": {
    "integrations": {
      "integration": {
        "flows": {
          "flow": {
            "id": "f",
            "steps": {
              "step": [
                {"id": "s", "type": "source", "uri": "timer:t", "links": {"link": {"id": "l1", "bound": "out", "format": "JSON"}}},
                {"id": "a", "type": "action", "uri": "passthrough", "links": {"link": [
                  {"id": "l1", "bound": "in", "format": "json"},
                  {"id": "l2", "bound": "out"}
                ]}},
                {"id": "k", "type": "sink", "uri": "log", "links": {"link": {"id": "l2", "bound": "in", "format": "XML"}}}
              ]
            }
          }
        }
      }
    }
  }
}`
	f, err := Parse([]byte(raw), Options{}, nopProcessor)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if got := f.Source.Links[0]; got.Format != "json" || got.FormatFamily != stepdef.FamilyJSON || got.FormatIdentity != "" {
		t.Fatalf("source link = %+v", got)
	}
	if len(f.Source.LinkValidators) != 1 || f.Source.LinkValidators[0] == nil {
		t.Fatalf("expected validator on source link")
	}
	next := f.Source.Next[0]
	if got := next.Links[0]; got.Format != "xml" || got.FormatFamily != stepdef.FamilyXML || got.FormatIdentity != "" {
		t.Fatalf("propagated inbound link = %+v", got)
	}
	if len(next.LinkValidators) != 1 || next.LinkValidators[0] == nil {
		t.Fatalf("expected validator on propagated inbound link")
	}
	// Sink has no outbound links so LinkValidators stays nil.
	if next.Next[0].LinkValidators != nil {
		t.Fatalf("sink should have nil LinkValidators")
	}
}

func TestLinkFormatDisagreementAndUnknownRejectedWithoutLeaking(t *testing.T) {
	disagree := `{
  "dil": {
    "integrations": {
      "integration": {
        "flows": {
          "flow": {
            "id": "f",
            "steps": {
              "step": [
                {"id": "s", "type": "source", "uri": "timer:t", "links": {"link": {"id": "l1", "bound": "out", "format": "json"}}},
                {"id": "k", "type": "sink", "uri": "log", "links": {"link": {"id": "l1", "bound": "in", "format": "xml"}}}
              ]
            }
          }
        }
      }
    }
  }
}`
	if _, err := Parse([]byte(disagree), Options{}, nopProcessor); err == nil || !strings.Contains(err.Error(), "disagree") {
		t.Fatalf("expected disagree error, got %v", err)
	}

	unknown := `{
  "dil": {
    "integrations": {
      "integration": {
        "flows": {
          "flow": {
            "id": "f",
            "steps": {
              "step": [
                {"id": "s", "type": "source", "uri": "timer:t", "links": {"link": {"id": "l1", "bound": "out", "format": "SuperSecretTokenValue"}}},
                {"id": "k", "type": "sink", "uri": "log", "links": {"link": {"id": "l1", "bound": "in"}}}
              ]
            }
          }
        }
      }
    }
  }
}`
	_, err := Parse([]byte(unknown), Options{}, nopProcessor)
	if err == nil || !strings.Contains(err.Error(), "unknown link format") {
		t.Fatalf("expected unknown link format error, got %v", err)
	}
	if strings.Contains(err.Error(), "SuperSecretTokenValue") {
		t.Fatalf("error leaked raw format value: %v", err)
	}
}

func TestLinkFormatNamedAndImported(t *testing.T) {
	commonJSON := `{
  "dil": {
    "core": {
      "resources": {"resource": {"name": "OrderSchema", "content": "{\"type\":\"object\",\"required\":[\"sku\"]}"}},
      "formats": {"format": {"name": "OrderIn", "mediaType": "application/json", "schemaRef": "OrderSchema"}}
    }
  }
}`
	mainJSON := `{
  "dil": {
    "imports": {"import": {"path": "common.json", "namespace": "common"}},
    "integrations": {
      "integration": {
        "id": "orders",
        "flows": {
          "flow": {
            "id": "intake",
            "steps": {
              "step": [
                {"id": "s", "type": "source", "uri": "timer:t", "links": {"link": {"id": "l1", "bound": "out", "format": "common:OrderIn"}}},
                {"id": "k", "type": "sink", "uri": "log", "links": {"link": {"id": "l1", "bound": "in"}}}
              ]
            }
          }
        }
      }
    }
  }
}`
	commonDoc, err := DecodeDocument([]byte(commonJSON))
	if err != nil {
		t.Fatal(err)
	}
	mainDoc, err := DecodeDocument([]byte(mainJSON))
	if err != nil {
		t.Fatal(err)
	}
	commonDoc.BindScope("common.json", nil)
	mainDoc.BindScope("main.json", map[string]*Document{"common": commonDoc})
	if err := commonDoc.PrepareMappings(context.Background(), mapping.Limits{}); err != nil {
		t.Fatal(err)
	}
	if err := mainDoc.PrepareMappings(context.Background(), mapping.Limits{}); err != nil {
		t.Fatal(err)
	}
	plans, err := mainDoc.Plans(map[string]*Document{"common": commonDoc})
	if err != nil {
		t.Fatalf("Plans failed: %v", err)
	}
	if len(plans) != 1 {
		t.Fatalf("expected 1 plan, got %d", len(plans))
	}
	foundRef := false
	for _, ref := range plans[0].References {
		if ref.Kind == "format" && ref.Name == "common:OrderIn" && ref.Step == "s" {
			foundRef = true
		}
	}
	if !foundRef {
		t.Fatalf("expected format reference in FlowPlan.References, got %+v", plans[0].References)
	}
	f, err := plans[0].Build(Options{}, nopProcessor)
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	link := f.Source.Links[0]
	if link.Format != "common:OrderIn" || link.FormatFamily != stepdef.FamilyJSON || link.FormatIdentity != "OrderIn (common.json)" {
		t.Fatalf("link = %+v", link)
	}
	val := f.Source.LinkValidators[0]
	if err := val(context.Background(), message.Message{message.Body: `{"sku":"A1"}`}); err != nil {
		t.Fatalf("valid payload rejected: %v", err)
	}
	err = val(context.Background(), message.Message{message.Body: `{"qty":1}`})
	var ce *flowdef.ContractError
	if !errors.As(err, &ce) || ce.Kind != "link" {
		t.Fatalf("expected link ContractError for missing required sku, got %T (%v)", err, err)
	}
}

func TestBuiltinLinkValidators(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		family string
		valid  []any
		bad    []any
	}{
		{
			family: stepdef.FamilyJSON,
			valid:  []any{`{"a":1}`, `[1,2]`, `"hi"`, `42`, `true`, `null`, []byte(`{"k":"v"}`), json.RawMessage(`{"x":true}`), map[string]any{"a": 1}, []any{1, "x"}, 12, true, 3.14, json.Number("1.5")},
			bad:    []any{nil, "", "  ", "<xml/>", `{"a":1} extra`, []byte{0xff}, math.NaN(), func() {}},
		},
		{
			family: stepdef.FamilyXML,
			valid:  []any{`<a/>`, `<?xml version="1.0"?><!-- c --><root><x>1</x></root>`, []byte(`<ok/>`)},
			bad:    []any{nil, "", "   ", `{"a":1}`, `hello`, `<a><b></a>`, `<a/><b/>`, `<!DOCTYPE foo><a/>`, 123, []byte{0xff}},
		},
		{
			family: stepdef.FamilyCSV,
			valid:  []any{"a,b\n1,2\n", "\xef\xbb\xbfa,b\n\"x,y\",2\n", []byte("col\nval\n")},
			bad:    []any{nil, "", "   ", "a,b\n1,2,3\n", "\"unclosed", `{"a":1,"b":2}`, 42, []byte{0xff}},
		},
		{
			family: stepdef.FamilyYAML,
			valid:  []any{"a: 1\nb: [2, 3]\n", "---\n- one\n- two\n", []byte("key: value\n")},
			bad:    []any{nil, "", "   ", "a: [1, 2\n", 42, []byte{0xff}},
		},
		{
			family: stepdef.FamilyText,
			valid:  []any{"hello", "", []byte("utf8 text")},
			bad:    []any{nil, []byte{0xff, 0xfe}, map[string]any{"a": 1}, 42},
		},
		{
			family: stepdef.FamilyBinary,
			valid:  []any{[]byte{0xff, 0x00, 0x01}, []byte{}, "raw"},
			bad:    []any{nil, map[string]any{"a": 1}, 42},
		},
	}

	for _, tc := range cases {
		val := builtinLinkValidator(tc.family)
		for i, v := range tc.valid {
			if err := val(ctx, message.Message{message.Body: v}); err != nil {
				t.Errorf("%s valid[%d] (%T): unexpected error: %v", tc.family, i, v, err)
			}
		}
		for i, v := range tc.bad {
			err := val(ctx, message.Message{message.Body: v})
			var ce *flowdef.ContractError
			if !errors.As(err, &ce) || ce.Kind != "link" {
				t.Errorf("%s bad[%d] (%T): want link ContractError, got %T (%v)", tc.family, i, v, err, err)
			}
		}
	}
}
