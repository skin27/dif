package impl

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"

	"dif/message"
	stepdef "dif/steps/definition"
)

func generateTestPGPEntity(t *testing.T, name, email string) (*openpgp.Entity, string) {
	t.Helper()
	cfg := &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA}
	entity, err := openpgp.NewEntity(name, "", email, cfg)
	if err != nil {
		t.Fatal(err)
	}
	var pub bytes.Buffer
	aw, err := armor.Encode(&pub, openpgp.PublicKeyType, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := entity.Serialize(aw); err != nil {
		t.Fatal(err)
	}
	if err := aw.Close(); err != nil {
		t.Fatal(err)
	}
	return entity, pub.String()
}

func decryptPGPMessage(t *testing.T, entity *openpgp.Entity, data []byte, armored bool) string {
	t.Helper()
	var r io.Reader = bytes.NewReader(data)
	if armored {
		blk, err := armor.Decode(r)
		if err != nil {
			t.Fatalf("armor decode: %v", err)
		}
		if blk.Type != "PGP MESSAGE" {
			t.Fatalf("armor type = %q, want PGP MESSAGE", blk.Type)
		}
		r = blk.Body
	}
	md, err := openpgp.ReadMessage(r, openpgp.EntityList{entity}, nil, nil)
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	plain, err := io.ReadAll(md.UnverifiedBody)
	if err != nil {
		t.Fatalf("read decrypted body: %v", err)
	}
	return string(plain)
}

func TestPGPEncryptRoundTrip(t *testing.T) {
	entity, armoredPub := generateTestPGPEntity(t, "Jan de Vries", "jan.devries@voorbeeld.nl")
	secret := "Confidential payload 12345 — €uro"

	t.Run("binary", func(t *testing.T) {
		m := process(t, "encrypt", map[string]any{
			"keyFileName": armoredPub,
			"keyUserid":   "jan.devries@voorbeeld.nl",
			"armored":     false,
		}, message.New(secret))
		if m[message.ContentType] != "application/pgp-encrypted" {
			t.Errorf("Content-Type = %v, want application/pgp-encrypted", m[message.ContentType])
		}
		cipher, ok := m[message.Body].([]byte)
		if !ok || len(cipher) == 0 {
			t.Fatalf("expected non-empty []byte body, got %T", m[message.Body])
		}
		if got := decryptPGPMessage(t, entity, cipher, false); got != secret {
			t.Errorf("decrypted = %q, want %q", got, secret)
		}
	})

	t.Run("armored", func(t *testing.T) {
		m := process(t, "encrypt", map[string]any{
			"keyFileName": armoredPub,
			"keyUserid":   "Jan de Vries",
			"armored":     true,
		}, message.New(secret))
		if m[message.ContentType] != "text/plain" {
			t.Errorf("Content-Type = %v, want text/plain", m[message.ContentType])
		}
		armoredMsg, ok := m[message.Body].(string)
		if !ok || !strings.Contains(armoredMsg, "-----BEGIN PGP MESSAGE-----") {
			t.Fatalf("expected armored PGP message string, got %T %q", m[message.Body], armoredMsg)
		}
		if got := decryptPGPMessage(t, entity, []byte(armoredMsg), true); got != secret {
			t.Errorf("decrypted = %q, want %q", got, secret)
		}
	})

	t.Run("from file armored and binary", func(t *testing.T) {
		dir := t.TempDir()
		armFile := filepath.Join(dir, "pub.asc")
		if err := os.WriteFile(armFile, []byte(armoredPub), 0600); err != nil {
			t.Fatal(err)
		}
		m := process(t, "encrypt", map[string]any{"keyFileName": armFile}, message.New(secret))
		if got := decryptPGPMessage(t, entity, m[message.Body].([]byte), false); got != secret {
			t.Errorf("from armored file: decrypted = %q, want %q", got, secret)
		}

		var binBuf bytes.Buffer
		if err := entity.Serialize(&binBuf); err != nil {
			t.Fatal(err)
		}
		binFile := filepath.Join(dir, "pub.gpg")
		if err := os.WriteFile(binFile, binBuf.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		m2 := process(t, "encrypt", map[string]any{"keyFileName": binFile, "armored": true}, message.New(secret))
		if got := decryptPGPMessage(t, entity, []byte(m2[message.Body].(string)), true); got != secret {
			t.Errorf("from binary file: decrypted = %q, want %q", got, secret)
		}
	})
}

// TestPGPEncryptFixtureKey verifies encrypting with the exact Ed25519+X25519
// public key used in CB_PgpEncrypt.json.
func TestPGPEncryptFixtureKey(t *testing.T) {
	const fixtureKey = "-----BEGIN PGP PUBLIC KEY BLOCK-----\n\nmDMEawmCkhYJKwYBBAHaRw8BAQdA/8Y3tyMwYZ2AHoheKgNBlmhLEsLXApZjJu7o\nK/hVgKO0J0phbiBkZSBWcmllcyA8amFuLmRldnJpZXNAdm9vcmJlZWxkLm5sPoi1\nBBMWCgBdFiEE6TQpygSv3F3jUr37M9pfjH1K/7wFAmsJgpIbFIAAAAAABAAObWFu\ndTIsMi41KzEuMTIsMCwzAhsDBQkDwmcABQsJCAcCAiICBhUKCQgLAgQWAgMBAh4H\nAheAAAoJEDPaX4x9Sv+8TVwA/21n8plNKQhE6CVCAAQEyW1Y2F0LjzinNJRDTdJx\nqkrTAQC2jrWZqd3PHRO/CwmzEdMyiQ1PpnW8UVY/iDSYgr6QArg4BGsJgpISCisG\nAQQBl1UBBQEBB0DRnhB2EV3IpiY7vAmr05KX1TkulapZOpWGqsy5vgV7eAMBCAeI\nlAQYFgoAPBYhBOk0KcoEr9xd41K9+zPaX4x9Sv+8BQJrCYKSGxSAAAAAAAQADm1h\nbnUyLDIuNSsxLjEyLDAsMwIbDAAKCRAz2l+MfUr/vPdqAQCWrZWzdwt9PhNHEe9J\nvtH9bp9ayjvl+EwtX3ykdU+XxgD+ISOED4Ow6RP1TQqN5BeyQjJ3e7dzKhYGwMyA\nWAfx0gA=\n=C3nU\n-----END PGP PUBLIC KEY BLOCK-----\n"

	m := process(t, "encrypt", map[string]any{
		"keyFileName": fixtureKey,
		"keyUserid":   "jan.devries@voorbeeld.nl",
		"armored":     false,
	}, message.New("hello pgp"))
	if m[message.ContentType] != "application/pgp-encrypted" {
		t.Errorf("Content-Type = %v", m[message.ContentType])
	}
	if b, ok := m[message.Body].([]byte); !ok || len(b) < 20 {
		t.Errorf("unexpected cipher body: %T len=%d", m[message.Body], len(b))
	}
}

func TestPGPEncryptErrorsAndCapabilities(t *testing.T) {
	_, armoredPub := generateTestPGPEntity(t, "Alice", "alice@example.com")

	wantInvalid(t, stepdef.Action, "encrypt", nil, "missing required option keyFileName")
	wantInvalid(t, stepdef.Action, "encrypt", map[string]any{"keyFileName": ""}, "must not be empty")
	wantInvalid(t, stepdef.Action, "encrypt", map[string]any{"keyFileName": "-----BEGIN PGP PUBLIC KEY BLOCK-----\nbad\n-----END PGP PUBLIC KEY BLOCK-----"}, "invalid armored PGP public key")
	wantInvalid(t, stepdef.Action, "encrypt", map[string]any{"keyFileName": armoredPub, "keyUserid": "bob@example.com"}, `no PGP public key matching "bob@example.com"`)
	wantInvalid(t, stepdef.Action, "encrypt", map[string]any{"keyFileName": filepath.Join(t.TempDir(), "missing.asc")}, "option keyFileName")

	if caps := encryptCapabilities(stepdef.Params{"keyFileName": armoredPub}); len(caps) != 0 {
		t.Errorf("inline key caps = %v, want empty", caps)
	}
	if caps := encryptCapabilities(stepdef.Params{"keyFileName": "/etc/keys/pub.asc"}); len(caps) != 1 || caps[0].Kind != stepdef.FSRead {
		t.Errorf("file key caps = %v, want FSRead", caps)
	}
}
