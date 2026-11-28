package dilformat

import (
	"encoding/json"
	"strings"
	"testing"

	"dif/internal/dilsyntax"
)

func TestIsFlowFile(t *testing.T) {
	yes := []string{"hello.json", "hello.dil", "hello.yaml", "hello.yml", "hello.xml", "HELLO.YAML", "FLOW.XML", "a.Yml"}
	for _, name := range yes {
		if !IsFlowFile(name) {
			t.Errorf("IsFlowFile(%q) = false, want true", name)
		}
	}
	no := []string{".hidden.json", ".hidden.yaml", ".hidden.xml", ".a.dil.tmp", "notes.txt", "README.md", "flow", ""}
	for _, name := range no {
		if IsFlowFile(name) {
			t.Errorf("IsFlowFile(%q) = true, want false", name)
		}
	}
}

func TestDetect(t *testing.T) {
	cases := []struct {
		name string
		path string
		data string
		want Format
	}{
		{"ext json", "a.json", "flow x {}", FormatJSON},
		{"ext dil", "a.dil", "{}", FormatDIL},
		{"ext yaml", "a.yaml", "{}", FormatYAML},
		{"ext yml", "a.yml", "{}", FormatYAML},
		{"ext xml", "a.xml", "{}", FormatXML},
		{"ext upper", "A.XML", "", FormatXML},
		{"anon json", "", `  {"dil":{}}`, FormatJSON},
		{"anon json bom", "", "\xef\xbb\xbf{\"dil\":{}}", FormatJSON},
		{"anon xml decl", "", "<?xml version=\"1.0\"?>\n<dil/>", FormatXML},
		{"anon xml root", "", "\xef\xbb\xbf  <flow id=\"hello\"/>", FormatXML},
		{"anon xml comment", "", "<!-- comment -->\n<dil/>", FormatXML},
		{"anon yaml doc sep", "", "---\ndil:\n  integrations: {}\n", FormatYAML},
		{"anon yaml dil key", "", "dil:\n  integrations: {}\n", FormatYAML},
		{"anon yaml with comments", "", "# header comment\n\n# second\ndil:\n  integrations: {}\n", FormatYAML},
		{"anon yaml with comments and sep", "", "# yaml file\n---\ndil: {}\n", FormatYAML},
		{"anon yaml directive", "", "%YAML 1.2\n---\ndil: {}\n", FormatYAML},
		{"anon dil flow", "", "flow hello {\n  message:hello -> passthrough\n}\n", FormatDIL},
		{"anon dil with comments", "", "# hello.dil\n# another comment\nflow hello {\n  timer -> log\n}\n", FormatDIL},
		{"anon dil with comment only", "", "# only a comment\n", FormatDIL},
		{"anon dil message", "", "message hello {\n  body: \"hi\"\n}\n", FormatDIL},
		{"anon dil import", "", "import \"common.yaml\" as common\nflow f { timer -> log }\n", FormatDIL},
		{"anon empty", "", "   \n\t", FormatJSON},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Detect(tc.path, []byte(tc.data)); got != tc.want {
				t.Errorf("Detect(%q, %q) = %q, want %q", tc.path, tc.data, got, tc.want)
			}
		})
	}
}

func TestYAMLRoundTripAndPrecision(t *testing.T) {
	inputJSON := `{
  "dil": {
    "core": {
      "messages": {
        "message": [
          {
            "name": "order",
            "body": "line1\nline2",
            "headers": {
              "header": [
                {"name": "count", "value": "42"},
                {"name": "flag", "value": "true"}
              ]
            }
          }
        ]
      }
    },
    "integrations": {
      "integration": [
        {
          "id": "orders",
          "version": 1,
          "concurrency": 9007199254740993,
          "flows": {
            "flow": [
              {
                "id": "hello",
                "name": "Hello",
                "steps": {
                  "step": [
                    {
                      "id": "in",
                      "type": "source",
                      "uri": "message:order",
                      "links": {
                        "link": [
                          {"id": "l1", "bound": "out", "format": "json"}
                        ]
                      }
                    },
                    {
                      "id": "out",
                      "type": "sink",
                      "uri": "passthrough",
                      "links": {
                        "link": [
                          {"id": "l1", "bound": "in"}
                        ]
                      }
                    }
                  ]
                }
              }
            ]
          }
        }
      ]
    }
  }
}`

	yml, err := FromJSON([]byte(inputJSON), FormatYAML)
	if err != nil {
		t.Fatalf("FromJSON(yaml): %v", err)
	}
	if Detect("", yml) != FormatYAML {
		t.Fatalf("Detect(yaml) = %q, want yaml\n%s", Detect("", yml), yml)
	}
	// Verify large integer wasn't turned into scientific notation.
	if !strings.Contains(string(yml), "9007199254740993") {
		t.Fatalf("large integer corrupted in YAML:\n%s", yml)
	}
	backJSON, err := ToJSON("orders.yaml", "orders.yaml", yml)
	if err != nil {
		t.Fatalf("ToJSON(yaml): %v", err)
	}
	if !strings.Contains(string(backJSON), "9007199254740993") {
		t.Fatalf("large integer corrupted in JSON round-trip:\n%s", backJSON)
	}
	if !strings.Contains(string(backJSON), `"value":"42"`) || !strings.Contains(string(backJSON), `"value":"true"`) {
		t.Fatalf("quoted string scalars changed type:\n%s", backJSON)
	}
	if !strings.Contains(string(backJSON), `"format":"json"`) {
		t.Fatalf("link format lost in YAML round-trip:\n%s", backJSON)
	}
}

func TestYAMLErrorsAndSecurity(t *testing.T) {
	cases := []struct {
		name   string
		yaml   string
		secret string
		want   string
	}{
		{
			name: "multi document",
			yaml: "---\ndil: {}\n---\ndil: {}\n",
			want: "single YAML document",
		},
		{
			name:   "duplicate key",
			yaml:   "dil:\n  id: first\n  id: SUPER_SECRET_TOKEN\n",
			secret: "SUPER_SECRET_TOKEN",
			want:   "duplicate YAML mapping key",
		},
		{
			name:   "non-string key bool",
			yaml:   "dil:\n  true: SUPER_SECRET_TOKEN\n",
			secret: "SUPER_SECRET_TOKEN",
			want:   "must be a string",
		},
		{
			name:   "non-string key int",
			yaml:   "dil:\n  123: SUPER_SECRET_TOKEN\n",
			secret: "SUPER_SECRET_TOKEN",
			want:   "must be a string",
		},
		{
			name:   "invalid syntax hides secret",
			yaml:   "dil:\n  password: [SUPER_SECRET_TOKEN\n",
			secret: "SUPER_SECRET_TOKEN",
			want:   "invalid YAML syntax",
		},
		{
			name: "nan float rejected",
			yaml: "dil:\n  v: .nan\n",
			want: "unsupported YAML float",
		},
		{
			name: "inf float rejected",
			yaml: "dil:\n  v: .inf\n",
			want: "unsupported YAML float",
		},
		{
			name: "empty document",
			yaml: "   \n# just comment\n",
			want: "empty YAML document",
		},
		{
			name: "non-mapping root",
			yaml: "- one\n- two\n",
			want: "must be a mapping",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ToJSON("secret.yaml", "secret.yaml", []byte(tc.yaml))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %q, want containing %q", err.Error(), tc.want)
			}
			if tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Errorf("error leaked secret %q: %v", tc.secret, err)
			}
		})
	}

	// Nesting depth limit.
	var deep strings.Builder
	for i := 0; i < maxDepth+5; i++ {
		deep.WriteString(strings.Repeat("  ", i))
		deep.WriteString("a:\n")
	}
	deep.WriteString(strings.Repeat("  ", maxDepth+5) + "v: 1\n")
	if _, err := ToJSON("deep.yaml", "deep.yaml", []byte(deep.String())); err == nil || !strings.Contains(err.Error(), "depth") {
		t.Fatalf("expected depth error, got %v", err)
	}
}

func TestXMLConciseFlowAndAttributes(t *testing.T) {
	xmlSrc := `<?xml version="1.0" encoding="UTF-8"?>
<flow id="hello" name="Hello World">
  <step id="in" type="source" uri="message:hello">
    <links>
      <link id="l1" bound="out" format="json"/>
    </links>
  </step>
  <step id="set" type="action" uri="setbody">
    <options>
      <language>simple</language>
      <expression>Hello, ${body} &amp; friends!</expression>
    </options>
    <links>
      <link id="l1" bound="in"/>
      <link id="l2" bound="out" format="text"/>
    </links>
  </step>
  <step id="out" type="sink" uri="passthrough">
    <links>
      <link id="l2" bound="in"/>
    </links>
  </step>
</flow>`

	data, err := ToJSON("hello.xml", "hello.xml", []byte(xmlSrc))
	if err != nil {
		t.Fatalf("ToJSON(xml): %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, data)
	}
	// Must print cleanly to .dil with link formats preserved!
	printed, err := FromJSON(data, FormatDIL)
	if err != nil {
		t.Fatalf("FromJSON(dil): %v", err)
	}
	text := string(printed)
	if !strings.Contains(text, "-[json]->") || !strings.Contains(text, "-[text]->") {
		t.Fatalf("link formats missing in printed .dil:\n%s", text)
	}
	if !strings.Contains(text, "Hello, ${body} & friends!") {
		t.Fatalf("XML entity unescaping failed:\n%s", text)
	}
}

func TestXMLErrorsAndSecurity(t *testing.T) {
	cases := []struct {
		name   string
		xml    string
		secret string
		want   string
	}{
		{
			name:   "xxe doctype rejected",
			xml:    `<?xml version="1.0"?><!DOCTYPE foo [<!ENTITY xxe SYSTEM "file:///etc/passwd">]><dil/>`,
			secret: "/etc/passwd",
			want:   "DOCTYPE",
		},
		{
			name:   "entity directive rejected",
			xml:    `<!ENTITY a "SECRET_ENTITY"><dil/>`,
			secret: "SECRET_ENTITY",
			want:   "ENTITY",
		},
		{
			name:   "duplicate attr and child",
			xml:    `<flow id="a"><id>SUPER_SECRET</id></flow>`,
			secret: "SUPER_SECRET",
			want:   "duplicate field",
		},
		{
			name: "both steps and direct step",
			xml:  `<flow id="a"><steps><step uri="timer"/></steps><step uri="log"/></flow>`,
			want: "cannot have both <steps> and direct <step>",
		},
		{
			name: "invalid root element",
			xml:  `<other><id>x</id></other>`,
			want: "must be <dil> or <flow>",
		},
		{
			name:   "syntax error hides secret",
			xml:    `<flow id="a"><step uri="SUPER_SECRET_PASSWORD"`,
			secret: "SUPER_SECRET_PASSWORD",
			want:   "invalid XML syntax",
		},
		{
			name:   "mixed text and children",
			xml:    `<flow id="a">SUPER_SECRET<step uri="timer"/></flow>`,
			secret: "SUPER_SECRET",
			want:   "mixed text",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ToJSON("bad.xml", "bad.xml", []byte(tc.xml))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %q, want containing %q", err.Error(), tc.want)
			}
			if tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Errorf("error leaked secret %q: %v", tc.secret, err)
			}
		})
	}

	// Nesting depth limit.
	var deep strings.Builder
	for i := 0; i < maxDepth+5; i++ {
		deep.WriteString("<a>")
	}
	for i := 0; i < maxDepth+5; i++ {
		deep.WriteString("</a>")
	}
	if _, err := ToJSON("deep.xml", "deep.xml", []byte(deep.String())); err == nil || !strings.Contains(err.Error(), "depth") {
		t.Fatalf("expected XML depth error, got %v", err)
	}
}

func TestFourFormatRoundTripPreservesLinkFormats(t *testing.T) {
	dilSrc := `import "common.dil" as common

format OrderIn {
  mediaType: "application/json"
}

message sample {
  body: "{\"id\": 1}"
  header kind: "order"
}

flow typed-links(name: "Typed Links") {
  message:sample as in
    -[OrderIn]-> passthrough as pass
    -[json]-> content as route {
      when simple "${header.kind} == 'order'" -[common:OrderIn]-> passthrough as order-out
      otherwise -[xml]-> passthrough as other-out
    }

  on error as err
}
`
	// .dil -> JSON
	json1, err := dilsyntax.Compile("typed.dil", []byte(dilSrc))
	if err != nil {
		t.Fatalf("compile .dil: %v", err)
	}
	// JSON -> YAML -> JSON
	yamlBytes, err := FromJSON(json1, FormatYAML)
	if err != nil {
		t.Fatalf("json -> yaml: %v", err)
	}
	json2, err := ToJSON("typed.yaml", "typed.yaml", yamlBytes)
	if err != nil {
		t.Fatalf("yaml -> json: %v", err)
	}
	// JSON -> XML -> JSON
	xmlBytes, err := FromJSON(json2, FormatXML)
	if err != nil {
		t.Fatalf("json -> xml: %v", err)
	}
	json3, err := ToJSON("typed.xml", "typed.xml", xmlBytes)
	if err != nil {
		t.Fatalf("xml -> json: %v", err)
	}
	// JSON -> .dil
	dilOut, err := FromJSON(json3, FormatDIL)
	if err != nil {
		t.Fatalf("json -> dil: %v", err)
	}

	got := string(dilOut)
	for _, want := range []string{
		`import "common.dil" as common`,
		`format OrderIn`,
		`-[OrderIn]-> passthrough as pass`,
		`-[json]-> content as route`,
		`-[common:OrderIn]-> passthrough as order-out`,
		`-[xml]-> passthrough as other-out`,
		`on error as err`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("4-format round-trip missing %q\nYAML:\n%s\nXML:\n%s\nDIL:\n%s", want, yamlBytes, xmlBytes, got)
		}
	}

	// Deterministic XML output check.
	xmlBytes2, err := FromJSON(json3, FormatXML)
	if err != nil {
		t.Fatalf("second json -> xml: %v", err)
	}
	if string(xmlBytes) != string(xmlBytes2) {
		t.Errorf("XML output not deterministic:\nfirst:\n%s\nsecond:\n%s", xmlBytes, xmlBytes2)
	}
}
