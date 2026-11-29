package diagram_test

import (
	"context"
	"strings"
	"testing"

	"dif/api"
	"dif/internal/diagram"
)

func TestDiagramRendersViewsAsCylinders(t *testing.T) {
	src := `flow orders {
  message as in
    -> passthrough as charge
}

view customer-totals {
  from: "orders/charge"
  durable: true
  key: "${header.customerId}"
  fields: {
    orders: { op: "count" }
    total:  { op: "sum", value: "${header.amount}" }
  }
}

flow top-api {
  message as in
    -> view:customer-totals(operation: "list") as list
}
`
	p, err := api.PrepareProgram(context.Background(), []api.ProgramSource{{Name: "views.dil", Data: []byte(src)}}, api.ProgramLimits{})
	if err != nil {
		t.Fatalf("PrepareProgram: %v", err)
	}
	info := p.Info()

	// Step-level diagram draws cylinder node linked from charge step.
	stepRes, err := diagram.Mermaid(info, diagram.Options{Level: diagram.LevelStep})
	if err != nil {
		t.Fatalf("Mermaid(step): %v", err)
	}
	if !strings.Contains(stepRes.Text, `[("customer-totals<br/>view")]`) || !strings.Contains(stepRes.Text, `-.->|"view (durable)"|`) {
		t.Errorf("step diagram missing view cylinder:\n%s", stepRes.Text)
	}
	if strings.Contains(stepRes.Text, "customerId") || strings.Contains(stepRes.Text, "amount") {
		t.Errorf("step diagram leaked view expressions:\n%s", stepRes.Text)
	}

	// Flow-level diagram draws cylinder node linked from orders and queried by top-api.
	flowRes, err := diagram.Mermaid(info, diagram.Options{Level: diagram.LevelFlow})
	if err != nil {
		t.Fatalf("Mermaid(flow): %v", err)
	}
	if !strings.Contains(flowRes.Text, `[("customer-totals<br/>view")]`) || !strings.Contains(flowRes.Text, `-.->|"view charge"|`) || !strings.Contains(flowRes.Text, `-.->|"query"|`) {
		t.Errorf("flow diagram missing view edges:\n%s", flowRes.Text)
	}
}
