package api

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunTestsExampleOrders(t *testing.T) {
	path := filepath.Join("testdata", "testing", "orders_test.dil")
	report, err := RunTests(context.Background(), []ProgramSource{{Name: path, Path: path}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("RunTests failed: %v", err)
	}
	if report.Total != 2 || report.Passed != 2 || report.Failed != 0 {
		t.Fatalf("expected 2/2 passed, got %+v", report)
	}
	for _, r := range report.Results {
		if !r.Passed || len(r.Trace) == 0 {
			t.Fatalf("expected passed test with trace: %+v", r)
		}
	}
}

func TestRunTestsMockSQLAndAssertions(t *testing.T) {
	src := `flow lookup {
  "https://127.0.0.1:9443/lookup" as src
  -> sql(query: "SELECT name FROM users WHERE id = 1", connectionType: "postgres", host: "db.internal", database: "app") as queryDb
  -> setheader(name: "source", language: "constant", value: "db") as tag
  -> passthrough as done
}

test "mocked sql structured body and headers" {
  flow: "lookup"
  mocks: [
    {
      step: "queryDb"
      body: "{\"name\":\"Ada\",\"count\":2}"
      headers: {rows: 1}
      called: 1
    }
  ]
  expect: {
    status: "ok"
    body: {name: "Ada", count: 2}
    headers: {source: "db", rows: 1}
    trailContains: ["action:queryDb", "done"]
  }
}

test "failing assertions and called mismatch" {
  flow: "lookup"
  mocks: [
    {
      step: "queryDb"
      body: "actual-body"
      called: 2
    }
  ]
  expect: {
    status: "ok"
    body: "expected-body"
    bodyContains: "missing-sub"
    headers: {source: "wrong", absentHeader: "x"}
    trailContains: ["nonexistent-step"]
  }
}

test "mock unknown step fails cleanly" {
  flow: "lookup"
  mocks: [
    {step: "doesNotExist", body: "x"}
  ]
  expect: {status: "ok"}
}

test "unhandled error status" {
  flow: "lookup"
  mocks: [
    {step: "queryDb", error: "connection refused"}
  ]
  expect: {
    status: "error"
    errorContains: "connection refused"
  }
}
`
	report, err := RunTests(context.Background(), []ProgramSource{{Name: "sql_test.dil", Data: []byte(src)}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("RunTests failed: %v", err)
	}
	if report.Total != 4 || report.Passed != 2 || report.Failed != 2 {
		t.Fatalf("expected 4 total (2 passed, 2 failed), got %+v", report)
	}
	if !report.Results[0].Passed {
		t.Fatalf("test 0 should pass, failures: %v", report.Results[0].Failures)
	}
	if report.Results[1].Passed {
		t.Fatal("test 1 should fail")
	}
	joined := strings.Join(report.Results[1].Failures, "\n")
	for _, want := range []string{"body:", "expected substring", `header "source"`, `header "absentHeader": missing`, "trail:", `mock "queryDb": expected 2 call(s), got 1`} {
		if !strings.Contains(joined, want) {
			t.Fatalf("test 1 failures missing %q:\n%s", want, joined)
		}
	}
	if report.Results[2].Passed || !strings.Contains(strings.Join(report.Results[2].Failures, "\n"), `unknown step "doesNotExist"`) {
		t.Fatalf("test 2 should fail on unknown mock step: %+v", report.Results[2])
	}
	if !report.Results[3].Passed {
		t.Fatalf("test 3 should pass on expected error status, failures: %v", report.Results[3].Failures)
	}
}

func TestRunTestsHermeticCapabilitySandbox(t *testing.T) {
	src := `flow externalCall {
  message:externalCall as src
  -> "https://api.example.com/v1/items"(httpMethod: "GET") as fetch
  -> passthrough as done
}

test "unmocked https step is rejected" {
  flow: "externalCall"
  expect: {status: "ok"}
}
`
	report, err := RunTests(context.Background(), []ProgramSource{{Name: "cap_test.dil", Data: []byte(src)}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("RunTests returned error: %v", err)
	}
	if report.Total != 1 || report.Failed != 1 {
		t.Fatalf("expected 1 failed test, got %+v", report)
	}
	msg := strings.Join(report.Results[0].Failures, "\n")
	if !strings.Contains(msg, `step "fetch" requires net.connect api.example.com:443`) || !strings.Contains(msg, "add a mock") {
		t.Fatalf("expected actionable capability failure, got: %s", msg)
	}
}

func TestRunTestsEmptyAndNullBodyExpectations(t *testing.T) {
	src := `flow blank {
  message:blank as src
  -> setbody(language: "constant", expression: "") as clear
  -> passthrough as done
}

test "expects empty string body" {
  flow: "blank"
  input: {body: "non-empty"}
  expect: {
    status: "ok"
    body: ""
  }
}

test "expects null body from mock" {
  flow: "blank"
  mocks: [
    {step: "clear", body: null}
  ]
  expect: {
    status: "ok"
    body: null
  }
}
`
	report, err := RunTests(context.Background(), []ProgramSource{{Name: "blank.dil", Data: []byte(src)}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("RunTests failed: %v", err)
	}
	if report.Total != 2 || report.Passed != 2 {
		t.Fatalf("expected 2/2 passed, got %+v", report)
	}
}

func TestRunTestsImportsExcludeLibraryTests(t *testing.T) {
	dir := t.TempDir()
	libPath := filepath.Join(dir, "lib.dil")
	testPath := filepath.Join(dir, "suite_test.dil")

	libSrc := `flow shout {
  message:shout as src
  -> setbody(language: "simple", expression: "${uppercase(${body})}") as upper
  -> passthrough as done
}

test "library internal test" {
  flow: "shout"
  input: {body: "lib"}
  expect: {body: "LIB"}
}
`
	suiteSrc := `import "./lib.dil" as lib

test "suite test" {
  flow: "shout"
  input: {body: "suite"}
  expect: {body: "SUITE"}
}
`
	if err := os.WriteFile(libPath, []byte(libSrc), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(testPath, []byte(suiteSrc), 0644); err != nil {
		t.Fatal(err)
	}

	// Passing only suite_test.dil runs ONLY suite_test.dil's tests, not lib.dil's.
	report, err := RunTests(context.Background(), []ProgramSource{{Name: testPath, Path: testPath}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("RunTests failed: %v", err)
	}
	if report.Total != 1 || report.Passed != 1 || report.Results[0].Name != "suite test" {
		t.Fatalf("expected only suite test to run, got %+v", report)
	}

	// Passing both runs both.
	reportBoth, err := RunTests(context.Background(), []ProgramSource{
		{Name: libPath, Path: libPath},
		{Name: testPath, Path: testPath},
	}, ProgramLimits{})
	if err != nil {
		t.Fatalf("RunTests both failed: %v", err)
	}
	if reportBoth.Total != 2 || reportBoth.Passed != 2 {
		t.Fatalf("expected 2/2 passed when both files passed, got %+v", reportBoth)
	}
}

// TestRunTestsExampleBlocks runs the example of a step assembled from blocks,
// api/testdata/blocks: its tests pass and the trail has the steps of the block.
func TestRunTestsExampleBlocks(t *testing.T) {
	path := filepath.Join("testdata", "blocks", "orders_test.dil")
	report, err := RunTests(context.Background(), []ProgramSource{{Name: path, Path: path}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("RunTests failed: %v", err)
	}
	if report.Total != 5 || report.Passed != 5 || report.Failed != 0 {
		t.Fatalf("expected 5/5 passed, got %+v", report)
	}
	var steps []string
	for _, s := range report.Results[0].Trace {
		steps = append(steps, s.StepID)
	}
	if got := strings.Join(steps, " "); got != "intake/check intake/stamp intake/shape enqueue" {
		t.Errorf("trace = %q, want the steps of the block and the step after it", got)
	}

	// The flow file alone is valid, and describes the steps of the block as such.
	info, err := InspectProgram(filepath.Join("testdata", "blocks", "orders.dil"))
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Diagnostics) != 0 {
		t.Errorf("diagnostics = %v, want none", info.Diagnostics)
	}
	var blocks []string
	for _, s := range info.Flows[0].Flow.Steps {
		if s.Block != "" {
			blocks = append(blocks, s.ID+" of "+s.Block+" by "+s.Processor.Name)
		}
	}
	if got := strings.Join(blocks, ", "); got != "intake/check of intake by intake-order, intake/stamp of intake by intake-order, intake/shape of intake by intake-order" {
		t.Errorf("steps of blocks = %q", got)
	}
}

// TestRunTestsMockBlocks: a mock that names a block mocks the block as a whole,
// a mock that names one of its steps that step, and both count their calls.
func TestRunTestsMockBlocks(t *testing.T) {
	src := `processor fetch {
  parameters: []
  steps: [
    {id: "call", uri: "https://api.example.com/orders", options: {trustStoreFile: ""}}
    {id: "tag", uri: "setheader", options: {name: "tagged", language: "constant", value: "yes"}}
  ]
}

flow lookup {
  message as src
  -> processor:fetch as remote
  -> passthrough as done
}

test "the block is mocked" {
  flow: "lookup"
  mocks: [{step: "remote", body: "mocked", headers: {from: "block"}, called: 1}]
  expect: {status: "ok", body: "mocked", headers: {from: "block"}, trailContains: ["remote", "action:remote", "remote/tag", "done"]}
}

test "a step of the block is mocked" {
  flow: "lookup"
  mocks: [{step: "remote/call", body: "called", called: 1}]
  expect: {status: "ok", body: "called", headers: {tagged: "yes"}, trailContains: ["remote/call"]}
}

test "the mock of a step wins over the mock of its block" {
  flow: "lookup"
  mocks: [
    {step: "remote", body: "block", called: 1}
    {step: "remote/tag", headers: {tagged: "by the mock"}, called: 1}
  ]
  expect: {status: "ok", body: "block", headers: {tagged: "by the mock"}}
}

test "a failing mock of the block fails its first step" {
  flow: "lookup"
  mocks: [{step: "remote", error: "down", called: 1}]
  expect: {status: "error", errorContains: "step remote/call: down"}
}

test "without a mock the block is not hermetic" {
  flow: "lookup"
  expect: {status: "ok"}
}

test "a block that is not there" {
  flow: "lookup"
  mocks: [{step: "remotes", body: "x"}]
  expect: {status: "ok", trailContains: ["remotes"]}
}
`
	path := filepath.Join(t.TempDir(), "blocks.dil")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	report, err := RunTests(context.Background(), []ProgramSource{{Name: path, Path: path}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("RunTests failed: %v", err)
	}
	if report.Total != 6 || report.Passed != 4 {
		t.Fatalf("expected 4 of 6 passed, got %+v", report)
	}
	for _, r := range report.Results[:4] {
		if !r.Passed {
			t.Errorf("%s: %v", r.Name, r.Failures)
		}
	}
	if r := report.Results[4]; len(r.Failures) != 1 || !strings.Contains(r.Failures[0], `step "remote/call" requires net.connect api.example.com:443`) {
		t.Errorf("%s: %v, want the capability of the step of the block", r.Name, r.Failures)
	}
	if r := report.Results[5]; len(r.Failures) != 1 || !strings.Contains(r.Failures[0], `mock references unknown step "remotes"`) {
		t.Errorf("%s: %v, want an unknown step", r.Name, r.Failures)
	}

	// The debugger marks the steps of a mocked block as mocked.
	prepared, err := PrepareProgram(context.Background(), []ProgramSource{{Name: path, Path: path}}, ProgramLimits{})
	if err != nil {
		t.Fatal(err)
	}
	info, err := prepared.ResolveDebugInfo(DebugOptions{TestName: "the block is mocked"})
	if err != nil || len(info.MockedSteps) != 2 || !info.MockedSteps["remote/call"] || !info.MockedSteps["remote/tag"] {
		t.Errorf("mocked steps = %+v (%v), want the two steps of the block", info, err)
	}
}
