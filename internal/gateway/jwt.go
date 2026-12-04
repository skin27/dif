// Package gateway holds the parts of the management API of gateway mode that
// know nothing of flows: HMAC-signed tokens (compact JWS), the users file of
// the database login and the answer envelope of the Assimbly gateway. Like
// internal/stomp it depends on neither the engine, the service nor DIL.
package gateway

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"math"
	"strings"
	"time"
)

// MaxTokenBytes is the longest token Verify decodes.
const MaxTokenBytes = 4 << 10

// The errors of Verify. A handler tells a client none of them apart.
var (
	ErrMalformed = errors.New("malformed token")
	ErrSignature = errors.New("token signature does not match")
	ErrExpired   = errors.New("token expired or not yet valid")
)

// Claims are the claims of a verified token. Numbers are json.Numbers.
type Claims map[string]any

// String returns the claim name when it is a string, else "".
func (c Claims) String(name string) string {
	s, _ := c[name].(string)
	return s
}

var encoding = base64.RawURLEncoding

// hasher returns the hash of an algorithm Sign and Verify support, else nil.
func hasher(alg string) func() hash.Hash {
	switch alg {
	case "HS256":
		return sha256.New
	case "HS512":
		return sha512.New
	}
	return nil
}

func mac(h func() hash.Hash, key []byte, signed string) []byte {
	m := hmac.New(h, key)
	m.Write([]byte(signed))
	return m.Sum(nil)
}

// Sign returns a compact JWS of claims signed with key by alg, HS256 or HS512.
func Sign(alg string, key []byte, claims map[string]any) (string, error) {
	h := hasher(alg)
	if h == nil {
		return "", errors.New("unsupported algorithm: use HS256 or HS512")
	}
	if len(key) == 0 {
		return "", errors.New("empty signing key")
	}
	header, err := json.Marshal(map[string]string{"alg": alg, "typ": "JWT"})
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signed := encoding.EncodeToString(header) + "." + encoding.EncodeToString(payload)
	return signed + "." + encoding.EncodeToString(mac(h, key, signed)), nil
}

// Verify checks a token Sign made with key and returns its claims. The
// header must name HS256 or HS512, which is checked before any signature
// work; the signature must be that algorithm's; exp must be a number in the
// future, and nbf, if there, a number not in the future.
func Verify(token string, key []byte, now time.Time) (Claims, error) {
	if len(token) > MaxTokenBytes || len(key) == 0 || strings.Count(token, ".") != 2 {
		return nil, ErrMalformed
	}
	parts := strings.Split(token, ".")
	var header struct {
		Alg string `json:"alg"`
	}
	if err := decodeSegment(parts[0], &header); err != nil {
		return nil, ErrMalformed
	}
	h := hasher(header.Alg)
	if h == nil {
		return nil, ErrMalformed
	}
	signature, err := encoding.DecodeString(parts[2])
	if err != nil {
		return nil, ErrMalformed
	}
	if !hmac.Equal(signature, mac(h, key, parts[0]+"."+parts[1])) {
		return nil, ErrSignature
	}
	var claims Claims
	if err := decodeSegment(parts[1], &claims); err != nil || claims == nil {
		return nil, ErrMalformed
	}
	exp, ok := numeric(claims["exp"])
	if !ok {
		return nil, ErrMalformed
	}
	seconds := float64(now.UnixNano()) / 1e9
	if seconds >= exp {
		return nil, ErrExpired
	}
	if v, present := claims["nbf"]; present {
		nbf, ok := numeric(v)
		if !ok {
			return nil, ErrMalformed
		}
		if nbf > seconds {
			return nil, ErrExpired
		}
	}
	return claims, nil
}

// decodeSegment decodes a base64url JSON object into dst.
func decodeSegment(segment string, dst any) error {
	data, err := encoding.DecodeString(segment)
	if err != nil {
		return err
	}
	if trimmed := bytes.TrimSpace(data); len(trimmed) == 0 || trimmed[0] != '{' {
		return ErrMalformed
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if err := d.Decode(dst); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return ErrMalformed
	}
	return nil
}

func numeric(v any) (float64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := n.Float64()
	return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
}
