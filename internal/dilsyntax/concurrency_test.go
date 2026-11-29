package dilsyntax

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestFlowConcurrencyOptionsRoundTrip(t *testing.T) {
	src := `flow orders(concurrency: 8, partitionBy: "${header.customerId}") {
  message:in -> passthrough
}
`
	f, err := Parse("orders.dil", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	j, err := Lower("orders.dil", f)
	if err != nil {
		t.Fatalf("Lower: %v", err)
	}

	var doc struct {
		DIL struct {
			Integrations struct {
				Integration []struct {
					Flows struct {
						Flow []struct {
							ID      string `json:"id"`
							Options struct {
								Concurrency int    `json:"concurrency"`
								PartitionBy string `json:"partitionBy"`
							} `json:"options"`
						} `json:"flow"`
					} `json:"flows"`
				} `json:"integration"`
			} `json:"integrations"`
		} `json:"dil"`
	}
	if err := json.Unmarshal(j, &doc); err != nil {
		t.Fatalf("Unmarshal lowered JSON: %v", err)
	}
	fl := doc.DIL.Integrations.Integration[0].Flows.Flow[0]
	if fl.ID != "orders" || fl.Options.Concurrency != 8 || fl.Options.PartitionBy != "${header.customerId}" {
		t.Fatalf("lowered flow = %+v", fl)
	}

	printed, err := Print(j)
	if err != nil {
		t.Fatalf("Print: %v", err)
	}
	if !strings.Contains(string(printed), `concurrency: 8`) || !strings.Contains(string(printed), `partitionBy: "${header.customerId}"`) {
		t.Fatalf("printed DIL missing concurrency/partitionBy:\n%s", printed)
	}
	f2, err := Parse("printed.dil", printed)
	if err != nil {
		t.Fatalf("Parse printed: %v", err)
	}
	j2, err := Lower("printed.dil", f2)
	if err != nil {
		t.Fatalf("Lower printed: %v", err)
	}
	if string(j) != string(j2) {
		t.Fatalf("round-trip JSON mismatch:\nwant: %s\ngot:  %s", j, j2)
	}
}

func TestFlowHistoryOptionRoundTrip(t *testing.T) {
	src := "flow audit(history: false) {\n  message:in -> passthrough\n}\n"
	lowered, err := Compile("audit.dil", []byte(src))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	var doc struct {
		DIL struct {
			Integrations struct {
				Integration []struct {
					Flows struct {
						Flow []struct {
							Options map[string]any `json:"options"`
						} `json:"flow"`
					} `json:"flows"`
				} `json:"integration"`
			} `json:"integrations"`
		} `json:"dil"`
	}
	if err := json.Unmarshal(lowered, &doc); err != nil {
		t.Fatalf("Unmarshal lowered JSON: %v", err)
	}
	if got := doc.DIL.Integrations.Integration[0].Flows.Flow[0].Options["history"]; got != false {
		t.Fatalf("options.history = %#v, want false", got)
	}
	printed, err := Print(lowered)
	if err != nil {
		t.Fatalf("Print: %v", err)
	}
	if !strings.Contains(string(printed), "flow audit(history: false)") {
		t.Fatalf("printed DIL lost the history option:\n%s", printed)
	}
	again, err := Compile("printed.dil", printed)
	if err != nil || string(again) != string(lowered) {
		t.Fatalf("the printed text does not compile to the same DIL: %v\n%s\n%s", err, again, lowered)
	}
}
