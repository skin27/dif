package dilformat

import (
	"strings"
	"testing"

	flowdef "dif/flows/definition"
	flowimpl "dif/flows/impl"
	stepdef "dif/steps/definition"
)

func TestCompensateRoundTripAcrossFormats(t *testing.T) {
	dilSrc := `flow checkout(history: true, rollback: "auto") {
  message as in
    -> passthrough as reserve
         compensate(maximumRedeliveries: 2, redeliveryDelay: 250) as undo-reserve {
           log as release-warehouse
         }
    -> passthrough as charge
         compensate as undo-charge {
           log as refund-payment
         }
    -> log as done
}
`
	asJSON, err := ToJSON("checkout.dil", "checkout.dil", []byte(dilSrc))
	if err != nil {
		t.Fatalf("ToJSON: %v", err)
	}
	asYAML, err := FromJSON(asJSON, FormatYAML)
	if err != nil {
		t.Fatalf("FromJSON YAML: %v", err)
	}
	yamlJSON, err := ToJSON("checkout.yaml", "checkout.yaml", asYAML)
	if err != nil {
		t.Fatalf("ToJSON YAML: %v", err)
	}
	asXML, err := FromJSON(yamlJSON, FormatXML)
	if err != nil {
		t.Fatalf("FromJSON XML: %v", err)
	}
	if !strings.Contains(string(asXML), "<rollback>auto</rollback>") {
		t.Fatalf("XML missing <rollback>auto</rollback>:\n%s", asXML)
	}
	if !strings.Contains(string(asXML), "<compensate>") {
		t.Fatalf("XML missing <compensate>:\n%s", asXML)
	}
	xmlJSON, err := ToJSON("checkout.xml", "checkout.xml", asXML)
	if err != nil {
		t.Fatalf("ToJSON XML: %v", err)
	}
	backToDIL, err := FromJSON(xmlJSON, FormatDIL)
	if err != nil {
		t.Fatalf("FromJSON DIL: %v", err)
	}
	if !strings.Contains(string(backToDIL), `rollback: "auto"`) {
		t.Fatalf("round-tripped DIL missing rollback option:\n%s", backToDIL)
	}
	if !strings.Contains(string(backToDIL), "undo-reserve") || !strings.Contains(string(backToDIL), "undo-charge") {
		t.Fatalf("round-tripped DIL missing compensation ids:\n%s", backToDIL)
	}
	// Verify every format normalizes to a buildable flow with identical compensation graph.
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"dil", []byte(dilSrc)},
		{"json", asJSON},
		{"yaml", asYAML},
		{"xml", asXML},
		{"dil-roundtrip", backToDIL},
	} {
		norm, _, err := ToJSONWithMap(tc.name, tc.name, tc.data)
		if err != nil {
			t.Fatalf("%s ToJSON: %v", tc.name, err)
		}
		f, err := flowimpl.Parse(norm, flowimpl.Options{}, func(*flowdef.Node) (stepdef.Processor, error) { return nil, nil })
		if err != nil {
			t.Fatalf("%s Parse: %v", tc.name, err)
		}
		if f.Rollback != "auto" {
			t.Errorf("%s: Rollback = %q, want auto", tc.name, f.Rollback)
		}
		reserve := f.Source.Next[0]
		if reserve.Compensate == nil || reserve.Compensate.ID != "undo-reserve" {
			t.Fatalf("%s: reserve.Compensate = %+v, want undo-reserve", tc.name, reserve.Compensate)
		}
		if reserve.Compensate.Redeliveries != 2 || reserve.Compensate.RedeliveryDelay.Milliseconds() != 250 {
			t.Errorf("%s: reserve.Compensate retries = %d/%dms, want 2/250ms", tc.name, reserve.Compensate.Redeliveries, reserve.Compensate.RedeliveryDelay.Milliseconds())
		}
		if reserve.Compensate.Route == nil || reserve.Compensate.Route.ID != "release-warehouse" {
			t.Errorf("%s: reserve.Compensate.Route = %+v, want release-warehouse", tc.name, reserve.Compensate.Route)
		}
	}
}
