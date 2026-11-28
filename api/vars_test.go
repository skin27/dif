package api

import (
	"context"
	"strings"
	"testing"

	"dif/internal/flowcheck"
)

func TestExplainVarNotSet(t *testing.T) {
	msg, ok := ExplainDiagnostic(flowcheck.CodeVarNotSet)
	if !ok || !strings.Contains(msg, "setvar") {
		t.Fatalf("ExplainDiagnostic(var-not-set) = (%q, %v)", msg, ok)
	}
}

func TestFlowVariablesEndToEndAndValidation(t *testing.T) {
	src := `
format CrmProfile {
  mediaType: "application/json"
}

format EnrichedOrder {
  mediaType: "application/json"
}

map MergeOrderAndCustomer {
  input: "CrmProfile"
  output: "EnrichedOrder"
  language: "difmap/1"
  expression: ` + "`" + `{
    customerId: vars.customerId,
    originalOrder: vars.originalOrder,
    tier: payload.loyaltyTier
  }` + "`" + `
}

flow enrich-order(headers: "scoped") {
  rest(method: "post", path: "/orders") as in
    -> setvar(name: "originalOrder", language: "simple", value: "${body}") as save-order
    -> setvar(name: "customerId", language: "jsonpath", value: "$.customerId") as save-id
    -> https(path: "https://crm.example/customers/${var.customerId}", httpMethod: "GET") as fetch-crm
    -> mapper:MergeOrderAndCustomer as merge
    -> return as reply

  on error(useOriginalMessage: true) as dlq {
    setbody(language: "simple", expression: "orig=${body}|hdr=${header.X-Order}|err=${exception.message}") as fmt-err
  }
}

test "setvar feeds https URL and difmap/1 without setting user headers" {
  flow: "enrich-order"
  input: {body: ` + "`" + `{"id":"ORD-1","customerId":"C042"}` + "`" + `, headers: {"X-Order": "O-1"}}
  mocks: [{step: "fetch-crm", body: ` + "`" + `{"loyaltyTier":"gold"}` + "`" + `, headers: {"Content-Type": "application/json", "http.status": 200}, called: 1}]
  expect: {
    status: "ok"
    body: {
      customerId: "C042"
      originalOrder: ` + "`" + `{"id":"ORD-1","customerId":"C042"}` + "`" + `
      tier: "gold"
    }
  }
}

test "on error(useOriginalMessage: true) restores entry body and headers" {
  flow: "enrich-order"
  input: {body: ` + "`" + `{"id":"ORD-2","customerId":"C099"}` + "`" + `, headers: {"X-Order": "O-2"}}
  mocks: [{step: "fetch-crm", error: "crm timeout"}]
  expect: {
    status: "handled"
    body: ` + "`" + `orig={"id":"ORD-2","customerId":"C099"}|hdr=O-2|err=crm timeout` + "`" + `
  }
}
`
	sources := []ProgramSource{{Name: "enrich.dil", Data: []byte(src)}}
	prepared, err := PrepareProgram(context.Background(), sources, ProgramLimits{})
	if err != nil {
		t.Fatalf("PrepareProgram: %v", err)
	}
	if ds := prepared.Info().Diagnostics; len(ds) != 0 {
		t.Fatalf("expected zero diagnostics on valid flow, got %v", ds)
	}
	report, err := RunTests(context.Background(), sources, ProgramLimits{})
	if err != nil {
		t.Fatalf("RunTests: %v", err)
	}
	if report.Total != 2 || report.Failed != 0 {
		t.Fatalf("RunTests = %+v, want 2 passed, 0 failed", report)
	}
}

func TestCatchUseOriginalMessageInDIL(t *testing.T) {
	src := `
flow orders {
  message:in as in
    -> setbody(language: "constant", expression: "mutated") as step1
    -> setheader(name: "X-Temp", language: "constant", value: "temp") as step2
    -> https(path: "https://erp.example/post", httpMethod: "POST") as erp catch(useOriginalMessage: true) {
         setbody(language: "simple", expression: "body=${body}|keep=${header.X-Keep}|temp=${header.X-Temp}|step=${header.error.step}") as recover
       }
}

test "step-local catch restores original message" {
  flow: "orders"
  input: {body: "original-body", headers: {"X-Keep": "yes"}}
  mocks: [{step: "erp", error: "erp 503"}]
  expect: {
    status: "handled"
    body: "body=original-body|keep=yes|temp=|step=erp"
  }
}
`
	sources := []ProgramSource{{Name: "catch.dil", Data: []byte(src)}}
	report, err := RunTests(context.Background(), sources, ProgramLimits{})
	if err != nil {
		t.Fatalf("RunTests: %v", err)
	}
	if report.Total != 1 || report.Failed != 0 {
		t.Fatalf("RunTests = %+v, want 1 passed, 0 failed", report)
	}
}

func TestVarNotSetDiagnosticsForSimpleAndDifmap(t *testing.T) {
	src := `
format In {
  mediaType: "application/json"
}

format Out {
  mediaType: "application/json"
}

map UseTypo {
  input: "In"
  output: "Out"
  language: "difmap/1"
  expression: ` + "`" + `{ id: vars.customrId }` + "`" + `
}

flow typo-flow(headers: "scoped") {
  rest(method: "post", path: "/orders") as in
    -> setvar(name: "customerId", language: "jsonpath", value: "$.customerId") as save-id
    -> https(path: "https://crm.example/customers/${var.customrId}", httpMethod: "GET") as fetch-crm
    -> mapper:UseTypo as merge
    -> return as reply
}
`
	prepared, err := PrepareProgram(context.Background(), []ProgramSource{{Name: "typo.dil", Data: []byte(src)}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("PrepareProgram: %v", err)
	}
	var found []Diagnostic
	for _, d := range prepared.Info().Diagnostics {
		if d.Code == flowcheck.CodeVarNotSet {
			found = append(found, d)
		}
	}
	if len(found) != 2 {
		t.Fatalf("var-not-set diagnostics = %+v, want 2 (fetch-crm and merge)", found)
	}
	for _, d := range found {
		if d.Severity != SeverityWarning || d.Hint != "did you mean customerId?" {
			t.Errorf("unexpected diagnostic: %+v", d)
		}
	}
}
