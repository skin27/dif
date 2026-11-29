package diagram

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dif/api"
)

var update = flag.Bool("update", false, "write the golden files of testdata instead of comparing with them")

// inspect returns the model of the program of the files, as describe has it.
func inspect(t *testing.T, sources ...api.ProgramSource) *api.ProgramInfo {
	t.Helper()
	p, err := api.PrepareProgram(context.Background(), sources, api.ProgramLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.CheckFlowLinks(nil); err != nil {
		t.Fatal(err)
	}
	return p.Info()
}

func files(paths ...string) []api.ProgramSource {
	var sources []api.ProgramSource
	for _, path := range paths {
		path = filepath.FromSlash("../../" + path)
		sources = append(sources, api.ProgramSource{Name: path, Path: path})
	}
	return sources
}

// directory returns the flow files of a directory, as the diagram command
// takes them.
func directory(t *testing.T, dir string) []api.ProgramSource {
	t.Helper()
	dir = filepath.FromSlash("../../" + dir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var sources []api.ProgramSource
	for _, e := range entries {
		if ext := filepath.Ext(e.Name()); ext == ".json" || ext == ".dil" {
			path := filepath.Join(dir, e.Name())
			sources = append(sources, api.ProgramSource{Name: path, Path: path, Discovered: true})
		}
	}
	return sources
}

func TestGolden(t *testing.T) {
	// The flows of the subscriptions example: orders, and three flows that
	// subscribe to its steps.
	subs := "testdata/reliable/subscriptions/"
	subscriptions := files(subs+"orders.dil", subs+"audit.dil", subs+"charge-alerts.dil", subs+"customer-totals.dil")
	for _, tc := range []struct {
		golden  string
		sources []api.ProgramSource
		format  string
		options Options
	}{
		{"hello.mmd", files("testdata/hello.dil"), FormatMermaid, Options{}},
		{"orders-catch.mmd", files("testdata/examples/orders-catch.dil"), FormatMermaid, Options{}},
		{"contentrouter.mmd", files("testdata/examples/contentrouter.json"), FormatMermaid, Options{}},
		{"interceptor.mmd", files("testdata/examples/interceptor.json"), FormatMermaid, Options{}},
		{"blocks.mmd", files("api/testdata/blocks/orders.dil"), FormatMermaid, Options{}},
		{"orders-steps.mmd", files("api/testdata/dil/orders.dil"), FormatMermaid, Options{Level: LevelStep}},
		{"orders-one-flow.mmd", files("api/testdata/dil/orders.dil"), FormatMermaid, Options{Flow: "place-order-provider"}},
		{"orders-flows.mmd", files("api/testdata/dil/orders.dil"), FormatMermaid, Options{Level: LevelFlow}},
		{"orders-steps.md", files("api/testdata/dil/orders.dil"), FormatMarkdown, Options{}},
		{"orders-flows.md", files("api/testdata/dil/orders.dil"), FormatMarkdown, Options{Level: LevelFlow}},
		{"channels-flows.mmd", directory(t, "testdata/examples/channels"), FormatMermaid, Options{Level: LevelFlow}},
		{"request-reply-flows.mmd", directory(t, "testdata/examples/request-reply"), FormatMermaid, Options{Level: LevelFlow}},
		{"subscriptions-flows.mmd", subscriptions, FormatMermaid, Options{Level: LevelFlow}},
		{"subscriptions-steps.mmd", subscriptions, FormatMermaid, Options{Level: LevelStep}},
	} {
		t.Run(tc.golden, func(t *testing.T) {
			info := inspect(t, tc.sources...)
			got, err := Render(info, tc.format, tc.options)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Warnings) > 0 {
				t.Fatalf("warnings: %v", got.Warnings)
			}
			if strings.Contains(got.Text, "\r") || !strings.HasSuffix(got.Text, "\n") {
				t.Fatalf("lines do not end with \\n only:\n%q", got.Text)
			}
			// The same model, read again, is the same text.
			again, err := Render(inspect(t, tc.sources...), tc.format, tc.options)
			if err != nil || again.Text != got.Text {
				t.Fatalf("not deterministic (%v):\n%s\n---\n%s", err, got.Text, again.Text)
			}
			path := filepath.Join("testdata", tc.golden)
			if *update {
				if err := os.WriteFile(path, []byte(got.Text), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run go test ./internal/diagram -update to write it)", err)
			}
			if w := strings.ReplaceAll(string(want), "\r\n", "\n"); got.Text != w {
				t.Fatalf("%s differs (-update writes it):\n--- got\n%s--- want\n%s", path, got.Text, w)
			}
		})
	}
}

// renderings returns info in every level and format, and every flow alone.
func renderings(t *testing.T, info *api.ProgramInfo) map[string]string {
	t.Helper()
	out := map[string]string{}
	add := func(name, format string, o Options) {
		r, err := Render(info, format, o)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out[name] = r.Text + strings.Join(r.Warnings, "\n")
	}
	for _, format := range []string{FormatMermaid, FormatMarkdown} {
		add(format+" step", format, Options{Level: LevelStep})
		add(format+" flow", format, Options{Level: LevelFlow})
		for _, f := range info.Flows {
			add(format+" step of "+f.Flow.ID, format, Options{Flow: f.Flow.ID})
		}
	}
	return out
}

// A chart shows names only. The literals of this program are what a flow must
// not give away: an expression, a condition, a path, a pattern, the address of
// a connection, a queue name and the place of the file.
func TestNoValuesLeak(t *testing.T) {
	const src = `connection payments {
  type: "https"
  url: "https://LEAK-HOST.example/LEAK_BASE"
}

flow orders {
  rest(method: "post", path: "/LEAK_REST_PATH") as in
    -> setbody(expression: "LEAK_EXPRESSION") as body
    -> https:/LEAK_URI_PATH(connection: "payments") as charge
         catch(maximumRedeliveries: 2, errorClass: "*LEAK_CATCH_CLASS") { queue:LEAK_FAILED_QUEUE }
    -> content as route {
         when simple "${header.kind} == 'LEAK_CONDITION'" -> queue:LEAK_QUEUE(delivery: "enqueue") as send
         otherwise -> topic:LEAK_TOPIC as publish
       }

  on error(errorClass: "*LEAK_CLASS", errorMessage: "LEAK_MESSAGE") as known { deadletter(deadLetterQueue: "LEAK_DEAD_QUEUE") as park }
  on error as fallback { passthrough as dropped }
}

flow worker {
  queue:LEAK_QUEUE as in
    -> setheader(name: "LEAK_HEADER", value: "LEAK_VALUE") as mark
    -> passthrough as out
}

flow listener {
  topic:LEAK_TOPIC as in
    -> passthrough as out
}
`
	info := inspect(t, api.ProgramSource{Name: filepath.Join("LEAK_DIRECTORY", "LEAK_FILE.dil"), Data: []byte(src)})
	if len(info.Flows) != 3 {
		t.Fatalf("flows: %d", len(info.Flows))
	}
	for name, text := range renderings(t, info) {
		if i := strings.Index(strings.ToUpper(text), "LEAK"); i >= 0 {
			t.Errorf("%s shows a value: %q", name, text[i:min(len(text), i+40)])
		}
		// The flows are linked by their channels, which have a kind and no name.
		if strings.Contains(name, "flow") && !strings.Contains(name, "step") {
			for _, link := range []string{`f_orders -->|"queue"| f_worker`, `f_orders -->|"topic"| f_listener`} {
				if !strings.Contains(text, link) {
					t.Errorf("%s: missing %s in:\n%s", name, link, text)
				}
			}
		}
		// The catch says by name what restricts it, never the pattern.
		if strings.Contains(name, "step") && !strings.Contains(name, "worker") && !strings.Contains(name, "listener") && !strings.Contains(text, `"catch: 2 redeliveries (errorClass)"`) {
			t.Errorf("%s does not name the match option of the catch:\n%s", name, text)
		}
	}
}

// program returns the model of one flow with the steps, each linked to the
// next: a model no file has to say, for ids DIL does not allow.
func program(ids ...string) *api.ProgramInfo {
	f := &api.FlowInfo{ID: "f", Name: "f"}
	for i, id := range ids {
		n := api.NodeInfo{ID: id, Kind: "action", Step: "passthrough"}
		if i == 0 {
			n.Kind = "source"
		}
		if i+1 < len(ids) {
			n.Links = []api.LinkInfo{{Target: ids[i+1]}}
		}
		f.Steps = append(f.Steps, n)
	}
	return &api.ProgramInfo{Flows: []api.ProgramFlowInfo{{Flow: f}}}
}

func mermaid(t *testing.T, info *api.ProgramInfo, o Options) Result {
	t.Helper()
	r, err := Mermaid(info, o)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestLabelsAreEscaped(t *testing.T) {
	info := program("in", "a\"b<c>|d#e`f&g%h", "line\nbreak\tand\x00control")
	info.Flows[0].Flow.Steps[1].Links[0].Rule = `when "x" | <y>`
	info.Flows[0].Flow.Steps[1].Links[0].Language = "sim`ple"
	got := mermaid(t, info, Options{}).Text
	want := `flowchart LR
  s_in(["in<br/>passthrough"])
  s_a_b_c__d_e_f_g_h["a#quot;b#lt;c#gt;#124;d#35;e#96;f#amp;g#37;h<br/>passthrough"]
  s_line_break_and_control["line break and control<br/>passthrough"]
  s_in --> s_a_b_c__d_e_f_g_h
  s_a_b_c__d_e_f_g_h -->|"when #quot;x#quot; #124; #lt;y#gt; sim#96;ple"| s_line_break_and_control
`
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}

	// The same id as the heading and in the chart of a Markdown page.
	info = program("in")
	info.Flows[0].Flow.ID = "a`b*c<d>[e]"
	md, err := Markdown(info, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if want := "## a\\`b\\*c\\<d\\>\\[e\\]\n\n```mermaid\nflowchart LR\n  s_in([\"in<br/>passthrough\"])\n```\n"; md.Text != want {
		t.Fatalf("got:\n%s\nwant:\n%s", md.Text, want)
	}
}

func TestLongLabelIsCut(t *testing.T) {
	long := strings.Repeat("é", 200)
	got := mermaid(t, program(long), Options{}).Text
	if want := `(["` + strings.Repeat("é", maxLabel) + `<br/>passthrough"])`; !strings.Contains(got, want) {
		t.Fatalf("label is not cut at %d characters:\n%s", maxLabel, got)
	}
}

func TestNodeIDs(t *testing.T) {
	// Ids that differ only in punctuation, an id that is the number of another,
	// and a word of Mermaid.
	got := mermaid(t, program("a-b", "a.b", "a_b_2", "a b", "end"), Options{}).Text
	for _, want := range []string{
		`  s_a_b(["a-b<br/>`, `  s_a_b_2["a.b<br/>`, `  s_a_b_2_2["a_b_2<br/>`, `  s_a_b_3["a b<br/>`, `  s_end["end<br/>`,
		"  s_a_b --> s_a_b_2\n", "  s_a_b_2 --> s_a_b_2_2\n", "  s_a_b_2_2 --> s_a_b_3\n", "  s_a_b_3 --> s_end\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	// In one chart of several flows the steps of each flow have ids of their own.
	info := program("in", "out")
	second := program("in", "out").Flows[0]
	second.Flow.ID = "g"
	info.Flows = append(info.Flows, second)
	got = mermaid(t, info, Options{}).Text
	want := `flowchart TB
  subgraph f_f["f"]
    direction LR
    f1_s_in(["in<br/>passthrough"])
    f1_s_out["out<br/>passthrough"]
    f1_s_in --> f1_s_out
  end
  subgraph f_g["g"]
    direction LR
    f2_s_in(["in<br/>passthrough"])
    f2_s_out["out<br/>passthrough"]
    f2_s_in --> f2_s_out
  end
`
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestCatchOfStepAndHandlers(t *testing.T) {
	info := program("in", "work", "out")
	f := info.Flows[0].Flow
	f.Steps = append(f.Steps, api.NodeInfo{ID: "park", Kind: "sink", Step: "deadletter"})
	f.ErrorHandlers = []api.ErrorInfo{
		{ID: "retry", Step: "work", Redeliveries: 1, Matches: []string{"errorStep", "errorClass", "errorMessage"}, Target: "park"},
		{ID: "ignore", Step: "out", Matches: []string{"errorStep"}},
		{ID: "typed", Matches: []string{"errorClass"}, Redeliveries: 5},
	}
	got := mermaid(t, info, Options{}).Text
	want := `flowchart LR
  s_in(["in<br/>passthrough"])
  s_work["work<br/>passthrough"]
  s_out["out<br/>passthrough"]
  s_park[["park<br/>deadletter"]]
  e_ignore{{"catch<br/>ignore"}}
  e_typed{{"on error<br/>typed"}}
  s_in --> s_work
  s_work --> s_out
  s_work -.->|"catch: 1 redelivery (errorClass, errorMessage)"| s_park
  s_out -.->|"catch"| e_ignore
`
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestFlowLevel(t *testing.T) {
	info := &api.ProgramInfo{}
	for _, f := range []api.FlowInfo{
		{ID: "in", Name: "Inbound", Integration: "shop"},
		{ID: "alone", Name: "alone"},
		{ID: "mid", Integration: "shop"},
		{ID: "out", Name: "Outbound", Integration: "back office"},
	} {
		info.Flows = append(info.Flows, api.ProgramFlowInfo{Flow: &f})
	}
	info.Links = []api.FlowLinkInfo{
		{From: "in", Step: "a", To: "mid", Kind: "flowlink"},
		{From: "in", Step: "b", To: "mid", Kind: "flowlink"}, // the same link from another step: drawn once
		{From: "mid", Step: "c", To: "out", Kind: "service", Service: "Ship"},
		{From: "mid", To: "out", Kind: "event"},
		{From: "mid", To: "gone", Kind: "flowlink"}, // to a flow that is not of the program
	}
	got := mermaid(t, info, Options{Level: LevelFlow}).Text
	want := `flowchart LR
  subgraph g_shop["shop"]
    f_in(["in<br/>Inbound<br/>inbound"])
    f_mid["mid<br/>mediation"]
  end
  f_alone["alone"]
  subgraph g_back_office["back office"]
    f_out[["out<br/>Outbound<br/>outbound"]]
  end
  f_in -->|"flowlink"| f_mid
  f_mid -->|"service Ship"| f_out
  f_mid -->|"event"| f_out
`
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// A chart above what Mermaid draws by default is whole, with a warning.
func TestLargeChartWarns(t *testing.T) {
	ids := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("step-%d", i)
		}
		return out
	}
	if r := mermaid(t, program(ids(maxEdges+1)...), Options{}); len(r.Warnings) != 0 {
		t.Fatalf("%d links: %v", maxEdges, r.Warnings)
	}
	r := mermaid(t, program(ids(maxEdges+2)...), Options{})
	if len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "501 links") || !strings.Contains(r.Warnings[0], "--flow, --level flow or --format markdown") {
		t.Fatalf("warnings: %v", r.Warnings)
	}
	if !strings.Contains(r.Text, "s_step_500 --> s_step_501\n") {
		t.Fatal("the chart is cut")
	}
	r = mermaid(t, program(ids(2000)...), Options{})
	if len(r.Warnings) != 2 || !strings.Contains(r.Warnings[1], "characters") || !strings.HasSuffix(r.Text, "s_step_1998 --> s_step_1999\n") {
		t.Fatalf("warnings: %v", r.Warnings)
	}
	md, err := Markdown(program(ids(maxEdges+2)...), Options{})
	if err != nil || len(md.Warnings) != 1 || !strings.HasPrefix(md.Warnings[0], "flow f: ") {
		t.Fatalf("markdown warnings: %v (%v)", md.Warnings, err)
	}
}

func TestSelectionErrors(t *testing.T) {
	info := inspect(t, files("api/testdata/dil/orders.dil")...)
	for _, tc := range []struct {
		format  string
		options Options
		want    string
	}{
		{FormatMermaid, Options{Flow: "nope"}, `flow "nope" not found; the flows are: submit-order, submit-out-of-stock, place-order-provider, record-audit-provider`},
		{FormatMarkdown, Options{Flow: "nope"}, `flow "nope" not found`},
		{FormatMermaid, Options{Level: LevelFlow, Flow: "submit-order"}, "a flow cannot be selected at the flow level"},
		{FormatMarkdown, Options{Level: LevelFlow, Flow: "submit-order"}, "a flow cannot be selected at the flow level"},
		{FormatMermaid, Options{Level: "block"}, "level must be step or flow"},
		{"svg", Options{}, "format must be mermaid or markdown"},
	} {
		_, err := Render(info, tc.format, tc.options)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %+v: error %v, want %q", tc.format, tc.options, err, tc.want)
		}
	}
	if _, err := Mermaid(&api.ProgramInfo{}, Options{}); err == nil {
		t.Error("a program without flows is drawn")
	}
}
