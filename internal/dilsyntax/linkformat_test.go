package dilsyntax

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestLinkFormatParseLowerPrintRoundTrip(t *testing.T) {
	src := `format OrderIn { mediaType: "application/json" }

flow typed-links {
  rest(method: "post", path: "/orders") as in
    -[OrderIn]-> passthrough as pass
    -[json]-> content as route {
      when simple "${header.kind} == 'rush'" -[common:OrderIn]-> log as rush
      otherwise -["xml"]-> log as std
    }
}
`
	data, sm, err := CompileWithMap("typed.dil", []byte(src))
	if err != nil {
		t.Fatalf("CompileWithMap failed: %v", err)
	}

	var doc struct {
		DIL struct {
			Integrations struct {
				Integration []struct {
					Flows struct {
						Flow []struct {
							Steps struct {
								Step []struct {
									ID    string
									Links struct {
										Link []struct {
											ID         string
											Bound      string
											Rule       string
											Language   string
											Expression string
											Format     string
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	steps := doc.DIL.Integrations.Integration[0].Flows.Flow[0].Steps.Step
	byID := map[string]int{}
	for i, s := range steps {
		byID[s.ID] = i
	}

	if got := steps[byID["in"]].Links.Link[0].Format; got != "OrderIn" {
		t.Fatalf("in outbound format = %q, want OrderIn", got)
	}
	if got := steps[byID["pass"]].Links.Link[1].Format; got != "json" {
		t.Fatalf("pass outbound format = %q, want json", got)
	}
	routeLinks := steps[byID["route"]].Links.Link
	if len(routeLinks) != 3 {
		t.Fatalf("route link count = %d, want 3", len(routeLinks))
	}
	if routeLinks[1].Rule != "when" || routeLinks[1].Language != "simple" || routeLinks[1].Format != "common:OrderIn" {
		t.Fatalf("route branch 0 = %+v", routeLinks[1])
	}
	if routeLinks[2].Rule != "otherwise" || routeLinks[2].Format != "xml" {
		t.Fatalf("route branch 1 = %+v", routeLinks[2])
	}

	// Verify source map positions for chain and router branch link formats.
	for _, tc := range []struct {
		step  string
		index int
		want  Span
	}{
		{"in", 0, Span{Line: 5, Col: 7, Len: len("OrderIn")}},
		{"pass", 0, Span{Line: 6, Col: 7, Len: len("json")}},
		{"route", 0, Span{Line: 7, Col: 48, Len: len("common:OrderIn")}},
		{"route", 1, Span{Line: 8, Col: 20, Len: len("xml")}},
	} {
		got, ok := sm.LinkFormat("typed-links", tc.step, tc.index)
		if !ok || got != tc.want {
			t.Errorf("LinkFormat(%q, %d) = %v %v, want %v", tc.step, tc.index, got, ok, tc.want)
		}
	}

	// Print back to DIL text and re-compile: JSON must match identically.
	printed, err := Print(data)
	if err != nil {
		t.Fatalf("Print failed: %v", err)
	}
	text := string(printed)
	for _, want := range []string{"-[OrderIn]->", "-[json]->", "-[common:OrderIn]->", "-[xml]->"} {
		if !strings.Contains(text, want) {
			t.Errorf("printed text missing %q:\n%s", want, text)
		}
	}
	again, err := Compile("typed.dil", printed)
	if err != nil {
		t.Fatalf("re-Compile failed: %v\n%s", err, text)
	}
	if string(again) != string(data) {
		t.Fatalf("round-trip JSON mismatch:\ngot:  %s\nwant: %s", again, data)
	}
}

func TestLinkFormatNoSpacesAndNumbersUnaffected(t *testing.T) {
	src := `flow compact {
  rest(path: "/x", timeout: -1, retry: -1.5e2) as step-a-[json]->setbody(expression: "a-[xml]->b") as step-b
    catch { log -[text]-> passthrough }
    -[yaml]-> log as done
}
`
	data, err := Compile("compact.dil", []byte(src))
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}
	printed, err := Print(data)
	if err != nil {
		t.Fatalf("Print failed: %v", err)
	}
	again, err := Compile("compact.dil", printed)
	if err != nil {
		t.Fatalf("re-Compile failed: %v\n%s", err, printed)
	}
	if string(again) != string(data) {
		t.Fatalf("round-trip JSON mismatch:\ngot:  %s\nwant: %s", again, data)
	}
}

func TestLinkFormatPrintPropagatesInboundFormat(t *testing.T) {
	raw := `{
  "dil": {
    "integrations": {
      "integration": {
        "flows": {
          "flow": {
            "id": "f",
            "steps": {
              "step": [
                {"id": "a", "type": "source", "uri": "timer:t", "links": {"link": {"id": "l1", "bound": "out"}}},
                {"id": "b", "type": "sink", "uri": "log", "links": {"link": {"id": "l1", "bound": "in", "format": "json"}}}
              ]
            }
          }
        }
      }
    }
  }
}`
	printed, err := Print([]byte(raw))
	if err != nil {
		t.Fatalf("Print failed: %v", err)
	}
	if !strings.Contains(string(printed), "-[json]->") {
		t.Fatalf("expected -[json]-> in printed DIL:\n%s", printed)
	}
}

func TestLinkFormatSyntaxErrors(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{"empty format", "flow f { timer:t -[]-> log }", "format name"},
		{"missing arrow", "flow f { timer:t -[json] log }", "'->'"},
		{"missing close bracket", "flow f { timer:t -[json-> log }", "']'"},
		{"after router block", "flow f { timer:t -> content { otherwise -> log } -[json]-> log }", "inside its braces"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Compile("bad.dil", []byte(tc.src))
			if err == nil {
				t.Fatalf("expected syntax error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

func TestMaskedLineWithTypedLink(t *testing.T) {
	src := "flow f {\n  stepA-[json]->stepB(secret: \"topsecret\")\n}\n"
	text, cols, ok := MaskedLine([]byte(src), 2)
	if !ok {
		t.Fatal("MaskedLine returned !ok")
	}
	want := "  stepA-[json]->stepB(secret: \"…\")"
	if text != want {
		t.Fatalf("MaskedLine = %q, want %q", text, want)
	}
	// Column 10 is 'j' of json (1-indexed: "  stepA-[" is 9 chars).
	if cols[9] != 10 {
		t.Fatalf("col[9] = %d, want 10", cols[9])
	}
}
