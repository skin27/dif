package camel_test

import (
	"strings"
	"testing"

	"dif/internal/transpile/camel"
)

func TestExportCompensateCommentsAndStrictRefusal(t *testing.T) {
	src := `flow checkout(rollback: "auto") {
  message as in
    -> passthrough as reserve
         compensate as undo-reserve {
           log as release-warehouse
         }
    -> log as done
}
`
	res, err := prepareAndExport(t, "checkout.dil", src, camel.Options{Format: camel.FormatYAML})
	if err != nil {
		t.Fatalf("Export YAML: %v", err)
	}
	if !strings.Contains(res.Text, `UNSUPPORTED DIF compensate "undo-reserve" on step "reserve"`) {
		t.Errorf("YAML output missing compensate comment:\n%s", res.Text)
	}
	if !hasWarning(res.Warnings, camel.CodeUnsupportedStep) {
		t.Errorf("expected unsupported-step warning, got %+v", res.Warnings)
	}

	xmlRes, err := prepareAndExport(t, "checkout.dil", src, camel.Options{Format: camel.FormatXML})
	if err != nil {
		t.Fatalf("Export XML: %v", err)
	}
	if !strings.Contains(xmlRes.Text, `<!-- UNSUPPORTED DIF compensate "undo-reserve" on step "reserve"`) {
		t.Errorf("XML output missing compensate comment:\n%s", xmlRes.Text)
	}

	_, err = prepareAndExport(t, "checkout.dil", src, camel.Options{Format: camel.FormatYAML, Strict: true})
	if err == nil || !strings.Contains(err.Error(), "strict export failed") {
		t.Fatalf("expected strict export refusal, got %v", err)
	}
}
