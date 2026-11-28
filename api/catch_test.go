package api

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const catchFlow = `flow orders {
  message as in
    -> simplevalidator(expression: "${body} !contains 'decline'") as charge
         catch(maximumRedeliveries: 3, redeliveryDelay: 0) { setbody(expression: "charge failed") as failed-charge }
    -> simplevalidator(expression: "${body} !contains 'poison'") as check
    -> setbody(expression: "done") as out

  on error as fallback { setbody(expression: "fallback") as dead }
}
`

// loadText loads and starts DIL text in a runtime of its own, so that its
// error registry holds this flow's failures only.
func loadText(t *testing.T, src string) (*Runtime, *Flow) {
	t.Helper()
	rt, err := NewRuntime(ChannelConfig{})
	if err != nil {
		t.Fatal(err)
	}
	f, err := rt.LoadBytes([]byte(src), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Stop(); rt.Close() })
	return rt, f
}

func requestBody(t *testing.T, f *Flow, body string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m := f.NewMessage() // with a message id
	m[Body] = body
	reply, err := f.Request(ctx, m)
	return text(reply[Body]), err
}

// recorded waits until the runtime recorded n failures and returns them: the
// reply comes before the exchange ends.
func recorded(t *testing.T, rt *Runtime, n int) []ErrorRecord {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if got := rt.Errors("", 0); len(got) >= n {
			return got
		}
	}
	t.Fatalf("not %d failures recorded: %+v", n, rt.Errors("", 0))
	return nil
}

// TestCatchTakesTheFailuresOfItsStep runs the flow of a catch: a failure of
// charge is tried again and then takes the catch's route, a failure of another
// step takes the flow's handler. The error registry records both.
func TestCatchTakesTheFailuresOfItsStep(t *testing.T) {
	rt, f := loadText(t, catchFlow)
	if body, err := requestBody(t, f, "hello"); err != nil || body != "done" {
		t.Fatalf("good message: %q, %v", body, err)
	}
	if body, err := requestBody(t, f, "decline"); err != nil || body != "charge failed" {
		t.Fatalf("declined charge: %q, %v; want the catch's route", body, err)
	}
	if body, err := requestBody(t, f, "poison"); err != nil || body != "fallback" {
		t.Fatalf("poison: %q, %v; want the flow's handler", body, err)
	}
	got := recorded(t, rt, 2)
	if len(got) != 2 {
		t.Fatalf("records: %+v", got)
	}
	if c := got[0]; c.Flow != "orders" || c.Step != "charge" || c.Handler != "catch-1" || c.Attempts != 4 || c.Outcome != OutcomeHandled || c.MessageID == "" {
		t.Errorf("charge: %+v; want handled by catch-1 after 4 tries", c)
	}
	if c := got[1]; c.Step != "check" || c.Handler != "fallback" || c.Attempts != 1 || c.Outcome != OutcomeHandled || !strings.Contains(c.Error, "validation failed") {
		t.Errorf("check: %+v; want handled by fallback after 1 try", c)
	}
	if last := rt.Errors("orders", 1); len(last) != 1 || last[0].Step != "check" {
		t.Errorf("last: %+v", last)
	}
	if other := rt.Errors("nope", 0); len(other) != 0 {
		t.Errorf("other flow: %+v", other)
	}
}

// TestOnlyACatch: without a flow handler, another step's failure fails the
// message as before.
func TestOnlyACatch(t *testing.T) {
	rt, f := loadText(t, strings.Replace(catchFlow, `on error as fallback { setbody(expression: "fallback") as dead }`, "", 1))
	if body, err := requestBody(t, f, "decline"); err != nil || body != "charge failed" {
		t.Fatalf("declined charge: %q, %v; want the catch's route", body, err)
	}
	if _, err := requestBody(t, f, "poison"); err == nil || !strings.Contains(err.Error(), "step check") {
		t.Fatalf("poison: %v; want the failure of check", err)
	}
	got := recorded(t, rt, 2)
	if c := got[1]; c.Step != "check" || c.Handler != "" || c.Attempts != 1 || c.Outcome != OutcomeFailed {
		t.Errorf("check: %+v; want failed without a handler", c)
	}
}

// TestCatchInABranch: errorStep, and so a catch, takes the failure of a step
// in a router's branch.
func TestCatchInABranch(t *testing.T) {
	_, f := loadText(t, `flow branches {
  message as in
    -> content as r {
         when simple "${body} == 'x'" -> simplevalidator(expression: "${body} != 'x'") as inner
              catch { setbody(expression: "caught") as caught }
         otherwise -> setbody(expression: "other") as other
       }
  on error as fallback { setbody(expression: "fallback") as dead }
}`)
	if body, err := requestBody(t, f, "x"); err != nil || body != "caught" {
		t.Fatalf("x: %q, %v; want the catch's route", body, err)
	}
	if body, err := requestBody(t, f, "y"); err != nil || body != "other" {
		t.Fatalf("y: %q, %v", body, err)
	}
}

// TestCatchDiagnostics: the static checks see a catch as the error step it is,
// at the position of its keyword; a flow handler with the same errorStep after
// it is shadowed, and a catch matches its step, so never nothing.
func TestCatchDiagnostics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shadow.dil")
	src := `flow shadow {
  message as in
    -> setbody(expression: "x") as a catch { log }
    -> log as b catch as b-failed
  on error(errorStep: "a") as late
}
`
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareProgram(context.Background(), []ProgramSource{{Name: path, Path: path}}, ProgramLimits{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range prepared.Info().Flows {
		for _, d := range f.Flow.Diagnostics {
			got = append(got, fmt.Sprintf("%s %s %d:%d", d.Code, d.Step, d.Line, d.Col))
		}
	}
	if want := []string{"handler-shadowed late 5:3"}; !slices.Equal(got, want) {
		t.Fatalf("diagnostics %q, want %q", got, want)
	}
	for _, f := range prepared.Info().Flows {
		var ids []string
		for _, h := range f.Flow.ErrorHandlers {
			ids = append(ids, h.ID)
		}
		if want := []string{"catch-1", "b-failed", "late"}; !slices.Equal(ids, want) {
			t.Errorf("handlers %q, want %q", ids, want)
		}
	}
}

// TestErrorStepOfAnErrorRouteStepRoutesNothing shows why a step of an error
// route has no catch: a failure in an error route fails the message, whatever
// handler matches that step.
func TestErrorStepOfAnErrorRouteStepRoutesNothing(t *testing.T) {
	_, f := loadText(t, `flow routes {
  message as in -> simplevalidator(expression: "${body} != 'poison'") as check
  on error(errorStep: "dead") as h2 { setbody(expression: "h2") as h2-body }
  on error as fallback { simplevalidator(expression: "${body} != 'poison'") as dead }
}`)
	body, err := requestBody(t, f, "poison")
	if err == nil || !strings.Contains(err.Error(), "error route") || body == "h2" {
		t.Fatalf("poison: %q, %v; want the failure of the error route", body, err)
	}
}

// blockCatchFlow calls a block of three steps: the first counts how often it
// ran in the header seen, the second fails on a body with decline.
const blockCatchFlow = `processor guarded {
  parameters: []
  steps: [
    {id: "count", uri: "setheader", options: {name: "seen", value: "${header.seen}x"}}
    {id: "check", uri: "simplevalidator", options: {expression: "${body} !contains 'decline'"}}
    {id: "pass", uri: "setheader", options: {name: "passed", language: "constant", value: "yes"}}
  ]
}

flow orders {
  message as in
    -> processor:guarded as intake
         catch(maximumRedeliveries: 2, redeliveryDelay: 0) { setbody(language: "simple", expression: "failed after ${header.seen}") as failed }
    -> setbody(language: "simple", expression: "done ${header.seen} ${header.passed}") as out
}
`

// TestCatchOnABlock: the catch of a call of a block takes the failure of any
// of its steps. Only the step that fails is tried again, as often as the catch
// allows; the steps before it ran once and are not run again.
func TestCatchOnABlock(t *testing.T) {
	rt, f := loadText(t, blockCatchFlow)
	if body, err := requestBody(t, f, "hello"); err != nil || body != "done x yes" {
		t.Fatalf("good message: %q, %v", body, err)
	}
	if body, err := requestBody(t, f, "decline"); err != nil || body != "failed after x" {
		t.Fatalf("declined: %q, %v; want the catch's route, with the first step run once", body, err)
	}
	got := recorded(t, rt, 1)
	if c := got[0]; c.Flow != "orders" || c.Step != "intake/check" || c.Handler != "catch-1" || c.Attempts != 3 || c.Outcome != OutcomeHandled {
		t.Errorf("record: %+v; want step intake/check handled by catch-1 after 3 tries", c)
	}
}

// TestErrorHandlersOfABlock: errorStep takes a step of a block by its own id
// as well, and errorUri by the scheme of that step, not that of the call.
func TestErrorHandlersOfABlock(t *testing.T) {
	flow := blockCatchFlow[:strings.Index(blockCatchFlow, "flow orders")]
	for _, handler := range []string{
		`on error(errorStep: "intake/check") as h { setbody(expression: "handled") as note }`,
		`on error(errorStep: "intake") as h { setbody(expression: "handled") as note }`,
		`on error(errorUri: "simplevalidator") as h { setbody(expression: "handled") as note }`,
	} {
		_, f := loadText(t, flow+"flow orders {\n  message as in -> processor:guarded as intake -> setbody(expression: \"done\") as out\n  "+handler+"\n}\n")
		if body, err := requestBody(t, f, "decline"); err != nil || body != "handled" {
			t.Errorf("%s: %q, %v; want the handler's route", handler, body, err)
		}
	}
	for _, handler := range []string{
		`on error(errorStep: "intake/count") as h { setbody(expression: "handled") as note }`,
		`on error(errorUri: "processor") as h { setbody(expression: "handled") as note }`,
	} {
		_, f := loadText(t, flow+"flow orders {\n  message as in -> processor:guarded as intake -> setbody(expression: \"done\") as out\n  "+handler+"\n}\n")
		if _, err := requestBody(t, f, "decline"); err == nil || !strings.Contains(err.Error(), "step intake/check") {
			t.Errorf("%s: %v; want the failure of intake/check, which the handler does not take", handler, err)
		}
	}
}
