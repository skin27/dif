package definition_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"testing"

	stepdef "dif/steps/definition"
)

type denyAll struct{}

func (denyAll) Permit(c stepdef.Capability) error {
	return &stepdef.CapabilityError{Kind: c.Kind, Target: c.Target}
}

// TestPermanent: a marked error keeps its text and its cause, is found
// through %w and errors.Join, and is not nested when marked twice.
func TestPermanent(t *testing.T) {
	cause := fs.ErrNotExist
	marked := stepdef.Permanent(cause)
	tests := []struct {
		name      string
		err       error
		permanent bool
		text      string
	}{
		{"nil", stepdef.Permanent(nil), false, ""},
		{"plain", cause, false, cause.Error()},
		{"marked", marked, true, cause.Error()},
		{"wrapped", fmt.Errorf("step x: %w", marked), true, "step x: " + cause.Error()},
		{"joined", errors.Join(errors.New("other"), marked), true, "other\n" + cause.Error()},
		{"joined unmarked", errors.Join(errors.New("other"), cause), false, "other\n" + cause.Error()},
		{"marked twice", stepdef.Permanent(marked), true, cause.Error()},
		{"marked wrapped again", stepdef.Permanent(fmt.Errorf("a: %w", marked)), true, "a: " + cause.Error()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := stepdef.IsPermanent(tt.err); got != tt.permanent {
				t.Errorf("IsPermanent = %v, want %v", got, tt.permanent)
			}
			if tt.err == nil {
				if tt.text != "" {
					t.Fatal("want an error")
				}
				return
			}
			if tt.err.Error() != tt.text {
				t.Errorf("text = %q, want %q", tt.err.Error(), tt.text)
			}
			if !errors.Is(tt.err, cause) {
				t.Errorf("errors.Is(%v, cause) = false", tt.err)
			}
		})
	}
	if stepdef.Permanent(marked) != marked {
		t.Error("marking twice nested the mark")
	}
	if errors.Unwrap(marked) != cause {
		t.Errorf("Unwrap = %v, want the cause", errors.Unwrap(marked))
	}
}

// TestPermitRefusalIsPermanent: a guard's refusal is permanent and still a
// *CapabilityError with the guard's text; without a guard nothing is refused.
func TestPermitRefusalIsPermanent(t *testing.T) {
	ctx := stepdef.WithCapabilityGuard(context.Background(), denyAll{})
	err := stepdef.Permit(ctx, stepdef.NetConnect, "evil.example:443")
	var ce *stepdef.CapabilityError
	if !errors.As(err, &ce) || !stepdef.IsPermanent(err) {
		t.Fatalf("err = %v, want a permanent *CapabilityError", err)
	}
	if err.Error() != "net.connect evil.example:443 is not permitted by the policy" {
		t.Errorf("text = %q", err)
	}
	if err := stepdef.Permit(context.Background(), stepdef.NetConnect, "evil.example:443"); err != nil {
		t.Errorf("without a guard: %v", err)
	}
}
