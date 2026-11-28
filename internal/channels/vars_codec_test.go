package channels

import (
	"testing"

	"dif/message"
)

type nonDurableType struct{ secret string }

func TestCodecOmitsFlowVars(t *testing.T) {
	m := message.New("payload")
	m["X-Header"] = "keep"
	m.SetVar("customerId", "C042")
	// Even a non-durable value in metadata.vars must be ignored because vars never cross channels.
	m.SetVar("ephemeral", nonDurableType{secret: "local-only"})

	encoded, err := encodeMessage(m)
	if err != nil {
		t.Fatalf("encodeMessage failed with metadata.vars: %v", err)
	}
	decoded, err := decodeMessage(encoded)
	if err != nil {
		t.Fatalf("decodeMessage: %v", err)
	}
	if decoded[message.Body] != "payload" || decoded["X-Header"] != "keep" {
		t.Fatalf("decoded message lost body or header: %v", decoded)
	}
	if _, exists := decoded[message.Vars]; exists {
		t.Fatalf("metadata.vars leaked across durable channel codec: %v", decoded[message.Vars])
	}
	if len(decoded.VarsCopy()) != 0 {
		t.Fatalf("decoded.VarsCopy() = %v, want empty", decoded.VarsCopy())
	}
}
