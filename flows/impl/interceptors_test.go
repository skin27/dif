package impl

import (
	"strings"
	"testing"

	flowdef "dif/flows/definition"
	stepdef "dif/steps/definition"
)

// interceptedFlow is a flow named orders: source a, action x (setbody), sink b
// (log) and an error step e whose route is the sink h, in a document whose
// core is given.
func interceptedFlow(core string) string {
	return `{"dil":{"core":` + core + `,"integrations":{"integration":{"flows":{"flow":{"id":"f","name":"orders","steps":{"step":[` +
		`{"id":"a","type":"source","links":{"link":{"id":"x","bound":"out"}}},` +
		`{"id":"x","type":"action","uri":"setbody","links":{"link":[{"id":"x","bound":"in"},{"id":"b","bound":"out"}]}},` +
		`{"id":"b","type":"sink","uri":"log","links":{"link":{"id":"b","bound":"in"}}},` +
		`{"id":"e","type":"error","uri":"failedexchange","links":{"link":{"id":"h","bound":"out"}}},` +
		`{"id":"h","type":"sink","uri":"log","links":{"link":{"id":"h","bound":"in"}}}` +
		`]}}}}}}}`
}

// interceptors wraps interceptor declarations in a core.
func interceptors(declarations ...string) string {
	return `{"interceptors":{"interceptor":[` + strings.Join(declarations, ",") + `]}}`
}

const audit = `{"name":"audit","action":{"uri":"log","options":{"showBody":true}}`

// route lists the main path of the flow from the source, as kind:id.
func route(t *testing.T, core string) (string, *flowdef.Flow) {
	t.Helper()
	f, err := Parse([]byte(interceptedFlow(core)), Options{}, newNoop)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for n := f.Source; n != nil; {
		ids = append(ids, n.Kind+":"+n.ID)
		if len(n.Next) == 0 {
			break
		}
		n = n.Next[0]
	}
	return strings.Join(ids, " "), f
}

func TestWeaveBeforeEveryStep(t *testing.T) {
	got, f := route(t, interceptors(audit+`}`))
	want := "source:a router:intercept:audit:x action:x router:intercept:audit:b sink:b"
	if got != want {
		t.Errorf("path = %q\nwant   %q", got, want)
	}

	// The router passes the message on to the step and taps a copy to the action.
	r := f.Source.Next[0]
	if r.URI != "wiretap" || len(r.Next) != 2 || r.Next[0].ID != "x" || r.Next[1].ID != "intercept:audit:x:action" {
		t.Fatalf("router = %+v", r)
	}
	if r.Links[0].Rule != "" || r.Links[1].Rule != "wiretap" {
		t.Errorf("links = %+v, want the tap to have the rule wiretap", r.Links)
	}
	tap := r.Next[1]
	if tap.Kind != flowdef.Sink || tap.URI != "log" || tap.Options["showBody"] != true || len(tap.Next) != 0 {
		t.Errorf("tap = %+v, want the log sink with the options of the declaration", tap)
	}
	// The error route is not intercepted.
	if h := f.Error.Route; h.ID != "h" || h.Kind != flowdef.Sink {
		t.Errorf("error route = %+v, want the flow's own step", h)
	}
}

func TestWeavePointcuts(t *testing.T) {
	tests := []struct {
		name, declaration, want string
	}{
		{"steps by id", audit + `,"pointcut":{"steps":["x"]}}`, "source:a router:intercept:audit:x action:x sink:b"},
		{"steps by pattern", audit + `,"pointcut":{"steps":"?"}}`, "source:a router:intercept:audit:x action:x router:intercept:audit:b sink:b"},
		{"uris by scheme", audit + `,"pointcut":{"uris":["log"]}}`, "source:a action:x router:intercept:audit:b sink:b"},
		{"kinds", audit + `,"pointcut":{"kinds":["sink"]}}`, "source:a action:x router:intercept:audit:b sink:b"},
		{"kind and step", audit + `,"pointcut":{"kinds":["sink"],"steps":["x"]}}`, "source:a action:x sink:b"},
		{"flow by name", audit + `,"pointcut":{"flows":["ord*"],"steps":["x"]}}`, "source:a router:intercept:audit:x action:x sink:b"},
		{"flow by id", audit + `,"pointcut":{"flows":["f"],"steps":["x"]}}`, "source:a router:intercept:audit:x action:x sink:b"},
		{"another flow", audit + `,"pointcut":{"flows":["other*"]}}`, "source:a action:x sink:b"},
		{"entry", `{"name":"audit","at":"entry","action":{"uri":"log"}}`, "source:a router:intercept:audit:x action:x sink:b"},
		{"entry of another flow", `{"name":"audit","at":"entry","pointcut":{"flows":["other"]},"action":{"uri":"log"}}`, "source:a action:x sink:b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, _ := route(t, interceptors(tt.declaration)); got != tt.want {
				t.Errorf("path = %q\nwant   %q", got, tt.want)
			}
		})
	}
}

// Several interceptors on a step run in the order they are declared, and an
// interceptor does not intercept the steps another one added.
func TestWeaveSeveralInterceptors(t *testing.T) {
	got, _ := route(t, interceptors(
		`{"name":"first","action":{"uri":"log"},"pointcut":{"steps":["x"]}}`,
		`{"name":"second","action":{"uri":"log"}}`,
	))
	want := "source:a router:intercept:first:x router:intercept:second:x action:x router:intercept:second:b sink:b"
	if got != want {
		t.Errorf("path = %q\nwant   %q", got, want)
	}
}

func TestWeaveWithoutInterceptors(t *testing.T) {
	got, _ := route(t, `{}`)
	if got != "source:a action:x sink:b" {
		t.Errorf("path = %q, want the flow as it is", got)
	}
}

// The action of an interceptor may be a reusable processor.
func TestWeaveReusableProcessor(t *testing.T) {
	core := `{"processors":{"processor":{"name":"note","parameters":[{"name":"text","type":"string","default":"seen"}],` +
		`"action":{"uri":"setbody","options":{"language":"constant","expression":{"$param":"text"}}}}},` +
		`"interceptors":{"interceptor":{"name":"audit","pointcut":{"steps":["x"]},"action":{"uri":"processor:note","options":{"arguments":{"text":"tapped"}}}}}}`
	_, f := route(t, core)
	tap := f.Source.Next[0].Next[1]
	if tap.URI != "setbody" || tap.Options["expression"] != "tapped" || tap.Kind != flowdef.Sink {
		t.Errorf("tap = %+v, want the setbody processor with its argument", tap)
	}
}

func TestInterceptorsInvalid(t *testing.T) {
	tests := []struct {
		name, core, want string
	}{
		{"no name", interceptors(`{"action":{"uri":"log"}}`), "interceptor requires a name"},
		{"name with a colon", interceptors(`{"name":"a:b","action":{"uri":"log"}}`), "interceptor requires a name"},
		{"twice", interceptors(audit+`}`, audit+`}`), `interceptor "audit": declared twice`},
		{"unknown field", interceptors(audit + `,"when":"always"}`), "invalid interceptor declaration"},
		{"bad at", interceptors(audit + `,"at":"around"}`), `interceptor "audit": at must be before, entry, after or onError`},
		{"entry with steps", interceptors(`{"name":"audit","at":"entry","pointcut":{"steps":["x"]},"action":{"uri":"log"}}`), "at entry selects no steps"},
		{"bad kind", interceptors(audit + `,"pointcut":{"kinds":["source"]}}`), "pointcut kinds are action, router or sink"},
		{"empty pattern", interceptors(audit + `,"pointcut":{"steps":[""]}}`), "pointcut steps:"},
		{"no action", interceptors(`{"name":"audit"}`), "requires an action with a URI"},
		{"unused but invalid", interceptors(audit + `,"at":"around","pointcut":{"flows":["other"]}}`), "at must be before, entry, after or onError"},
		{"bad mode", interceptors(audit + `,"mode":"mutate"}`), "mode must be observe, transform or guard"},
		{"bad scope", interceptors(audit + `,"scope":"global"}`), "scope must be document or program"},
		{"onError transform", interceptors(audit + `,"at":"onError","mode":"transform"}`), "at onError only supports observe mode"},
		{"onError guard", interceptors(`{"name":"g","at":"onError","mode":"guard","condition":{"expression":"true"}}`), "at onError only supports observe mode"},
		{"after guard", interceptors(`{"name":"g","at":"after","mode":"guard","condition":{"expression":"true"}}`), "guard mode only supports at before or entry"},
		{"after router kind", interceptors(audit + `,"at":"after","pointcut":{"kinds":["router"]}}`), "at after cannot select router steps"},
		{"condition on observe", interceptors(audit + `,"condition":{"expression":"true"}}`), "condition is only supported in guard mode"},
		{"condition on transform", interceptors(audit + `,"mode":"transform","condition":{"expression":"true"}}`), "condition is only supported in guard mode"},
		{"onDeny on observe", interceptors(audit + `,"onDeny":{"message":"nope"}}`), "onDeny is only supported in guard mode"},
		{"guard without condition or action", interceptors(`{"name":"g","mode":"guard"}`), "guard mode requires a condition or an action"},
		{"guard bad condition lang", interceptors(`{"name":"g","mode":"guard","condition":{"language":"sql","expression":"1=1"}}`), "condition language must be simple, xpath or jsonpath"},
		{"guard empty condition expr", interceptors(`{"name":"g","mode":"guard","condition":{"expression":"  "}}`), "condition requires an expression"},
		{"guard empty action uri", interceptors(`{"name":"g","mode":"guard","action":{}}`), "requires an action with a URI"},
		{"guard unknown condition field", interceptors(`{"name":"g","mode":"guard","condition":{"expression":"true","extra":1}}`), "invalid interceptor declaration"},
		{"guard unknown onDeny field", interceptors(`{"name":"g","mode":"guard","condition":{"expression":"true"},"onDeny":{"code":403}}`), "invalid interceptor declaration"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(interceptedFlow(tt.core)), Options{}, newNoop)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want containing %q", err, tt.want)
			}
		})
	}
}

// An id of the flow that an interceptor would take is reported.
func TestWeaveIdCollision(t *testing.T) {
	data := strings.Replace(interceptedFlow(interceptors(audit+`}`)), `"id":"h","type":"sink"`, `"id":"intercept:audit:x","type":"sink"`, 1)
	data = strings.Replace(data, `"link":{"id":"h","bound":"out"}`, `"link":{"id":"intercept:audit:x","bound":"out"}`, 1)
	data = strings.Replace(data, `"link":{"id":"h","bound":"in"}`, `"link":{"id":"intercept:audit:x","bound":"in"}`, 1)
	if _, err := Parse([]byte(data), Options{}, newNoop); err == nil || !strings.Contains(err.Error(), `interceptor "audit": id "intercept:audit:x" is already used`) {
		t.Errorf("err = %v, want the collision", err)
	}
}

func TestWeaveTransformGuardAfterOnError(t *testing.T) {
	t.Run("transform before and entry", func(t *testing.T) {
		got, _ := route(t, interceptors(
			`{"name":"en","at":"entry","mode":"transform","action":{"uri":"setheader","options":{"name":"a","value":"1"}}}`,
			`{"name":"tr","at":"before","mode":"transform","pointcut":{"steps":["b"]},"action":{"uri":"setheader","options":{"name":"b","value":"2"}}}`,
		))
		want := "source:a action:intercept:en:x action:x action:intercept:tr:b sink:b"
		if got != want {
			t.Errorf("path = %q\nwant   %q", got, want)
		}
	})

	t.Run("guard condition only, action only, and both", func(t *testing.T) {
		got, f := route(t, interceptors(
			`{"name":"g1","at":"entry","mode":"guard","condition":{"language":"simple","expression":"${header.ok} == '1'"},"onDeny":{"message":"denied"}}`,
			`{"name":"g2","mode":"guard","pointcut":{"steps":["x"]},"action":{"uri":"simplevalidator","options":{"expression":"true"}}}`,
			`{"name":"g3","mode":"guard","pointcut":{"steps":["b"]},"condition":{"expression":"true"},"action":{"uri":"log"}}`,
		))
		want := "source:a action:intercept:g1:x action:intercept:g2:x action:x action:intercept:g3:b action:intercept:g3:b:action sink:b"
		if got != want {
			t.Errorf("path = %q\nwant   %q", got, want)
		}
		g1 := f.Source.Next[0]
		if g1.URI != "guard" || g1.Options["language"] != "simple" || g1.Options["message"] != "denied" || g1.Options["interceptor"] != "g1" || g1.Options["targetStep"] != "x" {
			t.Errorf("g1 = %+v", g1)
		}
	})

	t.Run("after observe and transform on action and sink in declaration order", func(t *testing.T) {
		got, f := route(t, interceptors(
			`{"name":"o1","at":"after","pointcut":{"steps":["b"]},"action":{"uri":"log"}}`,
			`{"name":"t1","at":"after","mode":"transform","pointcut":{"steps":["b"]},"action":{"uri":"setheader","options":{"name":"h1","value":"1"}}}`,
			`{"name":"o2","at":"after","pointcut":{"steps":["b"]},"action":{"uri":"log"}}`,
			`{"name":"t2","at":"after","mode":"transform","pointcut":{"steps":["b"]},"action":{"uri":"setheader","options":{"name":"h2","value":"2"}}}`,
		))
		want := "source:a action:x sink:b action:intercept:t1:b sink:intercept:t2:b"
		if got != want {
			t.Errorf("path = %q\nwant   %q", got, want)
		}
		b := f.Source.Next[0].Next[0]
		if !b.Measure || len(b.After) != 1 || b.After[0].ID != "intercept:o1:b" {
			t.Errorf("b = measure:%v after:%+v", b.Measure, b.After)
		}
		t1 := b.Next[0]
		if t1.Measure || len(t1.After) != 1 || t1.After[0].ID != "intercept:o2:b" {
			t.Errorf("t1 = measure:%v after:%+v", t1.Measure, t1.After)
		}
	})

	t.Run("after omits router when kinds unspecified", func(t *testing.T) {
		doc := `{"dil":{"core":` + interceptors(`{"name":"aft","at":"after","action":{"uri":"log"}}`) +
			`,"integrations":{"integration":{"flows":{"flow":{"id":"f","steps":{"step":[` +
			`{"id":"s","type":"source","links":{"link":{"id":"r","bound":"out"}}},` +
			`{"id":"r","type":"router","uri":"content","links":{"link":[{"id":"r","bound":"in"},{"id":"b","bound":"out"}]}},` +
			`{"id":"b","type":"sink","uri":"log","links":{"link":{"id":"b","bound":"in"}}}` +
			`]}}}}}}}`
		f, err := Parse([]byte(doc), Options{}, newNoop)
		if err != nil {
			t.Fatal(err)
		}
		r := f.Source.Next[0]
		if r.Measure || len(r.After) != 0 {
			t.Errorf("router should not be matched by after: measure=%v after=%v", r.Measure, r.After)
		}
		b := r.Next[0]
		if !b.Measure || len(b.After) != 1 || b.After[0].ID != "intercept:aft:b" {
			t.Errorf("sink should be matched by after: measure=%v after=%v", b.Measure, b.After)
		}
	})

	t.Run("onError attaches to matched nodes", func(t *testing.T) {
		_, f := route(t, interceptors(`{"name":"errlog","at":"onError","pointcut":{"steps":["x"]},"action":{"uri":"log"}}`))
		x := f.Source.Next[0]
		if len(x.OnError) != 1 || x.OnError[0].ID != "intercept:errlog:x" || x.OnError[0].Kind != flowdef.Sink {
			t.Errorf("x.OnError = %+v", x.OnError)
		}
		b := x.Next[0]
		if len(b.OnError) != 0 {
			t.Errorf("b.OnError = %+v, want none", b.OnError)
		}
	})
}

// Interceptors select a block by its call: advice before it lands before its
// first step, advice after it after its last step, and each of its steps gets
// an onError observer of its own.
func TestWeaveAroundBlock(t *testing.T) {
	core := func(declarations ...string) string {
		return `{"processors":{"processor":` + intakeBlock + `},"resources":{"resource":{"name":"schema","content":"{}"}},` +
			`"interceptors":{"interceptor":[` + strings.Join(declarations, ",") + `]}}`
	}
	build := func(t *testing.T, declarations ...string) (string, map[string]*flowdef.Node) {
		t.Helper()
		nodes := map[string]*flowdef.Node{}
		f, err := Parse([]byte(blockDoc(core(declarations...), callOf("intake", "intake", `{}`))), Options{}, func(n *flowdef.Node) (stepdef.Processor, error) {
			nodes[n.ID] = n
			return noop{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(path(f), " "), nodes
	}

	t.Run("before and after transform", func(t *testing.T) {
		got, nodes := build(t,
			`{"name":"pre","mode":"transform","pointcut":{"steps":["intake"]},"action":{"uri":"log"}}`,
			`{"name":"post","at":"after","mode":"transform","pointcut":{"uris":["processor"]},"action":{"uri":"log"}}`)
		want := "source:a action:intercept:pre:intake action:intake/check action:intake/2 action:intake/shape action:intercept:post:intake sink:c"
		if got != want {
			t.Errorf("path = %q\nwant   %q", got, want)
		}
		// Only the last step is measured: the engine times the block from its first.
		if nodes["intake/check"].Measure || nodes["intake/2"].Measure || !nodes["intake/shape"].Measure {
			t.Errorf("measure = %v %v %v, want only the last step", nodes["intake/check"].Measure, nodes["intake/2"].Measure, nodes["intake/shape"].Measure)
		}
	})

	t.Run("before and after observe", func(t *testing.T) {
		got, nodes := build(t,
			`{"name":"pre","pointcut":{"steps":["intake"]},"action":{"uri":"log"}}`,
			`{"name":"post","at":"after","pointcut":{"steps":["intake"]},"action":{"uri":"log"}}`)
		want := "source:a router:intercept:pre:intake action:intake/check action:intake/2 action:intake/shape sink:c"
		if got != want {
			t.Errorf("path = %q\nwant   %q", got, want)
		}
		last := nodes["intake/shape"]
		if len(last.After) != 1 || last.After[0].ID != "intercept:post:intake" || len(nodes["intake/check"].After)+len(nodes["intake/2"].After) != 0 {
			t.Errorf("after = %v, want one observer after the last step only", last.After)
		}
	})

	t.Run("onError", func(t *testing.T) {
		_, nodes := build(t,
			`{"name":"errlog","at":"onError","pointcut":{"steps":["intake"]},"action":{"uri":"log"}}`,
			`{"name":"second","at":"onError","pointcut":{"steps":["intake"]},"action":{"uri":"log"}}`)
		for _, id := range []string{"intake/check", "intake/2", "intake/shape"} {
			n := nodes[id]
			if len(n.OnError) != 2 || n.OnError[0].ID != "intercept:errlog:"+id || n.OnError[1].ID != "intercept:second:"+id || n.OnError[0].Kind != flowdef.Sink {
				t.Errorf("step %s: onError = %v, want an observer of each interceptor for the step", id, n.OnError)
			}
		}
		if nodes["intercept:errlog:intake"] != nil {
			t.Errorf("an observer was made for the call, which is no step")
		}
	})

	// The action of an interceptor may be a block: its last step ends the tap.
	t.Run("a block as the action", func(t *testing.T) {
		_, f := route(t, `{"processors":{"processor":`+intakeBlock+`},"resources":{"resource":{"name":"schema","content":"{}"}},`+
			`"interceptors":{"interceptor":{"name":"audit","pointcut":{"steps":["x"]},"action":{"uri":"processor:intake"}}}}`)
		var ids []string
		for n := f.Source.Next[0].Next[1]; n != nil; {
			ids = append(ids, n.Kind+":"+n.ID+"("+n.Block+")")
			if len(n.Next) == 0 {
				break
			}
			n = n.Next[0]
		}
		want := "action:intercept:audit:x:action/check(intercept:audit:x:action) action:intercept:audit:x:action/2(intercept:audit:x:action) sink:intercept:audit:x:action/shape(intercept:audit:x:action)"
		if got := strings.Join(ids, " "); got != want {
			t.Errorf("tap = %q\nwant  %q", got, want)
		}
	})

	// A pointcut does not see the steps of a block, only its call.
	t.Run("steps of the block are not selected", func(t *testing.T) {
		got, _ := build(t,
			`{"name":"inner","mode":"transform","pointcut":{"steps":["intake/*"]},"action":{"uri":"log"}}`,
			`{"name":"scheme","mode":"transform","pointcut":{"uris":["setheader"]},"action":{"uri":"log"}}`)
		if want := "source:a action:intake/check action:intake/2 action:intake/shape sink:c"; got != want {
			t.Errorf("path = %q\nwant   %q", got, want)
		}
	})
}
