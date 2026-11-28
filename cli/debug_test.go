package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dif/internal/dilsyntax"
)

func TestCLIDebugInteractiveFullSession(t *testing.T) {
	dir := t.TempDir()
	flowFile := filepath.Join(dir, "pipeline.dil")
	src := `flow pipeline {
  message:pipeline as src
  -> setheader(name: "tag", language: "constant", value: "v1") as addTag
  -> setbody(language: "simple", expression: "${uppercase(${body})}:${headers.tag}:${headers.custom}") as transform
  -> passthrough as done
}
`
	if err := os.WriteFile(flowFile, []byte(src), 0644); err != nil {
		t.Fatal(err)
	}

	script := strings.Join([]string{
		"where",
		"print body",
		"print headers",
		"print trail",
		"print all",
		"eval simple ${body}-${headers.X-Safe}",
		"eval jsonpath $.kind",
		"set header custom=patched",
		"set header X-Auth-Token=top-secret-token",
		"set body hi",
		"break done",
		"breaks",
		"unbreak done",
		"break transform",
		"help",
		"next",
		"where",
		"",
		"continue",
	}, "\n") + "\n"

	var out, errBuf bytes.Buffer
	code := Run([]string{
		"debug", flowFile,
		"--body", `{"kind":"order"}`,
		"--header", "X-Safe=visible-value",
		"--header", "Authorization=Bearer secret-auth",
		"--header", "Proxy-Authorization=Basic secret-proxy",
		"--header", "Cookie=sid=secret-cookie",
		"--header", "Set-Cookie=sid=secret-set-cookie",
		"--header", "X-Api-Key=secret-x-api-key",
		"--header", "api-key=secret-api-key",
		"--header", "X-Access-Token=secret-access",
		"--header", "X-Csrf-Token=secret-csrf",
		"--header", "X-Xsrf-Token=secret-xsrf",
	}, strings.NewReader(script), &out, &errBuf)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d\nstdout:\n%s\nstderr:\n%s", code, out.String(), errBuf.String())
	}

	text := out.String()
	// Verify prompts, source context, eval, set, breakpoints, diffs, and completion.
	for _, want := range []string{
		`Debugging flow "pipeline" (sandboxed)`,
		`Paused before step "addTag"`,
		`(debug addTag)> `,
		`> 3 |   -> setheader(name: "tag", language: "constant", value: "v1") as addTag`,
		`{"kind":"order"}`,
		`X-Safe: "visible-value"`,
		`Authorization: ***`,
		`Proxy-Authorization: ***`,
		`Cookie: ***`,
		`Set-Cookie: ***`,
		`X-Api-Key: ***`,
		`api-key: ***`,
		`X-Access-Token: ***`,
		`X-Csrf-Token: ***`,
		`X-Xsrf-Token: ***`,
		`source:src`,
		`(string) "{\"kind\":\"order\"}-visible-value"`,
		`(string) "order"`,
		`header custom updated`,
		`header X-Auth-Token updated (***)`,
		`body updated`,
		`Breakpoint set at "done"`,
		`Breakpoint removed at "done"`,
		`Breakpoint set at "transform"`,
		`Debugger commands:`,
		`step addTag (action: setheader)`,
		`+tag="v1"`,
		`Paused before step "transform"`,
		`> 4 |   -> setbody(language: "simple", expression: "${uppercase(${body})}:${headers.tag}:${headers.custom}") as transform`,
		`Paused before step "done"`,
		`Flow completed in`,
		`body: HI:v1:patched`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("stdout missing %q\nfull output:\n%s", want, text)
		}
	}

	// Verify NO credential secret leaked anywhere in stdout or stderr!
	combined := text + errBuf.String()
	for _, secret := range []string{
		"secret-auth",
		"secret-proxy",
		"secret-cookie",
		"secret-set-cookie",
		"secret-x-api-key",
		"secret-api-key",
		"top-secret-token",
		"secret-access",
		"secret-csrf",
		"secret-xsrf",
	} {
		if strings.Contains(combined, secret) {
			t.Fatalf("credential secret %q leaked in debugger output:\n%s", secret, combined)
		}
	}
}

func TestCLIDebugBreakpointsAndQuit(t *testing.T) {
	dir := t.TempDir()
	flowFile := filepath.Join(dir, "steps.dil")
	src := `flow steps {
  message:steps as src
  -> setheader(name: "a", language: "constant", value: "1") as stepA
  -> setheader(name: "b", language: "constant", value: "2") as stepB
  -> setheader(name: "c", language: "constant", value: "3") as stepC
  -> passthrough as done
}
`
	if err := os.WriteFile(flowFile, []byte(src), 0644); err != nil {
		t.Fatal(err)
	}

	// --break starts in continue mode, skipping stepA and pausing directly at stepB;
	// quit aborts cleanly before stepB executes.
	var out, errBuf bytes.Buffer
	code := Run([]string{"debug", flowFile, "--break", "stepB"}, strings.NewReader("quit\n"), &out, &errBuf)
	if code != 0 {
		t.Fatalf("expected exit 0 on quit, got %d; stderr=%s", code, errBuf.String())
	}
	text := out.String()
	if strings.Contains(text, `Paused before step "stepA"`) {
		t.Fatalf("should not pause at stepA when --break stepB is set:\n%s", text)
	}
	if !strings.Contains(text, `Paused before step "stepB"`) || !strings.Contains(text, "Debug session aborted.") {
		t.Fatalf("expected pause at stepB and clean abort:\n%s", text)
	}
	if strings.Contains(text, `Paused before step "stepC"`) {
		t.Fatalf("should not execute stepC after quit:\n%s", text)
	}
}

func TestCLIDebugHermeticTestMockAndBreakOnError(t *testing.T) {
	ordersTest := filepath.Join("..", "api", "testdata", "testing", "orders_test.dil")

	// 1. Hermetic --test run with external https step mocked (never connects!).
	var out, errBuf bytes.Buffer
	code := Run([]string{
		"debug", ordersTest,
		"--test", "approves charged order",
		"--break", "chargePayment",
	}, strings.NewReader("where\ncontinue\n"), &out, &errBuf)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d\nstdout:\n%s\nstderr:\n%s", code, out.String(), errBuf.String())
	}
	text := out.String()
	for _, want := range []string{
		`Debugging flow "orders" (test "approves charged order", 1 mocked step, sandboxed)`,
		`Paused before step "chargePayment"`,
		`[MOCKED]`,
		`orders.dil:9`,
		`>  9 |   -> "https://payments.example.com/v1/charge"`,
		`order ORD-100: APPROVED`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in output:\n%s", want, text)
		}
	}

	// 2. --mock-error + --break-on-error pauses at (debug error:chargePayment)> before error route.
	ordersFile := filepath.Join("..", "api", "testdata", "testing", "orders.dil")
	out.Reset()
	errBuf.Reset()
	code = Run([]string{
		"debug", ordersFile,
		"--flow", "orders",
		"--mock-error", "chargePayment=gateway down",
		"--break-on-error",
	}, strings.NewReader("print body\nnext\ncontinue\n"), &out, &errBuf)
	if code != 0 {
		t.Fatalf("expected exit 0 for handled error debug, got %d\nstdout:\n%s\nstderr:\n%s", code, out.String(), errBuf.String())
	}
	text = out.String()
	for _, want := range []string{
		`Paused on error at step "chargePayment"`,
		`gateway down`,
		`(debug error:chargePayment)> `,
		`Paused before step "markFallback"`,
		`Flow handled error in`,
		`order ORD-100 failed: gateway down`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in error-debug output:\n%s", want, text)
		}
	}

	// 3. Unmocked external https step is rejected under empty capability sandbox.
	out.Reset()
	errBuf.Reset()
	code = Run([]string{"debug", ordersFile, "--flow", "orders"}, strings.NewReader(""), &out, &errBuf)
	if code != 1 || !strings.Contains(errBuf.String(), "chargePayment") || !strings.Contains(errBuf.String(), "net.connect") {
		t.Fatalf("expected exit 1 capability error, got code=%d stderr=%s", code, errBuf.String())
	}
}

func TestCLIDebugDILJSONWhereFallback(t *testing.T) {
	dir := t.TempDir()
	jsonData, err := dilsyntax.Compile("plain.dil", []byte("flow plain {\n  message:plain as src\n  -> passthrough as done\n}\n"))
	if err != nil {
		t.Fatal(err)
	}
	jsonFile := filepath.Join(dir, "plain.json")
	if err := os.WriteFile(jsonFile, jsonData, 0644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	code := Run([]string{"debug", jsonFile}, strings.NewReader("where\ncontinue\n"), &out, &errBuf)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d; stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `flow: plain, step: done`) || !strings.Contains(out.String(), "no .dil source available") {
		t.Fatalf("expected JSON where fallback, got:\n%s", out.String())
	}
}

func TestCLITraceWithTestAndMocks(t *testing.T) {
	ordersTest := filepath.Join("..", "api", "testdata", "testing", "orders_test.dil")
	ordersFile := filepath.Join("..", "api", "testdata", "testing", "orders.dil")

	// 1. dif trace --test
	var out, errBuf bytes.Buffer
	code := Run([]string{"trace", ordersTest, "--test", "approves charged order", "--output", "json"}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("trace --test failed: code=%d stderr=%s", code, errBuf.String())
	}
	var payload traceJSON
	if err := json.Unmarshal(out.Bytes(), &payload); err != nil {
		t.Fatalf("invalid trace JSON: %v\n%s", err, out.String())
	}
	if payload.Flow != "orders" || payload.Status != "ok" || payload.Output == nil || payload.Output.Body != "order ORD-100: APPROVED" {
		t.Fatalf("unexpected trace --test payload: %+v", payload)
	}

	// 2. dif trace --mock
	out.Reset()
	errBuf.Reset()
	code = Run([]string{
		"trace", ordersFile,
		"--flow", "orders",
		"--body", `{"id":"ORD-555"}`,
		"--mock", "chargePayment=PAID",
	}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("trace --mock failed: code=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "TRACE: orders (ok,") || !strings.Contains(out.String(), "order ORD-555: PAID") {
		t.Fatalf("unexpected trace --mock output:\n%s", out.String())
	}

	// 3. dif trace --mock-error
	out.Reset()
	errBuf.Reset()
	code = Run([]string{
		"trace", ordersFile,
		"--flow", "orders",
		"--mock-error", "chargePayment=card declined",
		"--output", "json",
	}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("trace --mock-error failed: code=%d stderr=%s", code, errBuf.String())
	}
	var errPayload traceJSON
	if err := json.Unmarshal(out.Bytes(), &errPayload); err != nil {
		t.Fatalf("invalid trace JSON: %v", err)
	}
	if errPayload.Status != "handled" || !strings.Contains(errPayload.Error, "card declined") || errPayload.Output.Body != "order ORD-100 failed: card declined" {
		t.Fatalf("unexpected trace --mock-error payload: %+v", errPayload)
	}
}

func TestShellDebugCommand(t *testing.T) {
	dir := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(origWD)

	flowPath := filepath.Join(dir, "sample.dil")
	flowSrc := `flow sample {
  message:sample as src
  -> setheader(name: "env", language: "constant", value: "dbg") as tag
  -> setbody(language: "simple", expression: "${uppercase(${body})}-${headers.env}") as upper
  -> passthrough as done
}
`
	if err := os.WriteFile(flowPath, []byte(flowSrc), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}

	script := strings.Join([]string{
		"load sample.dil",
		"debug sample hello",
		"where",
		"print body",
		"next",
		"set body world",
		"continue",
		"help debug",
		"completion debug --",
		"exit",
	}, "\n") + "\n"

	var stdout, stderr bytes.Buffer
	code := Run(nil, strings.NewReader(script), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("shell exited %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		`Debugging flow "sample"`,
		`Paused before step "tag"`,
		`> 3 |   -> setheader(name: "env", language: "constant", value: "dbg") as tag`,
		`hello`,
		`Paused before step "upper"`,
		`body updated`,
		`Flow completed in`,
		`body: WORLD-dbg`,
		`--break-on-error`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("shell debug output missing %q:\n%s", want, out)
		}
	}
}

func TestDebugVarsInspectionAndMutation(t *testing.T) {
	dir := t.TempDir()
	flowPath := filepath.Join(dir, "vars.dil")
	src := `flow varsFlow {
  message:in as in
    -> setvar(name: "tier", language: "constant", value: "gold") as save
    -> setbody(language: "simple", expression: "${body}:${var.tier}") as fmt
}
`
	if err := os.WriteFile(flowPath, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	script := strings.Join([]string{
		"next",
		"print vars",
		"set var tier=platinum",
		"continue",
	}, "\n") + "\n"
	var stdout, stderr bytes.Buffer
	code := Run([]string{"debug", flowPath, "--body", "ord-1"}, strings.NewReader(script), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("debug exited %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		`+var.tier="gold"`,
		`tier: "gold"`,
		`var tier updated`,
		`body: ord-1:platinum`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("debug vars output missing %q:\n%s", want, out)
		}
	}
}

// A breakpoint at a block pauses before each of its steps, and a step of a
// block is shown at the call of the block.
func TestCLIDebugBreakpointAtABlock(t *testing.T) {
	flowFile := filepath.Join("..", "api", "testdata", "blocks", "orders.dil")

	var out, errBuf bytes.Buffer
	code := Run([]string{"debug", flowFile, "--break", "intake"}, strings.NewReader("where\ncontinue\ncontinue\ncontinue\n"), &out, &errBuf)
	if code != 0 {
		t.Fatalf("exit %d; stderr=%s\n%s", code, errBuf.String(), out.String())
	}
	text := out.String()
	for _, id := range []string{"intake/check", "intake/stamp", "intake/shape"} {
		if !strings.Contains(text, `Paused before step "`+id+`"`) {
			t.Errorf("no pause before %s:\n%s", id, text)
		}
	}
	if strings.Contains(text, `Paused before step "enqueue"`) {
		t.Errorf("paused after the block, where no breakpoint is:\n%s", text)
	}
	if !strings.Contains(text, "processor:lib:intake-order") {
		t.Errorf("where does not show the call of the block:\n%s", text)
	}

	// A breakpoint at one step of the block pauses there only.
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"debug", flowFile, "--break", "intake/stamp"}, strings.NewReader("continue\n"), &out, &errBuf); code != 0 {
		t.Fatalf("exit %d; stderr=%s", code, errBuf.String())
	}
	if text := out.String(); strings.Count(text, "Paused before step") != 1 || !strings.Contains(text, `Paused before step "intake/stamp"`) {
		t.Errorf("want one pause, before intake/stamp:\n%s", text)
	}
}
