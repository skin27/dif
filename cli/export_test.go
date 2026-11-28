package cli

import (
	"bytes"
	"encoding/xml"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestExportCommand(t *testing.T) {
	const catchFile = "../testdata/examples/orders-catch.dil"
	const helloFile = "../testdata/hello.dil"

	t.Run("default camel-yaml clean stdout and stderr warnings", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := Run([]string{"export", catchFile}, nil, &out, &errBuf); code != 0 {
			t.Fatalf("code %d, stderr: %s", code, errBuf.String())
		}
		// stdout must be pure valid YAML (warnings go strictly to stderr).
		var parsed []map[string]any
		if err := yaml.Unmarshal(out.Bytes(), &parsed); err != nil {
			t.Fatalf("stdout is not valid YAML: %v\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), "id: orders") || !strings.Contains(out.String(), "uri: rest:") {
			t.Fatalf("unexpected YAML output:\n%s", out.String())
		}
		if !strings.Contains(errBuf.String(), "Warning [") {
			t.Fatalf("expected warnings on stderr, got: %q", errBuf.String())
		}
	})

	t.Run("camel-xml and queue-scheme jms", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := Run([]string{"export", catchFile, "--to", "camel-xml", "--queue-scheme", "jms"}, nil, &out, &errBuf); code != 0 {
			t.Fatalf("code %d, stderr: %s", code, errBuf.String())
		}
		if !strings.HasPrefix(out.String(), xml.Header) {
			t.Fatalf("expected XML header:\n%s", out.String())
		}
		if !strings.Contains(out.String(), `uri="jms:`) {
			t.Fatalf("expected jms: URIs:\n%s", out.String())
		}
	})

	t.Run("directory input and flow filter", func(t *testing.T) {
		dir := t.TempDir()
		f1 := filepath.Join(dir, "a.dil")
		f2 := filepath.Join(dir, "b.dil")
		if err := os.WriteFile(f1, []byte("flow alpha {\n  queue:a as in -> queue:a-out as out\n}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f2, []byte("flow beta {\n  queue:b as in -> queue:b-out as out\n}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		if code := Run([]string{"export", dir, "--flow", "beta"}, nil, &out, &errBuf); code != 0 {
			t.Fatalf("code %d, stderr: %s", code, errBuf.String())
		}
		if !strings.Contains(out.String(), "id: beta") || strings.Contains(out.String(), "id: alpha") {
			t.Fatalf("expected only beta:\n%s", out.String())
		}
	})

	t.Run("strict mode rejects unsupported steps", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "unsup.dil")
		src := "store s { durable: false }\nflow u {\n  queue:in as q -> store:s(operation: \"get\", key: \"k\") as st -> queue:out as o\n}\n"
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		if code := Run([]string{"export", p, "--strict"}, nil, &out, &errBuf); code != 1 {
			t.Fatalf("expected exit code 1, got %d (out=%s, err=%s)", code, out.String(), errBuf.String())
		}
		if out.Len() != 0 {
			t.Fatalf("strict failure must not write stdout: %s", out.String())
		}
		if !strings.Contains(errBuf.String(), "strict export failed") {
			t.Fatalf("unexpected stderr: %s", errBuf.String())
		}
	})

	t.Run("usage and validation errors", func(t *testing.T) {
		for _, tc := range []struct {
			args []string
			code int
			want string
		}{
			{[]string{"export", "--help"}, 0, "Usage:\n  export <file|dir>..."},
			{[]string{"export"}, 2, "missing flow file or directory argument"},
			{[]string{"export", helloFile, "--to", "groovy"}, 2, "--to must be camel-yaml or camel-xml"},
			{[]string{"export", helloFile, "--queue-scheme", "kafka"}, 2, "--queue-scheme must be seda, jms or activemq"},
			{[]string{"export", "does-not-exist.dil"}, 1, "does-not-exist.dil"},
		} {
			var out, errBuf bytes.Buffer
			if code := Run(tc.args, nil, &out, &errBuf); code != tc.code {
				t.Errorf("%v: code %d, want %d (err=%s)", tc.args, code, tc.code, errBuf.String())
			}
			checked := errBuf.String()
			if tc.code == 0 {
				checked = out.String()
			}
			if !strings.Contains(checked, tc.want) {
				t.Errorf("%v: missing %q in:\n%s", tc.args, tc.want, checked)
			}
		}
	})
}

func TestExportOutputNeverOverwrites(t *testing.T) {
	target := filepath.Join(t.TempDir(), "orders.camel.yaml")
	args := []string{"export", "../testdata/examples/orders-catch.dil", "--output", target}
	var out, errBuf bytes.Buffer
	if code := runUtility(args, &out, &errBuf); code != 0 {
		t.Fatalf("code %d: %s", code, errBuf.String())
	}
	if want := "Created " + target + " (camel-yaml)\n"; out.String() != want {
		t.Fatalf("stdout %q, want %q", out.String(), want)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "id: orders") {
		t.Fatalf("unexpected written file:\n%s", string(data))
	}

	// Second call to the same target must fail without overwriting.
	out.Reset()
	errBuf.Reset()
	if code := runUtility(args, &out, &errBuf); code != 1 {
		t.Fatalf("second write code %d, want 1", code)
	}
	if out.Len() != 0 || !strings.Contains(errBuf.String(), "Error:") {
		t.Fatalf("unexpected second write output: out=%q err=%q", out.String(), errBuf.String())
	}
}

func TestExportInShellAndCompletion(t *testing.T) {
	in := strings.Join([]string{
		"help",
		"help export",
		"export ../testdata/hello.dil --to camel-xml",
		"exit",
	}, "\n") + "\n"
	var out, errBuf bytes.Buffer
	if code := Run(nil, strings.NewReader(in), &out, &errBuf); code != 0 {
		t.Fatalf("shell code %d: %s", code, errBuf.String())
	}
	for _, want := range []string{
		"export <file|dir>...",
		"Usage:\n  export <file|dir>...",
		`<routes xmlns="http://camel.apache.org/schema/spring">`,
		`<route id="hello">`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("shell output missing %q:\n%s", want, out.String())
		}
	}

	for _, tc := range []struct {
		line string
		want []string
	}{
		{"exp", []string{"explain", "export"}},
		{"export --", []string{"--flow", "--help", "--output", "--queue-scheme", "--strict", "--to"}},
		{"export --to ", []string{"camel-xml", "camel-yaml"}},
		{"export --queue-scheme ", []string{"activemq", "jms", "seda"}},
	} {
		got, err := completionSuggestions(tc.line)
		if err != nil {
			t.Fatalf("%q: %v", tc.line, err)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("completion(%q) = %v, want %v", tc.line, got, tc.want)
		}
	}
}
