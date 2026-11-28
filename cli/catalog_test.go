package cli

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"dif/api"
)

// catalogRun runs dif catalog with args and returns its exit code and output.
func catalogRun(args ...string) (int, string, string) {
	var out, diagnostic bytes.Buffer
	code := runUtility(append([]string{"catalog"}, args...), &out, &diagnostic)
	return code, out.String(), diagnostic.String()
}

// TestCatalogTier checks that --tier lists the steps of one tier, without
// aliases, and refuses what it cannot do.
func TestCatalogTier(t *testing.T) {
	code, out, diagnostic := catalogRun("--tier", "core")
	if code != 0 {
		t.Fatalf("catalog --tier core: %d %s", code, diagnostic)
	}
	if !strings.HasPrefix(out, "DIF STEP CATALOG: CORE TIER\n\nNAME ") || strings.Contains(out, " TIER   ") {
		t.Errorf("catalog --tier core = %q, want the title and no tier column", out)
	}
	for _, s := range api.StepCatalog() {
		listed := strings.Contains(out, "\n"+s.Name+" ")
		if s.Tier == api.TierCore && s.AliasOf == "" && !listed {
			t.Errorf("catalog --tier core has no row for %s", s.Name)
		}
		if s.AliasOf != "" && listed {
			t.Errorf("catalog --tier core lists the alias %s", s.Name)
		}
	}
	if strings.Contains(out, "\nxslt ") {
		t.Errorf("catalog --tier core lists xslt:\n%s", out)
	}
	code, out, _ = catalogRun("--tier=extended", "--output", "json")
	var steps []api.StepInfo
	if code != 0 || json.Unmarshal([]byte(out), &steps) != nil || len(steps) == 0 {
		t.Fatalf("catalog --tier=extended --output json: %d %s", code, out)
	}
	for _, s := range steps {
		if s.Tier != api.TierExtended {
			t.Errorf("catalog --tier extended has %s (%s), of tier %s", s.Name, s.Kind, s.Tier)
		}
	}
	for _, args := range [][]string{{"--tier", "basic"}, {"--tier", "core", "content"}, {"--tier"}} {
		if code, _, diagnostic := catalogRun(args...); code != 2 || !strings.Contains(diagnostic, "Error:") {
			t.Errorf("catalog %v: %d %q, want a usage error", args, code, diagnostic)
		}
	}
}

// TestCatalogExample checks that --example prints the example as DIL text and
// nothing else, that it runs as it is, and the errors of --example.
func TestCatalogExample(t *testing.T) {
	var content []api.StepExample
	for _, s := range api.StepCatalog() {
		if s.Name == "content" {
			content = append(content, s.Examples...)
		}
	}
	if len(content) < 2 {
		t.Fatalf("content has %d examples, want 2 or more", len(content))
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"content", "--example"}, content[0].DIL},
		{[]string{"--example", "content"}, content[0].DIL}, // a step name is no number
		{[]string{"content", "--example", "1"}, content[0].DIL},
		{[]string{"content", "--example=2"}, content[1].DIL},
		{[]string{"--example", "2", "content"}, content[1].DIL},
	} {
		code, out, diagnostic := catalogRun(tc.args...)
		if code != 0 || out != tc.want || diagnostic != "" {
			t.Errorf("catalog %v: %d %q %q, want the example's text", tc.args, code, out, diagnostic)
		}
	}

	// The example runs as it is: saved to a file, its tests pass.
	_, text, _ := catalogRun("content", "--example")
	path := filepath.Join(t.TempDir(), "route-orders.dil")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, diagnostic bytes.Buffer
	if code := runUtility([]string{"test", path}, &out, &diagnostic); code != 0 || !strings.Contains(out.String(), "2/2 passed") {
		t.Errorf("test %s: %d %s %s", path, code, out.String(), diagnostic.String())
	}

	code, jsonOut, _ := catalogRun("content", "--example", "2", "--output", "json")
	var x api.StepExample
	if code != 0 || json.Unmarshal([]byte(jsonOut), &x) != nil || x != content[1] || !strings.Contains(jsonOut, `"title"`) {
		t.Errorf("catalog content --example 2 --output json: %d %s", code, jsonOut)
	}

	for _, tc := range []struct {
		args     []string
		code     int
		contains string
	}{
		{[]string{"content", "--example", "9"}, 1, "step content has 2 examples; there is no example 9"},
		{[]string{"content", "--example", "0"}, 1, "--example wants a number from 1"},
		{[]string{"xslt", "--example"}, 1, "step xslt has no examples"},
		{[]string{"flowlink-async", "--example"}, 1, "another name of flowlink"},
		{[]string{"contnet", "--example"}, 1, `step "contnet" not found; did you mean content?`},
		{[]string{"--example"}, 2, "--example needs a step"},
	} {
		code, out, diagnostic := catalogRun(tc.args...)
		if code != tc.code || out != "" || !strings.Contains(diagnostic, tc.contains) {
			t.Errorf("catalog %v: %d %q %q, want %d and %q", tc.args, code, out, diagnostic, tc.code, tc.contains)
		}
	}
}

// TestCatalogText checks what catalog <step> shows of the catalog's metadata.
func TestCatalogText(t *testing.T) {
	for step, wants := range map[string][]string{
		"https":          {"TIER: core\n", "CAPABILITIES: env, fs.read, net.connect (with its default options)\n", "CONNECTIONS: https\n", "GET, POST, PUT"},
		"setbody":        {"CAPABILITIES: none (it touches nothing outside the process)\n", "\nExamples:\n  1. "},
		"xmltojson":      {"TIER: extended\n", "EFFECT: needs a xml body; makes a json body (application/json); keeps the other headers\n"},
		"flowlink":       {"ALIASES: flowlink-async\n"},
		"flowlink-async": {"ALIAS OF: flowlink\n"},
		"timer":          {">= 1"},
	} {
		code, out, diagnostic := catalogRun(step)
		if code != 0 {
			t.Fatalf("catalog %s: %d %s", step, code, diagnostic)
		}
		for _, want := range wants {
			if !strings.Contains(out, want) {
				t.Errorf("catalog %s = %q\nwant containing %q", step, out, want)
			}
		}
	}
	if _, out, _ := catalogRun("xslt"); strings.Contains(out, "Examples:") {
		t.Errorf("catalog xslt shows examples it does not have:\n%s", out)
	}
}

// TestCatalogJSON checks that --output json has lower-case keys and the
// metadata of the catalog.
func TestCatalogJSON(t *testing.T) {
	code, out, diagnostic := catalogRun("--output", "json")
	if code != 0 {
		t.Fatalf("catalog --output json: %d %s", code, diagnostic)
	}
	var steps []map[string]any
	if err := json.Unmarshal([]byte(out), &steps); err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	optionKeys := map[string]bool{}
	for _, s := range steps {
		for k := range s {
			keys[k] = true
		}
		options, _ := s["options"].([]any)
		for _, o := range options {
			for k := range o.(map[string]any) {
				optionKeys[k] = true
			}
		}
	}
	for _, k := range slices.Concat(slices.Collect(maps.Keys(keys)), slices.Collect(maps.Keys(optionKeys))) {
		if k != strings.ToLower(k[:1])+k[1:] {
			t.Errorf("key %q is not lower case", k)
		}
	}
	for _, k := range []string{"name", "kind", "pattern", "title", "description", "tier", "options", "exchanges", "capabilities", "connections", "effect", "examples", "aliases", "aliasOf"} {
		if !keys[k] {
			t.Errorf("no step has the key %q", k)
		}
	}
	for _, k := range []string{"name", "type", "title", "description", "default", "required", "enum", "minimum"} {
		if !optionKeys[k] {
			t.Errorf("no option has the key %q", k)
		}
	}
	for _, s := range steps {
		if s["name"] == "content" {
			examples, _ := s["examples"].([]any)
			if len(examples) == 0 || examples[0].(map[string]any)["dil"] == "" || s["tier"] != "core" {
				t.Errorf("content in JSON = %v", s)
			}
			if caps, ok := s["capabilities"].([]any); !ok || len(caps) != 0 {
				t.Errorf("content capabilities = %v, want []", s["capabilities"])
			}
		}
	}
}

// TestCatalogDocs checks what catalog --docs writes, and that it writes into
// a directory only and over its own pages only.
func TestCatalogDocs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "steps")
	code, out, diagnostic := catalogRun("--docs", dir)
	if code != 0 || !strings.HasPrefix(out, "Wrote ") {
		t.Fatalf("catalog --docs: %d %q %q", code, out, diagnostic)
	}
	index, err := os.ReadFile(filepath.Join(dir, "index.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"## Core tier", "## Extended tier", "| Content-Based Router | [content](content.md) | router |", "| `flowlink-async` | action | [flowlink](flowlink.md) |"} {
		if !strings.Contains(string(index), want) {
			t.Errorf("index.md has no %q", want)
		}
	}
	page, err := os.ReadFile(filepath.Join(dir, "file.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# file\n", "## file sink\n", "## file source\n", "### 1. ", "### 2. ", "dif catalog file --example 1 > example.dil"} {
		if !strings.Contains(string(page), want) {
			t.Errorf("file.md has no %q", want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "flowlink-async.md")); err == nil {
		t.Error("an alias has a page of its own")
	}

	// Its own pages it overwrites, and removes when their step is gone; other
	// files it leaves alone.
	stale := filepath.Join(dir, "gone.md")
	notes := filepath.Join(dir, "notes.txt")
	os.WriteFile(stale, []byte(docsMarker+"\n\n# gone\n"), 0o644)
	os.WriteFile(notes, []byte("mine"), 0o644)
	if code, _, diagnostic := catalogRun("--docs", dir); code != 0 {
		t.Fatalf("catalog --docs again: %d %s", code, diagnostic)
	}
	if _, err := os.Stat(stale); err == nil {
		t.Error("the page of a step that is gone is still there")
	}
	if data, _ := os.ReadFile(notes); string(data) != "mine" {
		t.Error("catalog --docs changed a file it did not write")
	}

	// A page it did not write stops it before it writes anything.
	foreign := filepath.Join(dir, "content.md")
	os.WriteFile(foreign, []byte("# my notes on content\n"), 0o644)
	os.Remove(filepath.Join(dir, "split.md"))
	if code, _, diagnostic := catalogRun("--docs", dir); code != 1 || !strings.Contains(diagnostic, "was not written by catalog --docs") {
		t.Errorf("catalog --docs over a foreign page: %d %q", code, diagnostic)
	}
	if data, _ := os.ReadFile(foreign); string(data) != "# my notes on content\n" {
		t.Error("catalog --docs overwrote a page it did not write")
	}
	if _, err := os.Stat(filepath.Join(dir, "split.md")); err == nil {
		t.Error("catalog --docs wrote pages before it refused")
	}

	if code, _, diagnostic := catalogRun("--docs", notes); code != 1 || !strings.Contains(diagnostic, "is not a directory") {
		t.Errorf("catalog --docs <file>: %d %q", code, diagnostic)
	}
	for _, args := range [][]string{{"--docs", dir, "content"}, {"--docs", dir, "--tier", "core"}} {
		if code, _, _ := catalogRun(args...); code != 2 {
			t.Errorf("catalog %v: %d, want 2", args, code)
		}
	}
}

// TestStepDocsUpToDate regenerates docs/steps into a temporary directory and
// compares it with the pages checked in, so that they cannot drift from the
// catalog.
func TestStepDocsUpToDate(t *testing.T) {
	const regenerate = "regenerate them with: go run ./cmd/dif catalog --docs docs/steps"
	dir := t.TempDir()
	if _, err := writeStepDocs(dir, api.StepCatalog()); err != nil {
		t.Fatal(err)
	}
	read := func(dir string) map[string]string {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("%v; %s", err, regenerate)
		}
		files := map[string]string{}
		for _, e := range entries {
			if data, err := os.ReadFile(filepath.Join(dir, e.Name())); err == nil {
				files[e.Name()] = strings.ReplaceAll(string(data), "\r\n", "\n")
			}
		}
		return files
	}
	want, have := read(dir), read(filepath.Join("..", "docs", "steps"))
	for name, text := range want {
		switch got, ok := have[name]; {
		case !ok:
			t.Errorf("docs/steps/%s is missing; %s", name, regenerate)
		case got != text:
			t.Errorf("docs/steps/%s is out of date with the step catalog; %s", name, regenerate)
		}
	}
	for name := range have {
		if _, ok := want[name]; !ok {
			t.Errorf("docs/steps/%s is not a page of the catalog; remove it, or %s", name, regenerate)
		}
	}
}
