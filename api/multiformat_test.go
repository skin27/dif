package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadAndInspectYAMLAndXML(t *testing.T) {
	yamlSrc := `dil:
  core:
    messages:
      message:
        - name: hi
          body: world
  integrations:
    integration:
      - flows:
          flow:
            - id: yaml-greet
              name: YAML Greet
              steps:
                step:
                  - uri: message:hi
                  - uri: setbody
                    options:
                      language: simple
                      expression: "Hello ${body}"
                  - uri: passthrough
`
	xmlSrc := `<?xml version="1.0" encoding="UTF-8"?>
<flow id="xml-greet" name="XML Greet">
  <step uri="message:hi"/>
  <step uri="setbody">
    <options>
      <language>simple</language>
      <expression>XML ${body}</expression>
    </options>
  </step>
  <step uri="passthrough"/>
</flow>
`

	// LoadBytes / InspectBytes on anonymous YAML and XML bytes.
	infoY, err := InspectBytes([]byte(yamlSrc))
	if err != nil {
		t.Fatalf("InspectBytes(yaml): %v", err)
	}
	if infoY.ID != "yaml-greet" || len(infoY.Steps) != 3 {
		t.Fatalf("unexpected yaml info: %+v", infoY)
	}

	flowY, err := LoadBytes([]byte(yamlSrc), nil)
	if err != nil {
		t.Fatalf("LoadBytes(yaml): %v", err)
	}
	if err := flowY.Start(); err != nil {
		t.Fatalf("Start(yaml): %v", err)
	}
	defer flowY.Stop()
	replyY, err := flowY.Request(context.Background(), flowY.NewMessage())
	if err != nil {
		t.Fatalf("Request(yaml): %v", err)
	}
	if replyY[Body] != "Hello world" {
		t.Fatalf("yaml reply = %v, want Hello world", replyY[Body])
	}

	infoX, err := InspectBytes([]byte(xmlSrc))
	if err != nil {
		t.Fatalf("InspectBytes(xml): %v", err)
	}
	if infoX.ID != "xml-greet" || len(infoX.Steps) != 3 {
		t.Fatalf("unexpected xml info: %+v", infoX)
	}
	flowX, err := LoadBytes([]byte(xmlSrc), nil)
	if err != nil {
		t.Fatalf("LoadBytes(xml): %v", err)
	}
	if err := flowX.Start(); err != nil {
		t.Fatalf("Start(xml): %v", err)
	}
	defer flowX.Stop()
	msg := flowX.NewMessage()
	msg[Body] = "rocks"
	replyX, err := flowX.Request(context.Background(), msg)
	if err != nil {
		t.Fatalf("Request(xml): %v", err)
	}
	if replyX[Body] != "XML rocks" {
		t.Fatalf("xml reply = %v, want XML rocks", replyX[Body])
	}

	// File-based Load / Inspect.
	dir := t.TempDir()
	yp := filepath.Join(dir, "greet.yaml")
	xp := filepath.Join(dir, "greet.xml")
	if err := os.WriteFile(yp, []byte(yamlSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(xp, []byte(xmlSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(yp); err != nil {
		t.Fatalf("Inspect(yaml file): %v", err)
	}
	if _, err := Inspect(xp); err != nil {
		t.Fatalf("Inspect(xml file): %v", err)
	}
}

func TestMixedFormatImports(t *testing.T) {
	dir := t.TempDir()

	// Library in .dil defining a format and a message.
	libDIL := `format OrderIn {
  mediaType: "application/json"
}

message sample {
  body: "{\"id\": 1}"
}
`
	// Library in .xml defining a reusable processor.
	libXML := `<?xml version="1.0" encoding="UTF-8"?>
<dil>
  <core>
    <processors>
      <processor>
        <name>tag</name>
        <parameters/>
        <action>
          <uri>setheader</uri>
          <options>
            <name>X-Format</name>
            <value>mixed</value>
          </options>
        </action>
      </processor>
    </processors>
  </core>
</dil>
`
	// Entrypoint in .yaml importing both the .dil and .xml libraries, using a typed link format!
	mainYAML := `dil:
  imports:
    import:
      - path: lib.dil
        namespace: lib
      - path: helpers.xml
        namespace: helpers
  integrations:
    integration:
      - id: orders
        flows:
          flow:
            - id: process
              options:
                inputMessage: lib:sample
              steps:
                step:
                  - id: in
                    type: source
                    uri: message:lib:sample
                    links:
                      link:
                        - id: l1
                          bound: out
                          format: lib:OrderIn
                  - id: tagger
                    type: action
                    uri: processor:helpers:tag
                    links:
                      link:
                        - id: l1
                          bound: in
                        - id: l2
                          bound: out
                          format: json
                  - id: out
                    type: sink
                    uri: passthrough
                    links:
                      link:
                        - id: l2
                          bound: in
`

	if err := os.WriteFile(filepath.Join(dir, "lib.dil"), []byte(libDIL), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "helpers.xml"), []byte(libXML), 0o644); err != nil {
		t.Fatal(err)
	}
	mainPath := filepath.Join(dir, "main.yaml")
	if err := os.WriteFile(mainPath, []byte(mainYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	info, err := InspectProgram(mainPath)
	if err != nil {
		t.Fatalf("InspectProgram(mixed): %v", err)
	}
	if len(info.Documents) != 3 {
		t.Fatalf("documents = %d, want 3", len(info.Documents))
	}
	if len(info.Flows) != 1 || info.Flows[0].Flow.ID != "process" {
		t.Fatalf("flows = %+v", info.Flows)
	}
	// Verify link format metadata preserved in FlowInfo.
	var foundOrderIn, foundJSON bool
	for _, s := range info.Flows[0].Flow.Steps {
		for _, l := range s.Links {
			if l.Format == "lib:OrderIn" {
				foundOrderIn = true
			}
			if l.Format == "json" {
				foundJSON = true
			}
		}
	}
	if !foundOrderIn || !foundJSON {
		t.Fatalf("expected lib:OrderIn and json link formats in FlowInfo, got steps: %+v", info.Flows[0].Flow.Steps)
	}

	// Execute the mixed-format program end to end!
	prog, err := LoadProgram(mainPath, nil)
	if err != nil {
		t.Fatalf("LoadProgram(mixed): %v", err)
	}
	f := prog.Flows[0]
	if err := f.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer f.Stop()
	reply, err := f.Request(context.Background(), f.NewMessage())
	if err != nil {
		t.Fatalf("Request: %v", err)
	}
	if reply["X-Format"] != "mixed" {
		t.Fatalf("X-Format = %v, want mixed", reply["X-Format"])
	}
	if !strings.Contains(reply[Body].(string), `"id": 1`) {
		t.Fatalf("unexpected body: %v", reply[Body])
	}
}

// TestHistoryOptionInEveryFormat: a flow says history: true or false in DIL
// text, JSON, YAML and XML alike (XML has it as text).
func TestHistoryOptionInEveryFormat(t *testing.T) {
	sources := map[string]string{
		"dil":  "flow f(history: false) {\n  message:in -> passthrough\n}\n",
		"json": `{"dil":{"integrations":{"integration":{"flows":{"flow":{"id":"f","options":{"history":false},"steps":{"step":[{"uri":"message:in"},{"uri":"passthrough"}]}}}}}}}`,
		"yaml": "dil:\n  integrations:\n    integration:\n      - flows:\n          flow:\n            - id: f\n              options:\n                history: false\n              steps:\n                step:\n                  - uri: message:in\n                  - uri: passthrough\n",
		"xml":  `<?xml version="1.0" encoding="UTF-8"?>` + "\n<flow id=\"f\">\n  <options><history>false</history></options>\n  <step uri=\"message:in\"/>\n  <step uri=\"passthrough\"/>\n</flow>\n",
	}
	for format, src := range sources {
		info, err := InspectBytes([]byte(src))
		if err != nil {
			t.Errorf("%s: %v", format, err)
			continue
		}
		if info.History == nil || *info.History {
			t.Errorf("%s: history = %v, want false", format, info.History)
		}
	}
	if info, err := InspectBytes([]byte("flow f {\n  message:in -> passthrough\n}\n")); err != nil || info.History != nil {
		t.Errorf("without the option: %v, %v", info, err)
	}

	// A value that is neither is a diagnostic at the option, never a value.
	_, err := PrepareProgram(context.Background(), []ProgramSource{{Name: "bad.dil", Data: []byte("flow f(history: \"sometimes\") {\n  message:in -> passthrough\n}\n")}}, ProgramLimits{})
	var de *DiagnosticsError
	if !errors.As(err, &de) || len(de.Diagnostics) != 1 || de.Diagnostics[0].Option != "history" || de.Diagnostics[0].Line != 1 || strings.Contains(err.Error(), "sometimes") {
		t.Errorf("invalid history option: %v", err)
	}
}
