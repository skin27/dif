package diagram

import (
	"context"
	"strings"
	"testing"

	"dif/api"
)

func TestDiagramCompensateDashedEdges(t *testing.T) {
	src := `flow checkout(rollback: "auto") {
  message as in
    -> passthrough as reserve
         compensate(maximumRedeliveries: 2) as undo-reserve {
           log as release-warehouse
         }
    -> passthrough as charge
         compensate as undo-charge {
           log as refund-payment
         }
    -> log as done
}
`
	prog, err := api.PrepareProgram(context.Background(), []api.ProgramSource{{Name: "checkout.dil", Data: []byte(src)}}, api.ProgramLimits{})
	if err != nil {
		t.Fatalf("PrepareProgram: %v", err)
	}
	res, err := Mermaid(prog.Info(), Options{Level: LevelStep})
	if err != nil {
		t.Fatalf("Mermaid: %v", err)
	}
	if !strings.Contains(res.Text, `-.->|"compensate: 2 redeliveries"|`) {
		t.Fatalf("diagram missing dashed compensate edge with redeliveries:\n%s", res.Text)
	}
	if !strings.Contains(res.Text, `-.->|"compensate"|`) {
		t.Fatalf("diagram missing dashed compensate edge:\n%s", res.Text)
	}
	if !strings.Contains(res.Text, "release-warehouse") || !strings.Contains(res.Text, "refund-payment") {
		t.Fatalf("diagram missing compensation route steps:\n%s", res.Text)
	}
}
