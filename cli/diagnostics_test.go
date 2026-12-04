package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"dif/api"
)

// checkFlow writes a DIL flow of a timer source, the step second and a log
// sink, and returns its path.
func checkFlow(t *testing.T, name string, second map[string]any) string {
	t.Helper()
	link := func(id, bound string) map[string]any { return map[string]any{"id": id, "bound": bound} }
	second["id"], second["type"] = "second", "action"
	second["links"] = map[string]any{"link": []any{link("in-second", "in"), link("second-log", "out")}}
	steps := []any{
		map[string]any{"id": "in", "type": "source", "uri": "timer:t", "links": map[string]any{"link": link("in-first", "out")}},
		map[string]any{"id": "first", "type": "action", "uri": "jsontoxml", "links": map[string]any{"link": []any{link("in-first", "in"), link("in-second", "out")}}},
		second,
		map[string]any{"id": "log", "type": "sink", "uri": "log", "links": map[string]any{"link": link("second-log", "in")}},
	}
	doc := map[string]any{"dil": map[string]any{"integrations": map[string]any{"integration": map[string]any{"flows": map[string]any{"flow": map[string]any{
		"id": name, "name": name, "type": "esb", "steps": map[string]any{"step": steps},
	}}}}}}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), name+".json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestValidateReportsDiagnostics(t *testing.T) {
	// A JSON validator after jsontoxml fails every message: an error.
	failing := checkFlow(t, "failing", map[string]any{"uri": "validate", "options": map[string]any{"schema": `{"type": "object"}`}})
	// A header nothing sets: a warning.
	warning := checkFlow(t, "warning", map[string]any{"uri": "setbody", "options": map[string]any{"language": "simple", "expression": "${header.orderId}"}})
	clean := checkFlow(t, "clean", map[string]any{"uri": "xmltojson"})

	for _, tc := range []struct {
		args []string
		code int
		want []string
	}{
		{[]string{"validate", failing}, 1, []string{failing + ": invalid: the static checks found 1 error", "error body-mismatch: flow failing, step second: validate needs a JSON body, but the body is XML here (from step first)"}},
		{[]string{"validate", warning}, 0, []string{warning + ": valid (structure and option schemas); the static checks found 1 warning", `warning header-not-set: flow warning, step second: setbody reads header "orderId", which no step before it sets`}},
		{[]string{"validate", "--strict", warning}, 1, []string{warning + ": invalid: the static checks found 1 warning"}},
		{[]string{"validate", warning, "--strict=false"}, 0, []string{"valid"}},
		{[]string{"validate", "--strict", clean}, 0, []string{clean + ": valid (structure and option schemas)\n"}},
		{[]string{"validate", failing, "--output=json"}, 1, []string{`"valid": false`, `"code": "body-mismatch"`, `"severity": "error"`, `"error": "the static checks found 1 error"`}},
		{[]string{"validate", clean, "--output=json"}, 0, []string{`"valid": true`}},
	} {
		// The shell's validate and dif validate behave alike.
		for _, run := range []struct {
			name string
			run  func([]string, *bytes.Buffer, *bytes.Buffer) int
		}{
			{"shell", func(args []string, out, diagnostic *bytes.Buffer) int { return runUtility(args, out, diagnostic) }},
			{"executable", func(args []string, out, diagnostic *bytes.Buffer) int { return Run(args, nil, out, diagnostic) }},
		} {
			t.Run(run.name+" "+strings.Join(tc.args[1:], " "), func(t *testing.T) {
				var out, diagnostic bytes.Buffer
				code := run.run(tc.args, &out, &diagnostic)
				if code != tc.code {
					t.Fatalf("code %d, want %d: %s %s", code, tc.code, out.String(), diagnostic.String())
				}
				for _, want := range tc.want {
					if !strings.Contains(out.String(), want) {
						t.Errorf("missing %q in:\n%s", want, out.String())
					}
				}
				if (code != 0) != strings.Contains(diagnostic.String(), "Error: the static checks found") {
					t.Errorf("stderr: %q", diagnostic.String())
				}
				if tc.args[len(tc.args)-1] == "--output=json" && !json.Valid(out.Bytes()) {
					t.Errorf("invalid JSON: %s", out.String())
				}
			})
		}
	}
}

// validators are dif validate and the shell's validate, which behave alike.
var validators = []struct {
	name string
	run  func([]string, *bytes.Buffer, *bytes.Buffer) int
}{
	{"shell", func(args []string, out, diagnostic *bytes.Buffer) int { return runUtility(args, out, diagnostic) }},
	{"executable", func(args []string, out, diagnostic *bytes.Buffer) int { return Run(args, nil, out, diagnostic) }},
}

func writeFile(t *testing.T, name, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestValidatePointsIntoDILText: an unknown option and an unknown step of a
// .dil file are both reported, each where it is, with its line of text
// (strings masked) and a suggestion.
func TestValidatePointsIntoDILText(t *testing.T) {
	path := writeFile(t, "orders.dil", `flow orders {
  rest(methd: "post", path: "/orders") as in
    -> htps:/charge(connection: "payments") as charge
    -> queue:orders
}
`)
	golden := path + `:2:8: error unknown-option: flow orders, step in: rest: unknown option methd
    2 |   rest(methd: "…", path: "…") as in
      |        ^^^^^
   hint: did you mean method?
` + path + `:3:8: error unknown-step: flow orders, step charge: no step named htps
    3 |     -> htps:/charge(connection: "…") as charge
      |        ^^^^
   hint: did you mean https?
` + path + `: invalid: 2 errors
`
	for _, v := range validators {
		t.Run(v.name, func(t *testing.T) {
			var out, diagnostic bytes.Buffer
			if code := v.run([]string{"validate", path}, &out, &diagnostic); code != 1 {
				t.Errorf("code %d, want 1", code)
			}
			if out.String() != golden {
				t.Errorf("stdout:\n%s\nwant:\n%s", out.String(), golden)
			}
			if diagnostic.String() != "Error: validation found 2 errors\n" {
				t.Errorf("stderr: %q", diagnostic.String())
			}
			shown := strings.ReplaceAll(out.String(), path, "") // on Linux the path itself ends in /orders.dil
			for _, secret := range []string{"post", "/orders", "payments"} {
				if strings.Contains(shown, secret) {
					t.Errorf("stdout shows %q", secret)
				}
			}

			out.Reset()
			diagnostic.Reset()
			if code := v.run([]string{"validate", path, "--output=json"}, &out, &diagnostic); code != 1 {
				t.Errorf("json: code %d", code)
			}
			var results []validationInfo
			if err := json.Unmarshal(out.Bytes(), &results); err != nil || len(results) != 1 {
				t.Fatalf("json: %v %s", err, out.String())
			}
			r := results[0]
			if r.Path != path || r.Valid || len(r.Diagnostics) != 2 {
				t.Fatalf("json: %+v", r)
			}
			want := []struct {
				code, step, option, hint string
				line, col, length        int
			}{
				{"unknown-option", "in", "methd", "did you mean method?", 2, 8, 5},
				{"unknown-step", "charge", "", "did you mean https?", 3, 8, 4},
			}
			for i, w := range want {
				d := r.Diagnostics[i]
				if d.Code != w.code || d.Step != w.step || d.Option != w.option || d.Hint != w.hint || d.File != path ||
					d.Line != w.line || d.Col != w.col || d.Length != w.length || d.Severity != "error" || d.Flow != "orders" {
					t.Errorf("json diagnostic %d: %+v", i, d)
				}
			}
			for _, field := range []string{`"file":`, `"line": 2`, `"col": 8`, `"length": 5`, `"option": "methd"`, `"hint": "did you mean method?"`} {
				if !strings.Contains(out.String(), field) {
					t.Errorf("json misses %s", field)
				}
			}
		})
	}
}

// TestValidateLocatesStaticChecks: the diagnostics of the static checks of a
// .dil flow have its file, line and column; an option's diagnostic points at
// the option.
func TestValidateLocatesStaticChecks(t *testing.T) {
	path := writeFile(t, "failing.dil", "flow failing {\n"+
		"  timer:t\n"+
		"    -> jsontoxml as first\n"+
		"    -> validate(schema: `{\"type\": \"object\"}`) as second\n"+
		"    -> log\n"+
		"  on error(errorStep: \"nope\") as h\n"+
		"}\n")
	for _, v := range validators {
		t.Run(v.name, func(t *testing.T) {
			var out, diagnostic bytes.Buffer
			if code := v.run([]string{"validate", path}, &out, &diagnostic); code != 1 {
				t.Errorf("code %d, want 1: %s", code, diagnostic.String())
			}
			for _, want := range []string{
				path + ":4:8: error body-mismatch: flow failing, step second: validate needs a JSON body, but the body is XML here (from step first)\n" +
					"    4 |     -> validate(schema: `…`) as second\n" +
					"      |        ^^^^^^^^\n",
				path + ":6:12: warning handler-matches-nothing: flow failing, step h: its errorStep matches no step of the flow, so it never takes a failure\n" +
					"    6 |   on error(errorStep: \"…\") as h\n" +
					"      |            ^^^^^^^^^\n",
				path + ": invalid: the static checks found 1 error, 1 warning\n",
			} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("missing:\n%s\nin:\n%s", want, out.String())
				}
			}
			out.Reset()
			v.run([]string{"validate", path, "--output=json"}, &out, &diagnostic)
			for _, want := range []string{`"code": "body-mismatch"`, `"file": ` + strconv.Quote(path), `"line": 4`, `"col": 8`, `"length": 8`, `"option": "errorStep"`} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("json misses %s:\n%s", want, out.String())
				}
			}
		})
	}
}

// TestValidateJSONHasHints: a DIL JSON flow gets codes and hints, but no positions.
func TestValidateJSONHasHints(t *testing.T) {
	path := checkFlow(t, "hints", map[string]any{"uri": "setbody", "options": map[string]any{"expresion": "x"}})
	var out, diagnostic bytes.Buffer
	if code := Run([]string{"validate", path}, nil, &out, &diagnostic); code != 1 {
		t.Fatalf("code %d: %s", code, diagnostic.String())
	}
	want := "  error unknown-option: flow hints, step second: setbody: unknown option expresion\n    hint: did you mean expression?\n" + path + ": invalid: 1 error\n"
	if out.String() != want {
		t.Errorf("stdout:\n%s\nwant:\n%s", out.String(), want)
	}
}

func TestExplain(t *testing.T) {
	for _, tc := range []struct {
		args []string
		code int
		out  string
		err  string
	}{
		{[]string{"explain", "unknown-option"}, 0, "unknown-option: a step was given a parameter its schema does not have.\nRun `dif catalog <step>` to list the parameters the step accepts.\n", ""},
		{[]string{"explain", "body-mismatch"}, 0, "body-mismatch: the step needs a body", ""},
		{[]string{"explain"}, 0, "DIAGNOSTIC CODES", ""},
		{[]string{"explain", "body-mismach"}, 1, "", "Error: unknown diagnostic code \"body-mismach\"; did you mean body-mismatch?\nRun 'explain' without a code to list the codes.\n"},
		{[]string{"explain", "a", "b"}, 2, "", "expected at most one code argument"},
	} {
		var out, diagnostic bytes.Buffer
		code := Run(tc.args, nil, &out, &diagnostic)
		if code != tc.code || !strings.HasPrefix(out.String(), tc.out) || !strings.Contains(diagnostic.String(), tc.err) {
			t.Errorf("%v: %d %q %q", tc.args, code, out.String(), diagnostic.String())
		}
	}
	// Every code a diagnostic can have is explained.
	listed := codesText()
	for _, code := range []string{"syntax-error", "unknown-step", "unknown-option", "option-type", "option-enum", "option-range", "missing-option",
		"body-mismatch", "content-type-mismatch", "format-mismatch", "header-not-set", "no-otherwise", "unreachable",
		"handler-matches-nothing", "handler-shadowed", "reply-mismatch", "concurrency-hazard", "not-permitted"} {
		if !strings.Contains(listed, code) {
			t.Errorf("explain lists no %s", code)
		}
	}
}

// TestSnippetMasksCredentials: the line of text of a diagnostic never shows a
// string, a comment or a word with @, and the caret follows the masking.
func TestSnippetMasksCredentials(t *testing.T) {
	src := "flow f {\n" +
		"  sftp://user:secret@host/in(password: \"hunter2\", bogus: 1) # key=abc\n" +
		"\t-> log(text: `multi\n" +
		"line secret`, x: 1)\n" +
		"}\n"
	var b bytes.Buffer
	writeDiagnostics(&b, []api.Diagnostic{
		{File: "f.dil", Line: 2, Col: 51, Length: 5, Severity: "error", Code: "unknown-option", Flow: "f", Step: "in", Message: "sftp: unknown option bogus", Hint: "did you mean body?"},
		{File: "f.dil", Line: 4, Col: 15, Length: 1, Severity: "error", Code: "unknown-option", Flow: "f", Step: "log-1", Message: "log: unknown option x"},
		{File: "f.dil", Line: 3, Col: 5, Length: 3, Severity: "error", Code: "unknown-step", Flow: "f", Step: "log-1", Message: "no step named log"},
	}, func(string) ([]byte, error) { return []byte(src), nil })
	want := "f.dil:2:51: error unknown-option: flow f, step in: sftp: unknown option bogus\n" +
		"    2 |   …(password: \"…\", bogus: 1) # …\n" +
		"      | " + strings.Repeat(" ", 19) + "^^^^^\n" +
		"   hint: did you mean body?\n" +
		"f.dil:4:15: error unknown-option: flow f, step log-1: log: unknown option x\n" +
		"    4 | …`, x: 1)\n" +
		"      |     ^\n" +
		"f.dil:3:5: error unknown-step: flow f, step log-1: no step named log\n" +
		"    3 | \t-> log(text: `…\n" +
		"      | \t   ^^^\n"
	if b.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", b.String(), want)
	}
	for _, secret := range []string{"user", "secret", "hunter2", "key", "multi"} {
		if strings.Contains(b.String(), secret) {
			t.Errorf("shows %q", secret)
		}
	}
}

func TestStrictFlag(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		rest   string
		strict bool
		err    bool
	}{
		{[]string{"a.json"}, "a.json", false, false},
		{[]string{"--strict", "a.json"}, "a.json", true, false},
		{[]string{"a.json", "-strict=false"}, "a.json", false, false},
		{[]string{"--strict=maybe"}, "", false, true},
		{[]string{"--", "--strict"}, "-- --strict", false, false},
	} {
		rest, strict, err := strictFlag(tc.args)
		if strings.Join(rest, " ") != tc.rest || strict != tc.strict || (err != nil) != tc.err {
			t.Errorf("strictFlag(%v) = %v, %v, %v", tc.args, rest, strict, err)
		}
	}
}
