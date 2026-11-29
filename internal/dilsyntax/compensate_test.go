package dilsyntax

import (
	"bytes"
	"strings"
	"testing"
)

func TestCompensateParseLowerPrintRoundTrip(t *testing.T) {
	src := `flow checkout(history: true, rollback: "auto") {
  message as in
    -> passthrough as reserve
         compensate(maximumRedeliveries: 2, redeliveryDelay: 250) as undo-reserve {
           log as release-warehouse
         }
    -> passthrough as charge
         catch(maximumRedeliveries: 1) as catch-charge {
           log as charge-err
         }
         compensate as undo-charge {
           setheader(name: "refunded", language: "simple", value: "true") as mark-refund
             -> log as refund-payment
         }
    -> log as done
}
`
	f, err := Parse("checkout.dil", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	data, sm, err := LowerWithMap("checkout.dil", f)
	if err != nil {
		t.Fatalf("LowerWithMap: %v", err)
	}
	if _, ok := sm.Option("checkout", "", "rollback"); !ok {
		t.Errorf("expected source map entry for rollback option")
	}
	if _, ok := sm.Step("checkout", "undo-reserve"); !ok {
		t.Errorf("expected source map entry for undo-reserve")
	}
	if _, ok := sm.Option("checkout", "undo-reserve", "maximumRedeliveries"); !ok {
		t.Errorf("expected source map entry for undo-reserve maximumRedeliveries")
	}
	if _, ok := sm.Step("checkout", "release-warehouse"); !ok {
		t.Errorf("expected source map entry for release-warehouse")
	}

	printed, err := Print(data)
	if err != nil {
		t.Fatalf("Print: %v", err)
	}
	if !strings.Contains(string(printed), "compensate(maximumRedeliveries: 2, redeliveryDelay: 250) as undo-reserve {") {
		t.Fatalf("printed DIL missing compensate with options:\n%s", printed)
	}
	if !strings.Contains(string(printed), "compensate as undo-charge {") {
		t.Fatalf("printed DIL missing undo-charge:\n%s", printed)
	}

	// Re-parse and re-lower printed text: must produce identical JSON.
	data2, err := Compile("printed.dil", printed)
	if err != nil {
		t.Fatalf("Compile printed: %v", err)
	}
	if !bytes.Equal(data, data2) {
		t.Fatalf("round-trip JSON mismatch:\nfirst:\n%s\nsecond:\n%s", data, data2)
	}
}

func TestCompensateBeforeCatchOrder(t *testing.T) {
	src := `flow f {
  message as in
    -> passthrough as work
         compensate as undo-work {
           log as undo
         }
         catch(maximumRedeliveries: 2) as retry-work
    -> log as done
}
`
	data, err := Compile("order.dil", []byte(src))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	printed, err := Print(data)
	if err != nil {
		t.Fatalf("Print: %v", err)
	}
	if _, err := Compile("printed.dil", printed); err != nil {
		t.Fatalf("re-Compile: %v\n%s", err, printed)
	}
}

func TestCompensateContextualStepName(t *testing.T) {
	// A step named "compensate" must still parse cleanly.
	src := `flow f {
  message as in
    -> compensate as c1
    -> log as done
}
`
	if _, err := Compile("contextual.dil", []byte(src)); err != nil {
		t.Fatalf("step named compensate should be valid: %v", err)
	}
}

func TestCompensateSyntaxRejections(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "inside on error",
			src: `flow f {
  message as in -> log as out
  on error {
    passthrough as p compensate { log as u } -> log as e
  }
}`,
			want: "error route cannot have a compensate",
		},
		{
			name: "inside catch",
			src: `flow f {
  message as in
    -> passthrough as p catch {
         passthrough as c compensate { log as u } -> log as e
       }
    -> log as out
}`,
			want: "error route cannot have a compensate",
		},
		{
			name: "nested inside compensate",
			src: `flow f {
  message as in
    -> passthrough as p compensate {
         passthrough as u compensate { log as u2 } -> log as uend
       }
    -> log as out
}`,
			want: "compensate route cannot have a compensate",
		},
		{
			name: "catch inside compensate",
			src: `flow f {
  message as in
    -> passthrough as p compensate {
         passthrough as u catch { log as e } -> log as uend
       }
    -> log as out
}`,
			want: "compensate route cannot have a catch",
		},
		{
			name: "empty compensate route",
			src: `flow f {
  message as in
    -> passthrough as p compensate {}
    -> log as out
}`,
			want: "needs a route",
		},
		{
			name: "duplicate compensate",
			src: `flow f {
  message as in
    -> passthrough as p compensate { log as u1 } compensate { log as u2 }
    -> log as out
}`,
			want: "at most one compensate",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(tc.name+".dil", []byte(tc.src))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got error %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}
