package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConvertCommand(t *testing.T) {
	dir := t.TempDir()
	text, back := filepath.Join(dir, "hello.dil"), filepath.Join(dir, "hello.json")
	run := func(want int, args ...string) string {
		t.Helper()
		var out, diagnostic bytes.Buffer
		if code := Run(args, nil, &out, &diagnostic); code != want {
			t.Fatalf("%v: code %d, want %d: %s%s", args, code, want, out.String(), diagnostic.String())
		}
		return out.String() + diagnostic.String()
	}

	// JSON to text on the screen, by default; the extension .json is the default.
	if out := run(0, "convert", "../testdata/hello"); !strings.Contains(out, "flow hello(name: \"hello\") {") || !strings.Contains(out, "on error as hello-error") {
		t.Fatalf("convert to text:\n%s", out)
	}
	// To a new file, which convert never overwrites.
	if out := run(0, "convert", "../testdata/hello.json", "--output", text); !strings.Contains(out, "Created "+text) {
		t.Fatal(out)
	}
	if out := run(1, "convert", "../testdata/hello.json", "--output", text); !strings.Contains(out, "Error:") {
		t.Fatal(out)
	}
	// The text validates and converts back to JSON.
	run(0, "validate", text)
	run(0, "convert", text, "--to", "json", "--output", back)
	data, err := os.ReadFile(back)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil || doc["dil"] == nil {
		t.Fatalf("converted JSON: %v\n%s", err, data)
	}
	run(0, "validate", back)
	// A document is not converted to its own format; --to is dil, json, yaml or xml.
	if out := run(1, "convert", text, "--to", "dil"); !strings.Contains(out, "is DIL text already") {
		t.Fatal(out)
	}
	if out := run(1, "convert", back, "--to", "json"); !strings.Contains(out, "is DIL JSON already") {
		t.Fatal(out)
	}
	if out := run(2, "convert", back, "--to", "toml"); !strings.Contains(out, "--to must be dil, json, yaml or xml") {
		t.Fatal(out)
	}
	// Errors in text name the file, line and column, never a value.
	broken := filepath.Join(dir, "broken.dil")
	if err := os.WriteFile(broken, []byte("flow f {\n  timer(period: secret-value) as t\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := run(1, "convert", broken); !strings.Contains(out, broken+":2:17: expected a value") || strings.Contains(out, "secret-value") {
		t.Fatal(out)
	}
}

func TestDILTextCommands(t *testing.T) {
	path := "../api/testdata/dil/orders.dil"
	for _, args := range [][]string{{"validate", path}, {"validate", "--dir=../api/testdata/dil"}, {"describe", path}} {
		var out, diagnostic bytes.Buffer
		if code := Run(args, nil, &out, &diagnostic); code != 0 {
			t.Fatalf("%v: %s", args, diagnostic.String())
		}
	}
	useLogDir(t)
	dir := t.TempDir()
	var out, diagnostic bytes.Buffer
	input := "run " + path + "\nrequest submit-order\nrequest submit-out-of-stock\n" +
		"convert ../testdata/hello.json --output " + filepath.Join(dir, "hello.dil") + "\nrun " + filepath.Join(dir, "hello.dil") + "\nrequest hello\nexit\n"
	if code := Run(nil, strings.NewReader(input), &out, &diagnostic); code != 0 || strings.Contains(out.String(), "Error:") {
		t.Fatalf("shell: %s %s", out.String(), diagnostic.String())
	}
	for _, want := range []string{"ORD-BOOK-1", "ACCEPTED", "OUT_OF_STOCK", "Created " + filepath.Join(dir, "hello.dil"), "reply from flow hello:", "HELLO WORLD"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %s: %s", want, out.String())
		}
	}
	for input, want := range map[string]string{"convert x --to ": "yaml", "convert --o": "--output", "conv": "convert"} {
		suggestions, err := completionSuggestions(input)
		if err != nil || !strings.Contains(strings.Join(suggestions, " "), want) {
			t.Fatalf("%s: %v %v", input, suggestions, err)
		}
	}
}

func TestMultiFormatYAMLAndXMLCommands(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "hello.yaml")
	xmlPath := filepath.Join(dir, "hello.xml")
	dilPath := filepath.Join(dir, "from_xml.dil")

	run := func(want int, args ...string) string {
		t.Helper()
		var out, diagnostic bytes.Buffer
		if code := Run(args, nil, &out, &diagnostic); code != want {
			t.Fatalf("%v: code %d, want %d: %s%s", args, code, want, out.String(), diagnostic.String())
		}
		return out.String() + diagnostic.String()
	}

	// Convert JSON -> YAML and JSON -> XML.
	if out := run(0, "convert", "../testdata/hello.json", "--to", "yaml", "--output", yamlPath); !strings.Contains(out, "DIL YAML") {
		t.Fatal(out)
	}
	if out := run(0, "convert", "../testdata/hello.json", "--to", "xml", "--output", xmlPath); !strings.Contains(out, "DIL XML") {
		t.Fatal(out)
	}
	// Refuses same-format conversion.
	if out := run(1, "convert", yamlPath, "--to", "yaml"); !strings.Contains(out, "is DIL YAML already") {
		t.Fatal(out)
	}
	if out := run(1, "convert", xmlPath, "--to", "xml"); !strings.Contains(out, "is DIL XML already") {
		t.Fatal(out)
	}
	// Default --to for .yaml and .xml is dil.
	if out := run(0, "convert", yamlPath); !strings.Contains(out, "flow hello(") {
		t.Fatalf("default convert from yaml:\n%s", out)
	}
	if out := run(0, "convert", xmlPath, "--output", dilPath); !strings.Contains(out, "DIL text") {
		t.Fatal(out)
	}
	run(0, "validate", yamlPath)
	run(0, "validate", xmlPath)
	run(0, "validate", dilPath)
	if out := run(0, "describe", yamlPath); !strings.Contains(out, "FLOW: hello") {
		t.Fatal(out)
	}
	if out := run(0, "diagram", xmlPath); !strings.Contains(out, "flowchart") {
		t.Fatal(out)
	}

	// Concise standalone <flow> XML shorthand with implicit sequential links.
	conciseXML := filepath.Join(dir, "concise.xml")
	xmlSrc := `<?xml version="1.0" encoding="UTF-8"?>
<flow id="greet" name="Greet">
  <step uri="message:in"/>
  <step uri="setbody">
    <options>
      <language>simple</language>
      <expression>Hi ${body}</expression>
    </options>
  </step>
  <step uri="passthrough"/>
</flow>
`
	if err := os.WriteFile(conciseXML, []byte(xmlSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	run(0, "validate", conciseXML)
	if out := run(0, "trace", conciseXML, "--body", "DIF"); !strings.Contains(out, "Hi DIF") {
		t.Fatalf("trace concise XML:\n%s", out)
	}
	// Concise XML with implicit links converts cleanly to .dil!
	if out := run(0, "convert", conciseXML, "--to", "dil"); !strings.Contains(out, "flow greet(") || !strings.Contains(out, "-> setbody") {
		t.Fatalf("convert concise XML to dil:\n%s", out)
	}

	// --dir discovers .yaml and .xml files alongside .dil/.json.
	dirMixed := t.TempDir()
	if err := os.WriteFile(filepath.Join(dirMixed, "one.xml"), []byte(xmlSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	yamlFlow := `dil:
  integrations:
    integration:
      - flows:
          flow:
            - id: yaml-flow
              steps:
                step:
                  - uri: message:in
                  - uri: passthrough
`
	if err := os.WriteFile(filepath.Join(dirMixed, "two.yaml"), []byte(yamlFlow), 0o644); err != nil {
		t.Fatal(err)
	}
	run(0, "validate", "--dir", dirMixed)
	if out := run(0, "diagram", dirMixed); !strings.Contains(out, "greet") || !strings.Contains(out, "yaml-flow") {
		t.Fatalf("diagram mixed dir:\n%s", out)
	}

	// Shell run + request on .yaml and .xml files.
	useLogDir(t)
	var out, diagnostic bytes.Buffer
	shellIn := "run " + yamlPath + "\nrequest hello\nexit\n"
	if code := Run(nil, strings.NewReader(shellIn), &out, &diagnostic); code != 0 || strings.Contains(out.String(), "Error:") {
		t.Fatalf("shell run yaml: %s %s", out.String(), diagnostic.String())
	}
	if !strings.Contains(out.String(), "HELLO WORLD") {
		t.Fatalf("missing HELLO WORLD in shell output:\n%s", out.String())
	}
}
