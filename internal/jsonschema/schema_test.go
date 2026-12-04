package jsonschema

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestFormatValidation(t *testing.T) {
	tests := []struct {
		format  string
		valid   []string
		invalid []string
	}{
		{
			format:  "date-time",
			valid:   []string{"2026-07-17T10:15:30Z", "2026-07-17T10:15:30.123456Z", "2026-07-17T10:15:30+02:00", "2026-07-17t10:15:30z"},
			invalid: []string{"", "2026-07-17", "2026-07-17 10:15:30Z", "2026-13-01T00:00:00Z", "2026-07-17T10:15:30"},
		},
		{
			format:  "date",
			valid:   []string{"2026-07-17", "2024-02-29"},
			invalid: []string{"", "2026-7-17", "2026-02-29", "2026-07-17T10:15:30Z", "not-a-date"},
		},
		{
			format:  "time",
			valid:   []string{"10:15:30Z", "10:15:30.123Z", "10:15:30+02:00", "23:59:59-05:30", "10:15:30z"},
			invalid: []string{"", "10:15:30", "25:00:00Z", "10:15Z", "2026-07-17T10:15:30Z"},
		},
		{
			format:  "email",
			valid:   []string{"support@coffeetech.example", "a.b+c@example.com", "user@localhost"},
			invalid: []string{"", "no-at-sign", "@example.com", "user@", "Bob <bob@example.com>", "<bob@example.com>", "a b@example.com", "a@b@c.com"},
		},
		{
			format:  "uri",
			valid:   []string{"https://example.com/a?b=1#c", "http://localhost:8080", "urn:isbn:0451450523", "mailto:user@example.com"},
			invalid: []string{"", "example.com/path", "/relative/path", "https://example.com/has space"},
		},
		{
			format:  "uuid",
			valid:   []string{"550e8400-e29b-41d4-a716-446655440000", "550E8400-E29B-41D4-A716-446655440000"},
			invalid: []string{"", "550e8400e29b41d4a716446655440000", "550e8400-e29b-41d4-a716-44665544000g", "550e8400-e29b-41d4-a716-44665544000"},
		},
		{
			format:  "ipv4",
			valid:   []string{"127.0.0.1", "0.0.0.0", "255.255.255.255"},
			invalid: []string{"", "256.0.0.1", "1.2.3", "::1", "01.02.03.04", "127.0.0.1:80"},
		},
		{
			format:  "ipv6",
			valid:   []string{"::1", "2001:db8::1", "fe80::1"},
			invalid: []string{"", "127.0.0.1", "2001:db8:::1", "fe80::1%eth0", "not-an-ip"},
		},
		{
			format:  "hostname",
			valid:   []string{"localhost", "example.com", "sub-1.example.co.uk", "a"},
			invalid: []string{"", "-bad.example.com", "bad-.example.com", "bad..example.com", ".example.com", "example.com.", "bad_host.com", "has space"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.format, func(t *testing.T) {
			s, err := Compile([]byte(`{"format": "` + tt.format + `"}`))
			if err != nil {
				t.Fatalf("Compile(%s): %v", tt.format, err)
			}
			for _, v := range tt.valid {
				var problems []string
				s.Validate(v, "", &problems)
				if len(problems) != 0 {
					t.Errorf("%s valid %q: got problems %v", tt.format, v, problems)
				}
			}
			for _, v := range tt.invalid {
				var problems []string
				s.Validate(v, "/field", &problems)
				if len(problems) != 1 || !strings.Contains(problems[0], "/field:") || !strings.Contains(problems[0], "is not a valid "+tt.format) {
					t.Errorf("%s invalid %q: got problems %v", tt.format, v, problems)
				}
			}
			// Non-string values pass format per JSON Schema spec.
			for _, raw := range []string{"42", "true", "null", "[]", "{}"} {
				var v any
				_ = json.Unmarshal([]byte(raw), &v)
				var problems []string
				s.Validate(v, "", &problems)
				if len(problems) != 0 {
					t.Errorf("%s non-string %s: got problems %v", tt.format, raw, problems)
				}
			}
		})
	}
}

func TestFormatCompileErrors(t *testing.T) {
	for _, tc := range []struct {
		schema string
		want   string
	}{
		{`{"format": 123}`, "format must be a string"},
		{`{"format": true}`, "format must be a string"},
		{`{"format": "unknown-fmt"}`, `format "unknown-fmt" is not one of`},
	} {
		if _, err := Compile([]byte(tc.schema)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Compile(%s): err = %v, want containing %q", tc.schema, err, tc.want)
		}
	}
}
