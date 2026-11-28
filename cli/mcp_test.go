package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMCPCommandEndToEnd(t *testing.T) {
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"dif_catalog_list","arguments":{"tier":"core","kind":"router"}}}`,
		"",
	}, "\n")

	var stdout, stderr bytes.Buffer
	code := Run([]string{"mcp"}, strings.NewReader(input), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("dif mcp exited %d: stderr=%s", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("unexpected stderr output: %q", stderr.String())
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 JSON-RPC response lines, got %d:\n%s", len(lines), stdout.String())
	}
	for i, line := range lines {
		var msg map[string]any
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatalf("stdout line %d is not valid JSON: %v\n%s", i+1, err, line)
		}
		if msg["jsonrpc"] != "2.0" {
			t.Errorf("line %d jsonrpc = %v, want 2.0", i+1, msg["jsonrpc"])
		}
	}
	if !strings.Contains(lines[0], `"name":"dif"`) || !strings.Contains(lines[0], `"version":"`+Version+`"`) {
		t.Errorf("initialize response missing server info: %s", lines[0])
	}
	if !strings.Contains(lines[2], "content") {
		t.Errorf("catalog response missing content router: %s", lines[2])
	}
}

func TestMCPCommandWithRootAndErrors(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "flows")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	sample := "flow hello {\n  rest(method: \"get\", path: \"/hi\") as in\n    -> passthrough as out\n}\n"
	if err := os.WriteFile(filepath.Join(root, "hello.dil"), []byte(sample), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "outside.dil"), []byte(sample), 0o644); err != nil {
		t.Fatal(err)
	}

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"dif_validate","arguments":{"path":"hello.dil"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"dif_validate","arguments":{"path":"../outside.dil"}}}`,
		"",
	}, "\n")

	var stdout, stderr bytes.Buffer
	code := Run([]string{"mcp", "--root", root}, strings.NewReader(input), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("dif mcp --root exited %d: stderr=%s", code, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 response lines, got %d:\n%s", len(lines), stdout.String())
	}
	if !strings.Contains(lines[0], `\"valid\":true`) {
		t.Errorf("expected valid:true for hello.dil, got %s", lines[0])
	}
	if !strings.Contains(lines[1], `"isError":true`) || !strings.Contains(lines[1], "escapes") {
		t.Errorf("expected path escape error for ../outside.dil, got %s", lines[1])
	}

	// --help prints usage and exits 0.
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"mcp", "--help"}, nil, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "--root") {
		t.Errorf("dif mcp --help: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	// Unexpected positional arg writes strictly to stderr (nothing to stdout) and exits 2.
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"mcp", "extra"}, nil, &stdout, &stderr); code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "unexpected argument") {
		t.Errorf("dif mcp extra: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	// Non-existent --root writes strictly to stderr (nothing to stdout) and exits 1.
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"mcp", "--root", filepath.Join(parent, "missing")}, nil, &stdout, &stderr); code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "Error:") {
		t.Errorf("dif mcp --root missing: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}
