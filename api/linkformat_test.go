package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	flowdef "dif/flows/definition"
	"dif/internal/flowcheck"
	"dif/message"
)

func TestExplainLinkFormatMismatch(t *testing.T) {
	text, ok := ExplainDiagnostic(flowcheck.CodeLinkFormatMismatch)
	if !ok || text == "" {
		t.Fatalf("ExplainDiagnostic(%q) = %q, %v", flowcheck.CodeLinkFormatMismatch, text, ok)
	}
}

func TestLinkFormatEndToEndInspectStaticAndRuntime(t *testing.T) {
	dir := t.TempDir()
	commonPath := filepath.Join(dir, "common.dil")
	commonSrc := `resource OrderSchema {
  content: ` + "`" + `{
    "type": "object",
    "required": ["sku"]
  }` + "`" + `
}

format OrderIn {
  mediaType: "application/json"
  schemaRef: "OrderSchema"
}
`
	if err := os.WriteFile(commonPath, []byte(commonSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	mainPath := filepath.Join(dir, "main.dil")
	mainSrc := `import "common.dil" as common

flow orders {
  timer:orders as in
    -[common:OrderIn]-> passthrough as ok
    -[json]-> passthrough as done

  on error(errorClass: "*ContractError") as bad-link {
    setbody(language: "simple", expression: "caught:${header.error.class}:${header.error.step}") as msg
      -> passthrough as err-done
  }
}
`
	if err := os.WriteFile(mainPath, []byte(mainSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	prepared, err := PrepareProgram(context.Background(), []ProgramSource{{Name: mainPath, Path: mainPath}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("PrepareProgram failed: %v", err)
	}
	info := prepared.Info()
	if len(info.Diagnostics) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", info.Diagnostics)
	}
	flowInfo := info.Flows[0].Flow
	if got := flowInfo.Steps[0].Links[0].Format; got != "common:OrderIn" {
		t.Fatalf("step 0 link format = %q, want common:OrderIn", got)
	}
	if got := flowInfo.Steps[1].Links[0].Format; got != "json" {
		t.Fatalf("step 1 link format = %q, want json", got)
	}
	foundFormatRef := false
	for _, ref := range info.Flows[0].References {
		if ref.Kind == "format" && ref.Name == "common:OrderIn" && ref.Step == "in" {
			foundFormatRef = true
		}
	}
	if !foundFormatRef {
		t.Fatalf("expected format reference in ProgramFlowInfo.References, got %+v", info.Flows[0].References)
	}

	prog, err := prepared.Load(context.Background(), nil, nil, nil)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	flow := prog.Flows[0]
	if err := flow.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer flow.Stop()

	// Valid OrderIn passes both links.
	out, err := flow.Request(context.Background(), message.New(`{"sku":"BOOK-1"}`))
	if err != nil {
		t.Fatalf("valid payload failed: %v", err)
	}
	if out[message.Body] != `{"sku":"BOOK-1"}` {
		t.Fatalf("body = %v", out[message.Body])
	}

	// Invalid OrderIn (missing required sku) triggers on error(errorClass: "*ContractError").
	out, err = flow.Request(context.Background(), message.New(`{"qty":2}`))
	if err != nil {
		t.Fatalf("handled contract error returned err: %v", err)
	}
	if got := out[message.Body]; got != "caught:*definition.ContractError:in" {
		t.Fatalf("body = %q, want caught:*definition.ContractError:in", got)
	}
}

func TestLinkFormatUnhandledContractError(t *testing.T) {
	src := `flow strict-json {
  timer:t as in
    -[json]-> passthrough as done
}
`
	prepared, err := PrepareProgram(context.Background(), []ProgramSource{{Name: "strict.dil", Data: []byte(src)}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("PrepareProgram failed: %v", err)
	}
	prog, err := prepared.Load(context.Background(), nil, nil, nil)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	flow := prog.Flows[0]
	if err := flow.Start(); err != nil {
		t.Fatal(err)
	}
	defer flow.Stop()

	_, err = flow.Request(context.Background(), message.New("<not-json/>"))
	var ce *flowdef.ContractError
	if !errors.As(err, &ce) || ce.Kind != "link" {
		t.Fatalf("expected unhandled link ContractError, got %T (%v)", err, err)
	}
}

func TestLinkFormatStaticMismatchSourceLocation(t *testing.T) {
	src := `flow mismatch {
  timer:t as in
    -> xmltojson as tojson
    -[xml]-> passthrough as done
}
`
	prepared, err := PrepareProgram(context.Background(), []ProgramSource{{Name: "mismatch.dil", Data: []byte(src)}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("PrepareProgram failed: %v", err)
	}
	ds := prepared.Info().Diagnostics
	if len(ds) != 1 {
		t.Fatalf("diagnostics = %+v, want 1", ds)
	}
	d := ds[0]
	if d.Code != flowcheck.CodeLinkFormatMismatch || d.Severity != SeverityError {
		t.Fatalf("diagnostic = %+v", d)
	}
	if d.File != "mismatch.dil" || d.Line != 4 || d.Col != 7 || d.Length != 3 {
		t.Fatalf("location = %s:%d:%d len=%d, want mismatch.dil:4:7 len=3", d.File, d.Line, d.Col, d.Length)
	}
	if !strings.Contains(d.Message, "xml") || !strings.Contains(d.Message, "JSON") {
		t.Fatalf("message = %q", d.Message)
	}
}

func TestLinkFormatNarrowingAfterOpaqueStepInDIL(t *testing.T) {
	src := `flow narrow {
  timer:t as in
    -> setbody(expression: "x") as opaque
    -[json]-> xslt(resource: "<xsl:stylesheet version='1.0' xmlns:xsl='http://www.w3.org/1999/XSL/Transform'/>") as bad
    -> passthrough as done
}
`
	prepared, err := PrepareProgram(context.Background(), []ProgramSource{{Name: "narrow.dil", Data: []byte(src)}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("PrepareProgram failed: %v", err)
	}
	ds := prepared.Info().Diagnostics
	if len(ds) != 1 || ds[0].Code != flowcheck.CodeBodyMismatch || ds[0].Step != "bad" {
		t.Fatalf("diagnostics = %+v, want body-mismatch on bad", ds)
	}
}
