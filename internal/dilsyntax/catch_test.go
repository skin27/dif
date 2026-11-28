package dilsyntax

import (
	"reflect"
	"strings"
	"testing"
)

const ordersWithCatch = `connection payments { type: "https", url: "https://payments.example/v1" }

flow orders {
  rest(method: "post", path: "/orders") as in
    -> https:/charge(connection: "payments") as charge
         catch(maximumRedeliveries: 3, redeliveryDelay: 500) { queue:failed-charges }
    -> queue:orders

  on error as fallback { deadletter }
}
`

// stepList returns "id type" of the steps of the first flow, and the options
// of its error steps by id.
func stepList(t *testing.T, src string) ([]string, map[string]any) {
	t.Helper()
	doc := compile(t, src)
	var got []string
	options := map[string]any{}
	for _, s := range steps(doc, 0, 0) {
		id := path(s, "id").(string)
		got = append(got, id+" "+path(s, "type").(string))
		if path(s, "type") == "error" {
			options[id] = path(s, "options")
		}
	}
	return got, options
}

func TestCatchLowersToAnErrorStepBeforeTheFlowsHandlers(t *testing.T) {
	doc := compile(t, ordersWithCatch)
	s := steps(doc, 0, 0)
	var got []string
	for _, x := range s {
		got = append(got, path(x, "id").(string)+" "+path(x, "type").(string)+" "+path(x, "uri").(string))
	}
	want := []string{"in source rest", "charge action https:/charge", "queue-1 sink queue:orders",
		"catch-1 error failedexchange", "queue-2 sink queue:failed-charges", "fallback error failedexchange", "deadletter-1 sink deadletter"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("steps:\n got %q\nwant %q", got, want)
	}
	if o := path(s, 3, "options"); !reflect.DeepEqual(o, map[string]any{"errorStep": "charge", "maximumRedeliveries": 3.0, "redeliveryDelay": 500.0}) {
		t.Fatalf("catch options: %v", o)
	}
	if path(s, 3, "links", "link", 0, "bound") != "out" || path(s, 3, "links", "link", 0, "id") != path(s, 4, "links", "link", 0, "id") {
		t.Fatalf("catch route: %v -> %v", s[3], s[4])
	}
	// The JSON is the one of the handler written at flow level, in the same place.
	explicit := strings.Replace(ordersWithCatch, `as charge
         catch(maximumRedeliveries: 3, redeliveryDelay: 500) { queue:failed-charges }`, "as charge", 1)
	explicit = strings.Replace(explicit, "  on error as fallback", `  on error(errorStep: "charge", maximumRedeliveries: 3, redeliveryDelay: 500) as catch-1 { queue:failed-charges as queue-2 }
  on error as fallback`, 1)
	if !reflect.DeepEqual(canonical(t, mustCompile(t, ordersWithCatch)), canonical(t, mustCompile(t, explicit))) {
		t.Fatal("a catch differs from the on error it stands for")
	}
}

func TestCatchOrderAndGeneratedIDs(t *testing.T) {
	// Catches come in the order of their steps (branches included, in the
	// order of the text), before every on error, wherever that is written; a
	// catch of a step without an id matches the generated id.
	got, options := stepList(t, `
flow f {
  on error as first
  message as in
    -> setbody(expression: "x") catch { log }
    -> content as r catch(maximumRedeliveries: 1) {} {
         when simple "${body} == 'a'" -> setbody(expression: "a") as a catch as a-failed
         otherwise -> log as b catch(errorClass: "*Timeout*") { log as b-log }
       }
  on error as last
}`)
	want := []string{"in source", "setbody-1 action", "r router", "a sink", "b sink",
		"catch-1 error", "log-1 sink", "catch-2 error", "a-failed error", "catch-3 error", "b-log sink", "first error", "last error"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("steps:\n got %q\nwant %q", got, want)
	}
	for id, wantOptions := range map[string]map[string]any{
		"catch-1":  {"errorStep": "setbody-1"},
		"catch-2":  {"errorStep": "r", "maximumRedeliveries": 1.0},
		"a-failed": {"errorStep": "a"},
		"catch-3":  {"errorStep": "b", "errorClass": "*Timeout*"},
	} {
		if !reflect.DeepEqual(options[id], wantOptions) {
			t.Errorf("%s: options %v, want %v", id, options[id], wantOptions)
		}
	}
}

func TestCatchIsAKeywordOnlyAfterAStep(t *testing.T) {
	// Where a step starts, catch is a step's name, and where a branch starts
	// a rule; right after a step it is the keyword, so a branch rule named
	// catch that follows a step is quoted.
	src := `
flow f {
  catch as in
    -> catch catch { sink catch as c }
    -> router r as r {
         catch -> log as l
         "catch" -> catch as last
       }
}`
	got, options := stepList(t, src)
	want := []string{"in source", "catch-1 action", "r router", "l sink", "last sink", "catch-2 error", "c sink"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("steps:\n got %q\nwant %q", got, want)
	}
	if !reflect.DeepEqual(options["catch-2"], map[string]any{"errorStep": "catch-1"}) {
		t.Fatalf("options: %v", options)
	}
	s := steps(compile(t, src), 0, 0)
	if path(s, 0, "uri") != "catch" || path(s, 1, "uri") != "catch" || path(s, 4, "uri") != "catch" || path(s, 6, "uri") != "catch" {
		t.Fatalf("uris: %v", s)
	}
	if path(s, 2, "links", "link", 1, "rule") != "catch" || path(s, 2, "links", "link", 2, "rule") != "catch" {
		t.Fatalf("rules: %v", s[2])
	}
	// Unquoted after a step, the word is that step's catch.
	got, _ = stepList(t, `flow f { a as a -> r as r { x -> log as l  catch -> b as b } }`)
	if want := []string{"a source", "r router", "l action", "b sink", "catch-1 error"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("steps:\n got %q\nwant %q", got, want)
	}
	// The printer quotes such a rule, and the text reads back the same.
	text, err := Print(mustCompile(t, src))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(text), `"catch"`+"\n") || !reflect.DeepEqual(canonical(t, mustCompile(t, src)), canonical(t, mustCompile(t, string(text)))) {
		t.Fatalf("printed:\n%s", text)
	}
}

func TestCatchSyntaxErrors(t *testing.T) {
	for _, tc := range []struct{ src, want string }{
		{"flow f {\n  a as a\n    -> b catch(errorStep: \"hunter2\") { c }\n}", "test.dil:3:16: a catch takes the failures of its own step: it cannot set errorStep"},
		{"flow f {\n  a -> b\n  on error { c catch { d } }\n}", "test.dil:3:16: a step of an error route cannot have a catch"},
		{"flow f {\n  a -> b catch { c catch { d } }\n}", "test.dil:2:20: a step of an error route cannot have a catch"},
		{"flow f {\n  a -> b catch { c } catch { d }\n}", "test.dil:2:22: a step has at most one catch"},
		{"flow f {\n  a -> r { _ -> b } catch { c }\n}", "test.dil:2:21: a router's catch comes before its routes"},
		{"flow f {\n  a -> b as \"b*\" catch { c }\n}", "test.dil:2:18: a catch needs a step id without * or ?"},
		{"flow f {\n  a -> b catch(x: 1 x: \"hunter2\")\n}", "test.dil:2:21: duplicate option"},
		{"flow f {\n  a -> b catch { }\n}", ""}, // an empty route is no route
	} {
		_, err := Compile("test.dil", []byte(tc.src))
		if tc.want == "" {
			if err != nil {
				t.Errorf("%q: %v", tc.src, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q:\n got %v\nwant %s", tc.src, err, tc.want)
			continue
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%q: the error shows a value: %v", tc.src, err)
		}
	}
}

func TestCatchSourceMap(t *testing.T) {
	_, sm, err := CompileWithMap("orders.dil", []byte(ordersWithCatch))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		what string
		got  func() (Span, bool)
		want Span
	}{
		{"catch", func() (Span, bool) { return sm.Step("orders", "catch-1") }, Span{6, 10, 5}},
		{"catch option", func() (Span, bool) { return sm.Option("orders", "catch-1", "redeliveryDelay") }, Span{6, 40, 15}},
		{"catch route step", func() (Span, bool) { return sm.Step("orders", "queue-2") }, Span{6, 64, 5}},
		{"flow handler", func() (Span, bool) { return sm.Step("orders", "fallback") }, Span{9, 3, 2}},
	} {
		got, ok := tc.got()
		if !ok || got != tc.want {
			t.Errorf("%s: %v %v, want %v", tc.what, got, ok, tc.want)
		}
	}
	// errorStep is not written: it has no span of its own.
	if _, ok := sm.Option("orders", "catch-1", "errorStep"); ok {
		t.Error("the implied errorStep is mapped")
	}
}

func TestPrintCatch(t *testing.T) {
	text, err := Print(mustCompile(t, ordersWithCatch))
	if err != nil {
		t.Fatal(err)
	}
	want := `connection payments {
  type: "https"
  url: "https://payments.example/v1"
}

flow orders {
  rest(method: "post", path: "/orders") as in
    -> https:/charge(connection: "payments") as charge
         catch(maximumRedeliveries: 3, redeliveryDelay: 500) as catch-1 {
           queue:failed-charges as queue-2
         }
    -> queue:orders as queue-1

  on error as fallback {
    deadletter as deadletter-1
  }
}
`
	if string(text) != want {
		t.Fatalf("printed:\n%s\nwant:\n%s", text, want)
	}
}

// TestPrintCatchConditions checks which handlers of DIL JSON print as a catch:
// those at the start of the list whose errorStep is exactly the id of a step
// of the tree from the source, in the order of their steps. Every case reads
// back the same.
func TestPrintCatchConditions(t *testing.T) {
	const chain = `message as in -> a as a -> r as r { _ -> b as b } `
	for _, tc := range []struct {
		name, handlers string
		catches        []string // the handler ids printed as catch
	}{
		{"one", `on error(errorStep: "a") as h1`, []string{"h1"}},
		{"more match options", `on error(errorStep: "a", errorClass: "*X", errorMessage: "x") as h1`, []string{"h1"}},
		{"the source and a branch, in order", `on error(errorStep: "in") as h1 on error(errorStep: "b") as h2 on error as h3`, []string{"h1", "h2"}},
		{"a router, without route", `on error(errorStep: "r", maximumRedeliveries: 2) as h1`, []string{"h1"}},
		{"a router, with route", `on error(errorStep: "r") as h1 { log as l }`, []string{"h1"}},
		{"after an unscoped handler", `on error as h0 on error(errorStep: "a") as h1`, nil},
		{"after a pattern", `on error(errorStep: "a*") as h0 on error(errorStep: "a") as h1`, nil},
		{"out of order", `on error(errorStep: "b") as h1 on error(errorStep: "a") as h2`, []string{"h1"}},
		{"same step twice", `on error(errorStep: "a") as h1 on error(errorStep: "a") as h2`, []string{"h1"}},
		{"no such step", `on error(errorStep: "nope") as h1`, nil},
		{"a step of an error route", `on error(errorStep: "l") as h1 on error as h2 { log as l }`, nil},
		{"pattern", `on error(errorStep: "?") as h1`, nil},
		{"not text", `on error(errorStep: 1) as h1`, nil},
	} {
		src := "flow f {\n  " + chain + "\n  " + tc.handlers + "\n}\n"
		data := mustCompile(t, src)
		text, err := Print(data)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		var catches []string
		for _, line := range strings.Split(string(text), "\n") {
			if line = strings.TrimSpace(line); strings.HasPrefix(line, "catch") {
				_, after, _ := strings.Cut(line, " as ")
				id, _, _ := strings.Cut(after, " ")
				catches = append(catches, id)
			}
		}
		if !reflect.DeepEqual(catches, tc.catches) {
			t.Errorf("%s: catches %q, want %q\n%s", tc.name, catches, tc.catches, text)
		}
		back, err := Compile("", text)
		if err != nil {
			t.Errorf("%s: %v\n%s", tc.name, err, text)
			continue
		}
		if !reflect.DeepEqual(canonical(t, data), canonical(t, back)) {
			t.Errorf("%s: the round trip changes the flow\n%s", tc.name, text)
		}
		if again, err := Print(back); err != nil || string(again) != string(text) {
			t.Errorf("%s: printing is not canonical (%v)\n%s\n%s", tc.name, err, text, again)
		}
	}
}

func TestCatchRoundTripsAsText(t *testing.T) {
	text, err := Print(mustCompile(t, ordersWithCatch))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(text), "on error(errorStep") || !strings.Contains(string(text), "catch(") {
		t.Fatalf("the catch is not kept:\n%s", text)
	}
	again, err := Print(mustCompile(t, string(text)))
	if err != nil || string(again) != string(text) {
		t.Fatalf("not canonical (%v):\n%s", err, again)
	}
}
