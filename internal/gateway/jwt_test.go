package gateway

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSignVerifyRoundTrip(t *testing.T) {
	key := []byte(strings.Repeat("k", 32))
	now := time.Unix(1_800_000_000, 0)
	for _, alg := range []string{"HS256", "HS512"} {
		token, err := Sign(alg, key, map[string]any{"sub": "admin", "exp": now.Add(time.Hour).Unix(), "nbf": now.Unix()})
		if err != nil {
			t.Fatal(err)
		}
		claims, err := Verify(token, key, now)
		if err != nil || claims.String("sub") != "admin" {
			t.Fatalf("%s: %v %v", alg, claims, err)
		}
		header, _ := base64.RawURLEncoding.DecodeString(strings.Split(token, ".")[0])
		if string(header) != `{"alg":"`+alg+`","typ":"JWT"}` {
			t.Errorf("%s header: %s", alg, header)
		}
	}
	if _, err := Sign("none", key, nil); err == nil {
		t.Error("signed with none")
	}
	if _, err := Sign("HS256", nil, nil); err == nil {
		t.Error("signed with an empty key")
	}
}

func TestVerifyRefuses(t *testing.T) {
	key := []byte(strings.Repeat("k", 32))
	now := time.Unix(1_800_000_000, 0)
	enc := base64.RawURLEncoding.EncodeToString
	sign := func(alg string, claims map[string]any) string {
		token, err := Sign(alg, key, claims)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	valid := map[string]any{"sub": "admin", "exp": now.Add(time.Hour).Unix()}
	good512, good256 := sign("HS512", valid), sign("HS256", valid)
	seg := func(token string, i int) string { return strings.Split(token, ".")[i] }
	other := sign("HS512", map[string]any{"sub": "root", "exp": now.Add(time.Hour).Unix()})
	flip := func(s string) string {
		b := []byte(s)
		if b[0] == 'A' {
			b[0] = 'B'
		} else {
			b[0] = 'A'
		}
		return string(b)
	}
	cases := []struct {
		name  string
		token string
		key   []byte
		want  error
	}{
		{"tampered payload", seg(good512, 0) + "." + seg(other, 1) + "." + seg(good512, 2), key, ErrSignature},
		{"tampered signature", seg(good512, 0) + "." + seg(good512, 1) + "." + flip(seg(good512, 2)), key, ErrSignature},
		{"alg none", enc([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + seg(good512, 1) + ".", key, ErrMalformed},
		{"alg None", enc([]byte(`{"alg":"None"}`)) + "." + seg(good512, 1) + ".", key, ErrMalformed},
		{"alg NONE", enc([]byte(`{"alg":"NONE"}`)) + "." + seg(good512, 1) + ".", key, ErrMalformed},
		{"alg lower case", enc([]byte(`{"alg":"hs512"}`)) + "." + seg(good512, 1) + "." + seg(good512, 2), key, ErrMalformed},
		{"no alg", enc([]byte(`{"typ":"JWT"}`)) + "." + seg(good512, 1) + "." + seg(good512, 2), key, ErrMalformed},
		{"alg not a string", enc([]byte(`{"alg":512}`)) + "." + seg(good512, 1) + "." + seg(good512, 2), key, ErrMalformed},
		{"HS256 header on HS512 signature", seg(good256, 0) + "." + seg(good512, 1) + "." + seg(good512, 2), key, ErrSignature},
		{"HS512 header on HS256 signature", seg(good512, 0) + "." + seg(good256, 1) + "." + seg(good256, 2), key, ErrSignature},
		{"expired", sign("HS512", map[string]any{"exp": now.Unix()}), key, ErrExpired},
		{"expired long ago", sign("HS256", map[string]any{"exp": now.Add(-time.Hour).Unix()}), key, ErrExpired},
		{"not yet valid", sign("HS512", map[string]any{"exp": now.Add(time.Hour).Unix(), "nbf": now.Add(time.Second).Unix()}), key, ErrExpired},
		{"missing exp", sign("HS512", map[string]any{"sub": "admin"}), key, ErrMalformed},
		{"exp not a number", sign("HS512", map[string]any{"exp": "tomorrow"}), key, ErrMalformed},
		{"nbf not a number", sign("HS512", map[string]any{"exp": now.Add(time.Hour).Unix(), "nbf": "now"}), key, ErrMalformed},
		{"payload not JSON", sign2(key, "HS512", enc([]byte(`{"alg":"HS512"}`)), enc([]byte("not json"))), key, ErrMalformed},
		{"payload an array", sign2(key, "HS512", enc([]byte(`{"alg":"HS512"}`)), enc([]byte(`[1]`))), key, ErrMalformed},
		{"payload trailing data", sign2(key, "HS512", enc([]byte(`{"alg":"HS512"}`)), enc([]byte(`{"exp":9999999999}}`))), key, ErrMalformed},
		{"header not JSON", "bm90IGpzb24." + seg(good512, 1) + "." + seg(good512, 2), key, ErrMalformed},
		{"header not base64", "!!!." + seg(good512, 1) + "." + seg(good512, 2), key, ErrMalformed},
		{"signature not base64", seg(good512, 0) + "." + seg(good512, 1) + ".!!!", key, ErrMalformed},
		{"extra segment", good512 + ".x", key, ErrMalformed},
		{"two segments", seg(good512, 0) + "." + seg(good512, 1), key, ErrMalformed},
		{"empty", "", key, ErrMalformed},
		{"garbage", "garbage", key, ErrMalformed},
		{"wrong key", good512, []byte(strings.Repeat("x", 32)), ErrSignature},
		{"empty key", good512, nil, ErrMalformed},
		{"too long", seg(good512, 0) + "." + strings.Repeat("A", MaxTokenBytes) + "." + seg(good512, 2), key, ErrMalformed},
	}
	for _, c := range cases {
		claims, err := Verify(c.token, c.key, now)
		if !errors.Is(err, c.want) || claims != nil {
			t.Errorf("%s: %v, %v; want %v", c.name, claims, err, c.want)
		}
	}
}

// sign2 signs header.payload as given, for payloads Sign cannot make.
func sign2(key []byte, alg, header, payload string) string {
	signed := header + "." + payload
	return signed + "." + base64.RawURLEncoding.EncodeToString(mac(hasher(alg), key, signed))
}
