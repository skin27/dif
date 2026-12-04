package impl

import (
	"errors"
	"strings"
	"testing"
	"time"

	flowdef "dif/flows/definition"
	"dif/internal/dilsyntax"
	stepdef "dif/steps/definition"
)

func TestBuildCompensateAndRollbackOption(t *testing.T) {
	src := `flow orders(rollback: "manual") {
  message as in
    -> passthrough as reserve
         compensate(maximumRedeliveries: 3, redeliveryDelay: 100, backoffMultiplier: 2, maximumRedeliveryDelay: 500) as undo-reserve {
           log as release
         }
    -> log as done
}
`
	data, err := dilsyntax.Compile("orders.dil", []byte(src))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	f, err := Parse(data, Options{}, func(*flowdef.Node) (stepdef.Processor, error) { return nil, nil })
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if f.Rollback != "manual" {
		t.Fatalf("Rollback = %q, want manual", f.Rollback)
	}
	reserve := f.Source.Next[0]
	if reserve.Compensate == nil {
		t.Fatalf("reserve.Compensate is nil")
	}
	if reserve.Compensate.ID != "undo-reserve" ||
		reserve.Compensate.Redeliveries != 3 ||
		reserve.Compensate.RedeliveryDelay != 100*time.Millisecond ||
		reserve.Compensate.Backoff != 2 ||
		reserve.Compensate.MaxDelay != 500*time.Millisecond {
		t.Fatalf("unexpected compensation config: %+v", reserve.Compensate)
	}
	if reserve.Compensate.Route == nil || reserve.Compensate.Route.ID != "release" {
		t.Fatalf("unexpected compensation route: %+v", reserve.Compensate.Route)
	}
}

func TestInvalidRollbackOptionReturnsOptionError(t *testing.T) {
	src := `flow orders(rollback: "always") {
  message as in -> log as done
}`
	data, err := dilsyntax.Compile("bad.dil", []byte(src))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	_, err = Parse(data, Options{}, func(*flowdef.Node) (stepdef.Processor, error) { return nil, nil })
	if err == nil {
		t.Fatalf("expected error for invalid rollback option")
	}
	var oe *OptionError
	if !errors.As(err, &oe) || oe.Option != "rollback" {
		t.Fatalf("expected *OptionError for rollback, got %T: %v", err, err)
	}
}

func TestInvalidCompensateOptionRejected(t *testing.T) {
	src := `flow orders {
  message as in
    -> passthrough as reserve compensate(errorClass: "*") { log as release }
    -> log as done
}`
	data, err := dilsyntax.Compile("badopt.dil", []byte(src))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	_, err = Parse(data, Options{}, func(*flowdef.Node) (stepdef.Processor, error) { return nil, nil })
	if err == nil || !strings.Contains(err.Error(), "unknown option errorClass") {
		t.Fatalf("expected unknown option errorClass, got %v", err)
	}
}
