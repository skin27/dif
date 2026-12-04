package impl

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"

	"dif/message"
	stepdef "dif/steps/definition"
)

// pgpEncryptAction encrypts the message body using OpenPGP public-key
// encryption (github.com/ProtonMail/go-crypto/openpgp). The public key is
// loaded from keyFileName: inline armored PGP text (resolved from ref:<name>
// in dil.core.resources) or a local file path (armored or binary OpenPGP).
type pgpEncryptAction struct {
	recipients []*openpgp.Entity
	armored    bool
}

func newEncryptAction(_ string, p stepdef.Params) (stepdef.Processor, error) {
	keySrc := strings.TrimSpace(p["keyFileName"].(string))
	if keySrc == "" {
		return nil, fmt.Errorf("option keyFileName: must not be empty")
	}

	var keyBytes []byte
	if strings.Contains(keySrc, "-----BEGIN PGP") {
		keyBytes = []byte(keySrc)
	} else {
		data, err := os.ReadFile(keySrc)
		if err != nil {
			return nil, fmt.Errorf("option keyFileName: %w", err)
		}
		keyBytes = data
	}

	keyring, err := parsePGPPublicKeyRing(keyBytes)
	if err != nil {
		return nil, fmt.Errorf("option keyFileName: %w", err)
	}
	if len(keyring) == 0 {
		return nil, fmt.Errorf("option keyFileName: no PGP public keys found")
	}

	uid := strings.TrimSpace(p["keyUserid"].(string))
	recipients := selectPGPRecipients(keyring, uid)
	if len(recipients) == 0 {
		return nil, fmt.Errorf("option keyUserid: no PGP public key matching %q", uid)
	}

	return pgpEncryptAction{
		recipients: recipients,
		armored:    p["armored"].(bool),
	}, nil
}

func parsePGPPublicKeyRing(data []byte) (openpgp.EntityList, error) {
	if bytes.Contains(data, []byte("-----BEGIN PGP")) {
		el, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("invalid armored PGP public key: %w", err)
		}
		return el, nil
	}
	el, err := openpgp.ReadKeyRing(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("invalid PGP public key: %w", err)
	}
	return el, nil
}

func selectPGPRecipients(keyring openpgp.EntityList, uid string) []*openpgp.Entity {
	if uid == "" {
		return keyring
	}
	needle := strings.ToLower(uid)
	var matched []*openpgp.Entity
	for _, e := range keyring {
		for idKey, ident := range e.Identities {
			if strings.Contains(strings.ToLower(idKey), needle) {
				matched = append(matched, e)
				break
			}
			if ident != nil && ident.UserId != nil {
				if strings.EqualFold(ident.UserId.Email, uid) ||
					strings.Contains(strings.ToLower(ident.UserId.Name), needle) ||
					strings.Contains(strings.ToLower(ident.UserId.Id), needle) {
					matched = append(matched, e)
					break
				}
			}
		}
	}
	return matched
}

func (a pgpEncryptAction) Process(_ context.Context, m message.Message) (message.Message, error) {
	plain := bytesOf(m[message.Body])
	var buf bytes.Buffer

	if a.armored {
		aw, err := armor.Encode(&buf, "PGP MESSAGE", nil)
		if err != nil {
			return nil, fmt.Errorf("encrypt: %w", err)
		}
		pt, err := openpgp.Encrypt(aw, a.recipients, nil, nil, nil)
		if err != nil {
			return nil, fmt.Errorf("encrypt: %w", err)
		}
		if _, err := pt.Write(plain); err != nil {
			return nil, fmt.Errorf("encrypt: %w", err)
		}
		if err := pt.Close(); err != nil {
			return nil, fmt.Errorf("encrypt: %w", err)
		}
		if err := aw.Close(); err != nil {
			return nil, fmt.Errorf("encrypt: %w", err)
		}
		m[message.Body] = buf.String()
		m[message.ContentType] = "text/plain"
		return m, nil
	}

	pt, err := openpgp.Encrypt(&buf, a.recipients, nil, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("encrypt: %w", err)
	}
	if _, err := pt.Write(plain); err != nil {
		return nil, fmt.Errorf("encrypt: %w", err)
	}
	if err := pt.Close(); err != nil {
		return nil, fmt.Errorf("encrypt: %w", err)
	}
	m[message.Body] = buf.Bytes()
	m[message.ContentType] = "application/pgp-encrypted"
	return m, nil
}
