package camel_test

import (
	"strings"
	"testing"

	"dif/internal/transpile/camel"
)

func TestExportMaterializedViewsCommentsAndStrictRefusal(t *testing.T) {
	src := `flow orders {
  message as in
    -> passthrough as charge
}

view customer-totals {
  from: "orders/charge"
  key: "${header.customerId}"
  fields: { orders: { op: "count" } }
}

flow lookup {
  message as in
    -> view:customer-totals(operation: "get", key: "${header.customerId}") as get
}
`
	res, err := prepareAndExport(t, "views.dil", src, camel.Options{Format: camel.FormatYAML})
	if err != nil {
		t.Fatalf("Export YAML: %v", err)
	}
	if !strings.Contains(res.Text, `UNSUPPORTED DIF view "customer-totals"`) || !strings.Contains(res.Text, `UNSUPPORTED DIF step "get" (view)`) {
		t.Errorf("YAML output missing view comments:\n%s", res.Text)
	}
	if !hasWarning(res.Warnings, camel.CodeUnsupportedStep) {
		t.Errorf("expected unsupported-step warning, got %+v", res.Warnings)
	}

	xmlRes, err := prepareAndExport(t, "views.dil", src, camel.Options{Format: camel.FormatXML})
	if err != nil {
		t.Fatalf("Export XML: %v", err)
	}
	if !strings.Contains(xmlRes.Text, `<!-- UNSUPPORTED DIF view "customer-totals"`) {
		t.Errorf("XML output missing view comment:\n%s", xmlRes.Text)
	}

	// Strict mode must refuse.
	_, err = prepareAndExport(t, "views.dil", src, camel.Options{Format: camel.FormatYAML, Strict: true})
	if err == nil || !strings.Contains(err.Error(), "strict export failed") {
		t.Fatalf("expected strict export failure, got %v", err)
	}
}
