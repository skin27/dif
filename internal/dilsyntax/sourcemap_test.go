package dilsyntax

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

const mapped = `# orders
connection payments { type: "https", host: "pay.example" }

flow orders (concurrency: 2) {
  source rest(method: "post", path: "/orders") as in
    -> setbody(expression: "x")
    -> "https://pay.example/charge"('connection': "payments")
    -> content {
         when simple "${header.x}" -> log
         otherwise -> setbody(expression: "y") -> log
       }
  on error(errorStep: "in")
  on error as named { log }
}

integration billing {
  flow (id: "bills") { timer:t -> log as done }
}
`

func TestCompileWithMap(t *testing.T) {
	data, sm, err := CompileWithMap("orders.dil", []byte(mapped))
	if err != nil {
		t.Fatal(err)
	}
	// The map does not change the JSON.
	plain, err := Compile("orders.dil", []byte(mapped))
	if err != nil || string(plain) != string(data) {
		t.Fatalf("Compile differs: %v", err)
	}
	// Every step id of the JSON, generated ones included, is mapped.
	var doc struct {
		DIL struct {
			Integrations struct {
				Integration []struct {
					Flows struct {
						Flow []struct {
							ID    string
							Steps struct{ Step []struct{ ID string } }
						}
					}
				}
			}
		}
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, in := range doc.DIL.Integrations.Integration {
		for _, f := range in.Flows.Flow {
			for _, s := range f.Steps.Step {
				ids = append(ids, f.ID+"/"+s.ID)
				if _, ok := sm.Step(f.ID, s.ID); !ok {
					t.Errorf("step %s of flow %s is not mapped", s.ID, f.ID)
				}
			}
		}
	}
	want := []string{"orders/in", "orders/setbody-1", "orders/https-1", "orders/content-1", "orders/log-1", "orders/setbody-2", "orders/log-2",
		"orders/error-1", "orders/named", "orders/log-3", "bills/timer-1", "bills/done"}
	if !slices.Equal(ids, want) {
		t.Fatalf("ids = %q, want %q", ids, want)
	}

	for _, tc := range []struct {
		what string
		got  func() (Span, bool)
		want Span
	}{
		{"flow", func() (Span, bool) { return sm.Flow("orders") }, Span{4, 1, 4}},
		{"flow options", func() (Span, bool) { return sm.Option("orders", "", "concurrency") }, Span{4, 14, 11}},
		{"source after its kind", func() (Span, bool) { return sm.Step("orders", "in") }, Span{5, 10, 4}},
		{"option", func() (Span, bool) { return sm.Option("orders", "in", "method") }, Span{5, 15, 6}},
		{"generated id", func() (Span, bool) { return sm.Step("orders", "setbody-1") }, Span{6, 8, 7}},
		{"quoted URI", func() (Span, bool) { return sm.Step("orders", "https-1") }, Span{7, 9, 5}},
		{"quoted option", func() (Span, bool) { return sm.Option("orders", "https-1", "connection") }, Span{7, 38, 10}},
		{"branch step", func() (Span, bool) { return sm.Step("orders", "setbody-2") }, Span{10, 23, 7}},
		{"generated error handler", func() (Span, bool) { return sm.Step("orders", "error-1") }, Span{12, 3, 2}},
		{"error handler option", func() (Span, bool) { return sm.Option("orders", "error-1", "errorStep") }, Span{12, 12, 9}},
		{"named error handler", func() (Span, bool) { return sm.Step("orders", "named") }, Span{13, 3, 2}},
		{"error route step", func() (Span, bool) { return sm.Step("orders", "log-3") }, Span{13, 23, 3}},
		{"flow of an integration, id as option", func() (Span, bool) { return sm.Flow("bills") }, Span{17, 3, 4}},
		{"step of an integration", func() (Span, bool) { return sm.Step("bills", "done") }, Span{17, 35, 3}},
		{"declaration", func() (Span, bool) { return sm.Declaration("connection", "payments") }, Span{2, 1, 10}},
	} {
		got, ok := tc.got()
		if !ok || got != tc.want {
			t.Errorf("%s: %v %v, want %v", tc.what, got, ok, tc.want)
		}
	}
	if _, ok := sm.Step("orders", "nope"); ok {
		t.Error("an unknown step is mapped")
	}
	var none *SourceMap
	if _, ok := none.Step("orders", "in"); ok {
		t.Error("a nil map maps")
	}

	// DIL JSON has no map.
	if _, sm, err := DocumentWithMap("x.json", "x.json", data); err != nil || sm != nil {
		t.Errorf("JSON: %v %v", sm, err)
	}
	if _, sm, err := DocumentWithMap("x.dil", "x.dil", []byte(mapped)); err != nil || sm == nil {
		t.Errorf("text: %v %v", sm, err)
	}
}

func TestMaskedLine(t *testing.T) {
	src := "\xef\xbb\xbfflow f {\n" + // 1
		"  rest(path: \"/secret\", password: 'p\\'w') as in # token=abc\n" + // 2
		"    -> https://user:pw@host/x(body: `line one\n" + // 3
		"still raw`, n: 3) -> log\r\n" + // 4
		"  \t-> sftp(x: \"\")\n" + // 5
		"}" // 6
	for _, tc := range []struct {
		line int
		want string
	}{
		{1, "flow f {"},
		{2, `  rest(path: "…", password: '…') as in # …`},
		{3, "    -> …(body: `…"},
		{4, "…`, n: 3) -> log"},
		{5, "  \t-> sftp(x: \"\")"},
		{6, "}"},
	} {
		got, cols, ok := MaskedLine([]byte(src), tc.line)
		if !ok || got != tc.want {
			t.Errorf("line %d: %q, want %q", tc.line, got, tc.want)
		}
		for _, secret := range []string{"secret", "p'w", "pw", "user", "token", "line one", "still raw"} {
			if strings.Contains(got, secret) {
				t.Errorf("line %d shows %q: %q", tc.line, secret, got)
			}
		}
		if len(cols) == 0 || cols[len(cols)-1] != len([]rune(got))+1 {
			t.Errorf("line %d: cols %v end at the wrong column", tc.line, cols)
		}
	}
	// Columns after masked text move with it; masked text maps to its mark.
	_, cols, _ := MaskedLine([]byte(src), 2)
	line := []rune(`  rest(path: "/secret", password: 'p\'w') as in # token=abc`)
	at := func(sub string) int { return strings.Index(string(line), sub) + 1 } // ASCII line: bytes are columns
	masked := []rune(`  rest(path: "…", password: '…') as in # …`)
	if c := cols[at("password")-1]; string(masked[c-1:c-1+8]) != "password" {
		t.Errorf("password maps to column %d", c)
	}
	if c := cols[at("ecret")-1]; string(masked[c-1]) != Masked {
		t.Errorf("inside a string maps to column %d", c)
	}
	if _, _, ok := MaskedLine([]byte(src), 7); ok {
		t.Error("line 7 exists")
	}
}
