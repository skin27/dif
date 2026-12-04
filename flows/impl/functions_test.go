package impl

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	flowdef "dif/flows/definition"
	"dif/internal/mapping"
	stepdef "dif/steps/definition"
)

func TestProcessorMarkers(t *testing.T) {
	marker := map[string]any{"$param": "x"}
	v, e := walkOptions(map[string]any{"nested": []any{marker, map[string]any{"$literal": marker}}}, map[string]any{"x": true}, 0)
	if e != nil {
		t.Fatal(e)
	}
	encoded, _ := json.Marshal(v)
	if string(encoded) != `{"nested":[true,{"$param":"x"}]}` {
		t.Fatal(string(encoded))
	}
	if _, e = walkOptions(marker, map[string]any{}, 0); e == nil {
		t.Fatal("unknown parameter")
	}
	var nested any = marker
	for i := 0; i < 130; i++ {
		nested = []any{nested}
	}
	if _, e = walkOptions(nested, map[string]any{"x": 1}, 0); e == nil {
		t.Fatal("option depth not bounded")
	}
}
func TestFunctionCycleAndDepthDiagnostics(t *testing.T) {
	for _, src := range []string{
		`{"dil":{"core":{"functions":{"function":[{"name":"a","parameters":[],"returns":"any","language":"difmap/1","expression":"function(\"b\")"},{"name":"b","parameters":[],"returns":"any","language":"difmap/1","expression":"function(\"a\")"}]}}}}`,
		`{"dil":{"core":{"functions":{"function":{"name":"a","parameters":[],"returns":"any","language":"difmap/1","expression":"if (false) function(\"a\") else 1"}}}}}`,
	} {
		d, e := DecodeDocument([]byte(src))
		if e != nil {
			t.Fatal(e)
		}
		d.BindScope("lib.json", nil)
		e = d.PrepareFunctions(context.Background(), mapping.Limits{})
		if e == nil || !strings.Contains(e.Error(), "function cycle:") || !strings.Contains(e.Error(), "lib.json:a") {
			t.Fatal(e)
		}
	}
	src := `{"dil":{"core":{"functions":{"function":[{"name":"b","parameters":[],"returns":"number","language":"difmap/1","expression":"1"},{"name":"a","parameters":[],"returns":"number","language":"difmap/1","expression":"function(\"b\")"}]}}}}`
	d, e := DecodeDocument([]byte(src))
	if e != nil {
		t.Fatal(e)
	}
	if e = d.PrepareFunctions(context.Background(), mapping.Limits{CallDepth: 1}); e == nil {
		t.Fatal("cached callee bypassed depth")
	}
}
func FuzzProcessorBinding(f *testing.F) {
	f.Add(`{"x":{"$param":"x"}}`)
	f.Add(`{"x":{"$literal":{"$param":"x"}}}`)
	f.Fuzz(func(t *testing.T, src string) {
		if len(src) > 4096 {
			return
		}
		var v any
		if json.Unmarshal([]byte(src), &v) != nil {
			return
		}
		_, _ = walkOptions(v, map[string]any{"x": 1}, 0)
	})
}

func TestProcessorOptionsAreDecodedOnce(t *testing.T) {
	src := `{"dil":{"core":{"processors":{"processor":{"name":"set","parameters":[],"action":{"uri":"settenantvariable","options":{"name":"example","value":"UVE9PQ=="}}}}},"integrations":{"integration":{"flows":{"flow":{"id":"decode-once","steps":{"step":[{"id":"in","type":"source","uri":"message","links":{"link":{"id":"1","bound":"out"}}},{"id":"action","type":"action","uri":"processor:set","links":{"link":[{"id":"1","bound":"in"},{"id":"2","bound":"out"}]}},{"id":"out","type":"sink","uri":"passthrough","links":{"link":{"id":"2","bound":"in"}}}]}}}}}}}`
	var got any
	_, e := Parse([]byte(src), Options{}, func(n *flowdef.Node) (stepdef.Processor, error) {
		if n.ID == "action" {
			got = n.Options["value"]
		}
		return nil, nil
	})
	if e != nil {
		t.Fatal(e)
	}
	if got != "QQ==" {
		t.Fatalf("option decoded twice: %v", got)
	}
}

// blockDoc is a document with the core given and a flow f: source a, the step
// given (a call of a processor) and sink c.
func blockDoc(core, call string) string {
	return `{"dil":{"core":` + core + `,"integrations":{"integration":{"flows":{"flow":{"id":"f","steps":{"step":[` +
		`{"id":"a","type":"source","uri":"message","links":{"link":{"id":"l1","bound":"out"}}},` + call + `,` +
		`{"id":"c","type":"sink","uri":"log","links":{"link":{"id":"l2","bound":"in"}}}]}}}}}}}`
}

// callOf is an action step with the id that calls the processor, between the
// links l1 and l2.
func callOf(id, processor, options string) string {
	return `{"id":"` + id + `","type":"action","uri":"processor:` + processor + `","options":` + options +
		`,"links":{"link":[{"id":"l1","bound":"in"},{"id":"l2","bound":"out"}]}}`
}

// intakeBlock is a processor of three steps: the second has no id, the third
// escapes a marker.
const intakeBlock = `{"name":"intake","parameters":[{"name":"channel","type":"string","default":"web"}],"steps":[` +
	`{"id":"check","uri":"jsonvalidator:ref:schema"},` +
	`{"uri":"setheader","options":{"name":"X-Channel","value":{"$param":"channel"}}},` +
	`{"id":"shape","uri":"setbody","options":{"language":"constant","expression":{"$literal":{"$param":"channel"}}}}]}`

const intakeCore = `{"resources":{"resource":{"name":"schema","content":"{}"}},"processors":{"processor":` + intakeBlock + `}}`

// expanded returns the steps of the only flow of the document after its
// processors are expanded, each as id(kind): its links.
func expanded(t *testing.T, doc string) ([]string, error) {
	t.Helper()
	d, err := DecodeDocument([]byte(doc))
	if err != nil {
		return nil, err
	}
	if err = d.PrepareFunctions(context.Background(), mapping.Limits{}); err != nil {
		return nil, err
	}
	exp, err := d.expandProcessors(d.doc.DIL.Integrations.Integration[0].Flows.Flow[0], nil)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, s := range exp.flow.Steps.Step {
		line := s.ID + "(" + s.Type + "):"
		for _, l := range s.Links.Link {
			line += " " + l.Bound + "=" + l.ID
		}
		out = append(out, line)
	}
	return out, nil
}

// A call of a processor with steps becomes those steps, <call>/<inner id> or
// <call>/<position>, in a chain that takes the place of the call.
func TestBlockExpandsIntoSteps(t *testing.T) {
	doc := blockDoc(intakeCore, callOf("intake", "intake", `{"arguments":{"channel":"shop"}}`))
	got, err := expanded(t, doc)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"a(source): out=l1",
		"intake/check(action): in=l1 out=@processor/intake/1",
		"intake/2(action): in=@processor/intake/1 out=@processor/intake/2",
		"intake/shape(action): in=@processor/intake/2 out=l2",
		"c(sink): in=l2",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("steps =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	nodes := map[string]*flowdef.Node{}
	f, err := Parse([]byte(doc), Options{}, func(n *flowdef.Node) (stepdef.Processor, error) {
		nodes[n.ID] = n
		return noop{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(path(f), " "); got != "source:a action:intake/check action:intake/2 action:intake/shape sink:c" {
		t.Errorf("path = %s", got)
	}
	check, stamp, shape := nodes["intake/check"], nodes["intake/2"], nodes["intake/shape"]
	if check.URI != "jsonvalidator" || check.Options["resource"] != "{}" {
		t.Errorf("check = %s %v, want the resource of the URI", check.URI, check.Options)
	}
	if stamp.URI != "setheader" || stamp.Options["value"] != "shop" || stamp.Options["name"] != "X-Channel" {
		t.Errorf("stamp = %s %v, want the argument of the call", stamp.URI, stamp.Options)
	}
	if literal, _ := shape.Options["expression"].(map[string]any); shape.URI != "setbody" || literal["$param"] != "channel" {
		t.Errorf("shape = %s %v, want the literal marker", shape.URI, shape.Options)
	}
	for id, n := range nodes {
		want := ""
		if strings.HasPrefix(id, "intake/") {
			want = "intake"
			if info, _ := n.Bindings["dif.internal.processorInfo"].(ProcessorInfo); info.Name != "intake" {
				t.Errorf("step %s: processor = %+v", id, info)
			}
		}
		if n.Block != want {
			t.Errorf("step %s: block = %q, want %q", id, n.Block, want)
		}
	}

	// A link id the flow already uses is not taken for a link of the block.
	taken := strings.ReplaceAll(doc, `"l2"`, `"@processor/intake/1"`)
	if got, err = expanded(t, taken); err != nil || got[1] != "intake/check(action): in=l1 out=@processor/intake/1_" {
		t.Errorf("steps = %v (%v), want another link id for the block", got, err)
	}
}

// The steps of a block are listed with the name of their step, never a path.
func TestBlockInfoAndChecks(t *testing.T) {
	core := `{"processors":{"processor":{"name":"send","parameters":[{"name":"c","type":"string"}],"steps":[` +
		`{"id":"call","uri":"https://example.com/private","options":{"httpMethod":{"$param":"c"}}},{"uri":"log"}]}}}`
	d, err := DecodeDocument([]byte(blockDoc(core, callOf("b", "send", `{"arguments":{"c":"POST"}}`))))
	if err != nil {
		t.Fatal(err)
	}
	d.BindScope("lib.json", nil)
	info := d.ProcessorInfo()
	if len(info) != 1 || len(info[0].Steps) != 2 || info[0].Steps[0] != (ProcessorStepInfo{ID: "call", Step: "https"}) || info[0].Steps[1] != (ProcessorStepInfo{ID: "2", Step: "log"}) {
		t.Fatalf("info = %+v", info)
	}
	checks, err := d.ProcessorChecks()
	if err != nil || len(checks) != 2 {
		t.Fatalf("checks = %+v (%v)", checks, err)
	}
	if c := checks[0]; c.Name != "send" || c.Step != "call" || c.Node.ID != "send/call" || c.Dynamic["httpMethod"] != "string" || c.Origin != "lib.json" {
		t.Errorf("check = %+v node %+v", c, c.Node)
	}
	if c := checks[1]; c.Step != "2" || c.Node.ID != "send/2" || c.Node.URI != "log" {
		t.Errorf("check = %+v node %+v", c, c.Node)
	}

	// The connection of a step of a block cannot be a parameter either.
	param := strings.Replace(core, `"httpMethod":{"$param":"c"}`, `"connection":{"$param":"c"}`, 1)
	if d, err = DecodeDocument([]byte(blockDoc(param, callOf("b", "send", `{}`)))); err != nil {
		t.Fatal(err)
	}
	if _, err = d.ProcessorChecks(); err == nil || !strings.Contains(err.Error(), `processor "send" step "call": option connection cannot be a parameter`) {
		t.Errorf("err = %v", err)
	}
}

// What the steps of a block refer to is that of the document that declares the
// block, also when a flow of another document calls it.
func TestBlockResolvesInItsDocument(t *testing.T) {
	ctx := context.Background()
	prepare := func(origin, src string, imports map[string]*Document) *Document {
		t.Helper()
		d, err := DecodeDocument([]byte(src))
		if err != nil {
			t.Fatal(err)
		}
		d.BindScopeWithKey(origin, origin, imports)
		for _, step := range []func(context.Context, mapping.Limits) error{d.PrepareFunctions, d.PrepareMappings, d.PrepareServices} {
			if err = step(ctx, mapping.Limits{}); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}
	lib := prepare("lib.json", `{"dil":{"core":{`+
		`"resources":{"resource":{"name":"schema","content":"{\"title\":\"library\"}"}},`+
		`"connections":`+partnerSftp+`,`+
		`"formats":{"format":{"name":"Text","mediaType":"text/plain"}},`+
		`"maps":{"map":{"name":"same","input":"Text","output":"Text","language":"identity"}},`+
		`"services":{"service":{"name":"Notify","exchangePattern":"InOnly","input":"Text"}},`+
		`"processors":{"processor":{"name":"all","parameters":[],"steps":[`+
		`{"id":"check","uri":"jsonvalidator:ref:schema"},`+
		`{"id":"send","uri":"sftp:/out","options":{"connection":"partner"}},`+
		`{"id":"map","uri":"mapper:same"},`+
		`{"id":"notify","uri":"service:Notify"}]}}}}}`, nil)
	// The caller has a resource of the same name, and none of the others.
	main := prepare("main.json", strings.Replace(
		blockDoc(`{"resources":{"resource":{"name":"schema","content":"{\"title\":\"caller\"}"}}}`, callOf("x", "lib:all", `{}`)),
		`{"dil":{`, `{"dil":{"imports":{"import":{"path":"lib.json","namespace":"lib"}},`, 1), map[string]*Document{"lib": lib})

	plans, err := main.Plans(map[string]*Document{"lib": lib})
	if err != nil {
		t.Fatal(err)
	}
	nodes := map[string]*flowdef.Node{}
	if _, err = plans[0].Build(Options{}, func(n *flowdef.Node) (stepdef.Processor, error) {
		nodes[n.ID] = n
		return noop{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := nodes["x/check"].Options["resource"]; got != `{"title":"library"}` {
		t.Errorf("resource = %v, want that of the library", got)
	}
	if c, _ := nodes["x/send"].Bindings[stepdef.ConnectionBinding].(*stepdef.Connection); c == nil || c.Name != "partner" {
		t.Errorf("connection = %+v, want that of the library", c)
	}
	if p, _ := nodes["x/map"].Bindings[mapping.BindingKey].(*mapping.Plan); nodes["x/map"].URI != "mapper" || p == nil {
		t.Errorf("map = %s %v, want the map of the library", nodes["x/map"].URI, nodes["x/map"].Bindings)
	}
	if sb, _ := nodes["x/notify"].Bindings[mapping.ServiceBindingKey].(*mapping.ServiceBinding); nodes["x/notify"].URI != "service" || sb == nil || sb.Name != "Notify" {
		t.Errorf("service = %s %v, want the service of the library", nodes["x/notify"].URI, nodes["x/notify"].Bindings)
	}
	// The call is the only reference of the flow: the names of the library are not its own.
	if refs := plans[0].References; len(refs) != 1 || refs[0] != (ReferenceInfo{Step: "x", Kind: "processor", Name: "lib:all"}) {
		t.Errorf("references = %+v", refs)
	}
}

func TestBlockInvalid(t *testing.T) {
	steps := func(n int) string {
		return strings.TrimSuffix(strings.Repeat(`{"uri":"log"},`, n), ",")
	}
	block := func(body string) string {
		return `{"processors":{"processor":{"name":"p","parameters":[{"name":"v","type":"string","default":"x"}],` + body + `}}}`
	}
	call := callOf("b", "p", `{}`)
	tests := []struct {
		name, doc, want string
	}{
		{"action and steps", blockDoc(block(`"action":{"uri":"log"},"steps":[`+steps(1)+`]`), call), "exactly one of action and steps"},
		{"neither action nor steps", blockDoc(`{"processors":{"processor":{"name":"p","parameters":[]}}}`, call), "exactly one of action and steps"},
		{"no steps", blockDoc(block(`"steps":[]`), call), "steps must have 1 to 32 steps"},
		{"too many steps", blockDoc(block(`"steps":[`+steps(maxProcessorSteps+1)+`]`), call), "steps must have 1 to 32 steps"},
		{"duplicate id", blockDoc(block(`"steps":[{"id":"s","uri":"log"},{"id":"s","uri":"log"}]`), call), `duplicate step id "s"`},
		{"id with a slash", blockDoc(block(`"steps":[{"id":"a/b","uri":"log"}]`), call), "a step id must match"},
		{"id that is a position", blockDoc(block(`"steps":[{"uri":"log"},{"id":"1","uri":"log"}]`), call), "a step id must match"},
		{"no uri", blockDoc(block(`"steps":[{"id":"s"}]`), call), "every step requires a non-nested action URI"},
		{"nested processor", blockDoc(block(`"steps":[{"uri":"log"},{"uri":"processor:p"}]`), call), "every step requires a non-nested action URI"},
		{"unknown field", blockDoc(block(`"steps":[{"uri":"log","type":"sink"}]`), call), "invalid processor declaration"},
		{"unknown parameter", blockDoc(block(`"steps":[{"uri":"log"},{"id":"s","uri":"setbody","options":{"expression":{"$param":"other"}}}]`), call), `processor "p" step "s": unknown parameter "other"`},
		{"expanded id in use", strings.Replace(blockDoc(block(`"steps":[{"id":"s","uri":"log"}]`), call), `"id":"c"`, `"id":"b/s"`, 1), `step id "b/s" is already used`},
		{"last step of a chain", strings.Replace(blockDoc(block(`"steps":[`+steps(2)+`]`), call), `"id":"b","type":"action"`, `"id":"b","type":"sink"`, 1), `processor "p" must be an action`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.doc), Options{}, newNoop)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want containing %q", err, tt.want)
			}
		})
	}
	if _, err := Parse([]byte(blockDoc(block(`"steps":[`+steps(maxProcessorSteps)+`]`), call)), Options{}, newNoop); err != nil {
		t.Errorf("%d steps: %v", maxProcessorSteps, err)
	}
}

// A processor of one action is as it was: its call keeps its id and its links,
// and is no block.
func TestProcessorActionFormUnchanged(t *testing.T) {
	core := `{"processors":{"processor":{"name":"text","parameters":[{"name":"value","type":"string","default":"Hello"}],` +
		`"action":{"uri":"setbody","options":{"language":"constant","expression":{"$param":"value"}}}}}}`
	doc := blockDoc(core, callOf("b", "text", `{"arguments":{"value":"Hi"}}`))
	got, err := expanded(t, doc)
	if err != nil {
		t.Fatal(err)
	}
	if want := "a(source): out=l1\nb(action): in=l1 out=l2\nc(sink): in=l2"; strings.Join(got, "\n") != want {
		t.Errorf("steps =\n%s\nwant\n%s", strings.Join(got, "\n"), want)
	}
	nodes, err := parseNodes(t, doc)
	if err != nil {
		t.Fatal(err)
	}
	b := nodes["b"]
	if b.URI != "setbody" || b.Options["expression"] != "Hi" || b.Block != "" || b.Kind != flowdef.Action {
		t.Errorf("b = %+v", b)
	}
	d, err := DecodeDocument([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if info := d.ProcessorInfo(); len(info) != 1 || info[0].Steps != nil {
		t.Errorf("info = %+v, want no steps for a processor of one action", info)
	}
	checks, err := d.ProcessorChecks()
	if err != nil || len(checks) != 1 || checks[0].Step != "" || checks[0].Node.ID != "text" {
		t.Errorf("checks = %+v (%v)", checks, err)
	}
}
