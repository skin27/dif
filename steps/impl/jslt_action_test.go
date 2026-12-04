package impl

import (
	"strings"
	"testing"

	"dif/message"
	stepdef "dif/steps/definition"
)

func TestJSLTFixtureAndResource(t *testing.T) {
	// Exact stylesheet and input from CB_Jslt.json
	sheet := `{
  "gebruiker_id" : .id,
  "volledige_naam" : .personal_info.first_name + " " + .personal_info.last_name,
  "is_volwassen" : if (.personal_info.age >= 18) true else false,
  "rechten" : [for (.roles) .]
}`
	input := `{
  "id": "USR-9823",
  "personal_info": {
    "first_name": "Alex",
    "last_name": "De Vries",
    "age": 19
  },
  "roles": ["user", "moderator"],
  "active": true
}`
	want := `{
  "gebruiker_id": "USR-9823",
  "volledige_naam": "Alex De Vries",
  "is_volwassen": true,
  "rechten": ["user", "moderator"]
}`

	for name, opts := range map[string]map[string]any{
		"stylesheet only": {"stylesheet": sheet},
		"resource only":   {"resource": sheet},
		"both set":        {"resource": sheet, "stylesheet": sheet},
	} {
		t.Run(name, func(t *testing.T) {
			m := process(t, "jslt", opts, message.New(input))
			if m[message.ContentType] != "application/json" {
				t.Errorf("Content-Type = %v, want application/json", m[message.ContentType])
			}
			assertJSONEqual(t, m[message.Body].(string), want)
		})
	}
}

func TestJSLTFeatures(t *testing.T) {
	t.Run("let spread comprehensions operators and builtins", func(t *testing.T) {
		sheet := `
let prefix = uppercase(trim(.prefix))
{
  "title": $prefix + ":" + lowercase(.name),
  "count": size(.nums),
  "total": sum(.nums),
  "minVal": min(.nums),
  "maxVal": max(.nums),
  "big": [for (.nums) . * 2 if (. > 2)],
  "joined": join(.tags, ","),
  "parts": split("a-b-c", "-"),
  "hasMod": contains("mod", .tags),
  "starts": starts-with(.name, "Al"),
  "ends": ends-with(.name, "ce"),
  "rep": replace(.name, "li", "LI"),
  "rounded": round(3.6),
  "floored": floor(3.9),
  "ceiled": ceiling(3.1),
  "flat": flatten([[1, 2], [3]]),
  "isStr": is-string(.name),
  "isNum": is-number(.nums[0]),
  "isArr": is-array(.nums),
  "isObj": is-object(.),
  "isBool": is-boolean(.flag),
  "fb": fallback(.missing, "default"),
  "cond": (.flag and not false) or (1 == 2),
  "keys": keys(.meta),
  * - [secret, prefix] : .
}`
		input := `{
  "prefix": "  hi ",
  "name": "Alice",
  "nums": [1, 3, 5],
  "tags": ["user", "mod"],
  "flag": true,
  "secret": "drop-me",
  "extra": 99,
  "meta": {"b": 1, "a": 2}
}`
		want := `{
  "title": "HI:alice",
  "count": 3,
  "total": 9,
  "minVal": 1,
  "maxVal": 5,
  "big": [6, 10],
  "joined": "user,mod",
  "parts": ["a", "b", "c"],
  "hasMod": true,
  "starts": true,
  "ends": true,
  "rep": "ALIce",
  "rounded": 4,
  "floored": 3,
  "ceiled": 4,
  "flat": [1, 2, 3],
  "isStr": true,
  "isNum": true,
  "isArr": true,
  "isObj": true,
  "isBool": true,
  "fb": "default",
  "cond": true,
  "keys": ["a", "b"],
  "name": "Alice",
  "nums": [1, 3, 5],
  "tags": ["user", "mod"],
  "flag": true,
  "extra": 99,
  "meta": {"b": 1, "a": 2}
}`
		m := process(t, "jslt", map[string]any{"stylesheet": sheet}, message.New(input))
		assertJSONEqual(t, m[message.Body].(string), want)
	})
}

func TestJSLTErrors(t *testing.T) {
	wantInvalid(t, stepdef.Action, "jslt", nil, "set one of the options resource")
	wantInvalid(t, stepdef.Action, "jslt", map[string]any{"stylesheet": "{bad"}, "invalid JSLT stylesheet")

	p := mustProcessor(t, stepdef.Action, "jslt", map[string]any{"stylesheet": ".a"}).((stepdef.ActionProcessor))
	if _, err := p.Process(t.Context(), message.New("not json")); err == nil || !strings.Contains(err.Error(), "body is not JSON") {
		t.Errorf("non-JSON body: err = %v", err)
	}

	pDiv := mustProcessor(t, stepdef.Action, "jslt", map[string]any{"stylesheet": "1 / 0"}).(stepdef.ActionProcessor)
	if _, err := pDiv.Process(t.Context(), message.New("{}")); err == nil || !strings.Contains(err.Error(), "division by zero") {
		t.Errorf("div by zero: err = %v", err)
	}
}
