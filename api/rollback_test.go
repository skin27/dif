package api

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"dif/engine"
	"dif/internal/channels"
	"dif/internal/history"
	"dif/message"
	stepdef "dif/steps/definition"
)

func TestRuntimeAutoRollbackWithStoreUndoAndHistory(t *testing.T) {
	dir := t.TempDir()
	rt, err := NewRuntime(ChannelConfig{
		Directory: dir,
		History:   &HistoryConfig{Record: channels.HistoryRecordAll},
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer rt.Close()

	src := `store inventory { durable: true }
store audit { durable: true }

flow checkout(history: true, rollback: "auto") {
  message as in
    -> store:inventory(operation: "put", key: "${header.sku}", value: "${header.newQty}", compensate: true) as reserve-local
    -> setheader(name: "reservationId", language: "simple", value: "RES-88") as reserve
         compensate as undo-reserve {
           store:audit(operation: "put", key: "release", value: "${header.reservationId}:${header.rollback.step}:${header.rollback.mode}") as record-release
             -> log as release-done
         }
    -> setheader(name: "chargeId", language: "simple", value: "CHG-42") as charge
         compensate as undo-charge {
           store:audit(operation: "put", key: "refund", value: "${header.chargeId}:${header.rollback.failedStep}") as record-refund
             -> log as refund-done
         }
    -> simplevalidator(expression: "${header.allowShip} == 'yes'") as ship
    -> log as done
}
`
	prog, err := PrepareProgram(context.Background(), []ProgramSource{{Name: "checkout.dil", Data: []byte(src)}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("PrepareProgram: %v", err)
	}
	loaded, err := prog.Load(context.Background(), rt, nil, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	fl := loaded.Flows[0]
	if err := fl.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer fl.Stop()

	// Seed inventory[SKU-1] = "100".
	inv := rt.channels.Store("inventory")
	if inv == nil {
		t.Fatalf("inventory store not found")
	}
	if err := inv.Put("SKU-1", "100"); err != nil {
		t.Fatalf("seed inventory: %v", err)
	}

	msg := message.New("order")
	msg["sku"] = "SKU-1"
	msg["newQty"] = "95"
	msg["allowShip"] = "no"
	_, err = fl.Request(context.Background(), msg)
	if err == nil {
		t.Fatalf("expected ship failure")
	}

	// Store inventory must be restored automatically to "100"!
	if v, ok, _ := inv.Get("SKU-1"); !ok || v != "100" {
		t.Fatalf("inventory[SKU-1] = %v (ok=%v), want 100", v, ok)
	}
	// Audit store must record both compensations with exact post-step state & rollback headers.
	audit := rt.channels.Store("audit")
	if v, ok, _ := audit.Get("refund"); !ok || v != "CHG-42:ship" {
		t.Fatalf("audit[refund] = %v (ok=%v), want CHG-42:ship", v, ok)
	}
	if v, ok, _ := audit.Get("release"); !ok || v != "RES-88:reserve:auto" {
		t.Fatalf("audit[release] = %v (ok=%v), want RES-88:reserve:auto", v, ok)
	}

	// History timeline must include compensating, compensated, and exchange.rolled_back.
	mid, _ := msg[message.MessageID].(string)
	tl, err := rt.History().Timeline(context.Background(), HistoryFilter{MessageID: mid})
	if err != nil {
		t.Fatalf("Timeline: %v", err)
	}
	var statuses []string
	for _, tr := range tl {
		statuses = append(statuses, tr.Status)
	}
	if !slices.Contains(statuses, history.StatusCompensating) || !slices.Contains(statuses, history.StatusCompensated) {
		t.Fatalf("timeline missing compensation statuses: %v", statuses)
	}
	if statuses[len(statuses)-1] != history.StatusExchangeRolledBack {
		t.Fatalf("final status = %q, want %q (all: %v)", statuses[len(statuses)-1], history.StatusExchangeRolledBack, statuses)
	}
}

func TestRuntimeManualRollbackDryRunIdempotencyAndToStep(t *testing.T) {
	dir := t.TempDir()
	rt, err := NewRuntime(ChannelConfig{
		Directory: dir,
		History:   &HistoryConfig{Record: channels.HistoryRecordAll},
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer rt.Close()

	src := `store audit { durable: true }

flow checkout(history: true, rollback: "manual") {
  message as in
    -> setheader(name: "reservationId", language: "simple", value: "RES-1") as reserve
         compensate as undo-reserve {
           store:audit(operation: "put", key: "release:${header.Message-Id}", value: "${header.reservationId}:${header.rollback.mode}") as rec-release
             -> log as release-done
         }
    -> setheader(name: "chargeId", language: "simple", value: "CHG-1") as charge
         compensate as undo-charge {
           store:audit(operation: "put", key: "refund:${header.Message-Id}", value: "${header.chargeId}:${header.rollback.mode}") as rec-refund
             -> log as refund-done
         }
    -> simplevalidator(expression: "${header.allowShip} == 'yes'") as ship
    -> log as done
}
`
	prog, err := PrepareProgram(context.Background(), []ProgramSource{{Name: "manual.dil", Data: []byte(src)}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("PrepareProgram: %v", err)
	}
	loaded, err := prog.Load(context.Background(), rt, nil, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	fl := loaded.Flows[0]
	if err := fl.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer fl.Stop()

	lookup := func(id string) (*engine.Runner, error) {
		if id == fl.ID() {
			return fl.Runner, nil
		}
		return nil, &engine.NotFoundError{ID: id}
	}

	// 1. Failing message in manual mode -> does NOT auto-rollback.
	msg1 := message.New("order-fail")
	msg1["allowShip"] = "no"
	if _, err := fl.Request(context.Background(), msg1); err == nil {
		t.Fatalf("expected failure")
	}
	mid1 := msg1[message.MessageID].(string)
	audit := rt.channels.Store("audit")
	if _, ok, _ := audit.Get("refund:" + mid1); ok {
		t.Fatalf("manual mode must not auto-compensate")
	}

	// Dry run plans [charge, reserve] without executing.
	dry, err := rt.Rollback(context.Background(), lookup, RollbackRequest{MessageID: mid1, DryRun: true})
	if err != nil {
		t.Fatalf("DryRun Rollback: %v", err)
	}
	if !dry.DryRun || len(dry.Items) != 1 || !slices.Equal(dry.Items[0].Steps, []string{"charge", "reserve"}) {
		t.Fatalf("unexpected dry run report: %+v", dry)
	}
	if _, ok, _ := audit.Get("refund:" + mid1); ok {
		t.Fatalf("dry run must not execute compensations")
	}

	// Real rollback unwinds charge then reserve.
	rep, err := rt.Rollback(context.Background(), lookup, RollbackRequest{MessageID: mid1})
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if len(rep.Items) != 1 || rep.Items[0].Outcome != RollbackCompleted || rep.Items[0].NewState == "" {
		t.Fatalf("unexpected rollback report: %+v", rep)
	}
	if v, ok, _ := audit.Get("refund:" + mid1); !ok || v != "CHG-1:manual" {
		t.Fatalf("audit refund = %v (ok=%v)", v, ok)
	}
	if v, ok, _ := audit.Get("release:" + mid1); !ok || v != "RES-1:manual" {
		t.Fatalf("audit release = %v (ok=%v)", v, ok)
	}

	// Re-running rollback is idempotent: skips already-compensated steps!
	rep2, err := rt.Rollback(context.Background(), lookup, RollbackRequest{MessageID: mid1})
	if err != nil {
		t.Fatalf("second Rollback: %v", err)
	}
	if len(rep2.Items) != 1 || rep2.Items[0].Skipped != "already rolled back" || !slices.Equal(rep2.Items[0].SkippedSteps, []string{"charge", "reserve"}) {
		t.Fatalf("expected idempotent skip, got: %+v", rep2)
	}

	// 2. Completed message with --to reserve --force -> unwinds only charge, leaves reserve intact!
	msg2 := message.New("order-ok")
	msg2["allowShip"] = "yes"
	if _, err := fl.Request(context.Background(), msg2); err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	mid2 := msg2[message.MessageID].(string)

	// Without --force, completed execution is skipped.
	skipRep, err := rt.Rollback(context.Background(), lookup, RollbackRequest{MessageID: mid2, To: "reserve"})
	if err != nil {
		t.Fatalf("Rollback without force: %v", err)
	}
	if len(skipRep.Items) != 1 || !strings.Contains(skipRep.Items[0].Skipped, "force") {
		t.Fatalf("expected skip asking for force, got %+v", skipRep)
	}

	// With --force and --to reserve, only charge is compensated!
	toRep, err := rt.Rollback(context.Background(), lookup, RollbackRequest{MessageID: mid2, To: "reserve", Force: true})
	if err != nil {
		t.Fatalf("Rollback --to reserve --force: %v", err)
	}
	if len(toRep.Items) != 1 || toRep.Items[0].Outcome != RollbackCompleted || !slices.Equal(toRep.Items[0].Steps, []string{"charge"}) {
		t.Fatalf("unexpected --to reserve report: %+v", toRep)
	}
	if v, ok, _ := audit.Get("refund:" + mid2); !ok || v != "CHG-1:manual" {
		t.Fatalf("expected refund for msg2, got %v (ok=%v)", v, ok)
	}
	if _, ok, _ := audit.Get("release:" + mid2); ok {
		t.Fatalf("reserve should stay intact with --to reserve")
	}
}

func TestRollbackCrashRecoverySkipsAlreadyCompensatedSteps(t *testing.T) {
	// Simulate a crash after charge was compensated, leaving reserve uncompensated
	// and no terminal exchange.rolled_back record.
	dir := t.TempDir()
	histDir := filepath.Join(dir, channels.HistoryDirectory)
	w, err := history.Open(histDir, history.Options{})
	if err != nil {
		t.Fatalf("history.Open: %v", err)
	}
	m0 := message.New("order")
	mid := m0[message.MessageID].(string)
	s0 := w.Append(history.Entry{Flow: "checkout", Step: "in", Kind: "source", Status: history.StatusReceived, After: m0, Full: true, Link: -1})
	m1 := m0.Copy()
	m1["reservationId"] = "RES-CRASH"
	s1 := w.Append(history.Entry{Exec: s0, Parent: s0, Flow: "checkout", Step: "reserve", Kind: "action", Status: history.StatusCompleted, Before: m0, After: m1, Link: -1})
	m2 := m1.Copy()
	m2["chargeId"] = "CHG-CRASH"
	s2 := w.Append(history.Entry{Exec: s0, Parent: s1, Flow: "checkout", Step: "charge", Kind: "action", Status: history.StatusCompleted, Before: m1, After: m2, Link: -1})
	s3 := w.Append(history.Entry{Exec: s0, Parent: s2, Flow: "checkout", Step: "ship", Kind: "action", Status: history.StatusFailed, Error: "crash", After: m2, Link: -1})
	// Charge was compensated before the crash; reserve was not, and no exchange.* end was written.
	s4 := w.Append(history.Entry{Exec: s0, Parent: s3, Joins: []string{s2}, Flow: "checkout", Step: "charge", Kind: "action", Status: history.StatusCompensating, After: m2, Full: true, Link: -1})
	_ = w.Append(history.Entry{Exec: s0, Parent: s4, Joins: []string{s2}, Flow: "checkout", Step: "charge", Kind: "action", Status: history.StatusCompensated, MessageID: mid, Link: -1, Commit: true})
	if err := w.Close(); err != nil {
		t.Fatalf("w.Close: %v", err)
	}

	// Open a fresh runtime AFTER the crash (rt.started is after s0.Time).
	rt, err := NewRuntime(ChannelConfig{
		Directory: dir,
		History:   &HistoryConfig{Record: channels.HistoryRecordAll},
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer rt.Close()

	src := `store audit { durable: true }

flow checkout(history: true, rollback: "auto") {
  message as in
    -> setheader(name: "reservationId", language: "simple", value: "RES-X") as reserve
         compensate as undo-reserve {
           store:audit(operation: "put", key: "release", value: "${header.reservationId}") as rec-release
             -> log as release-done
         }
    -> setheader(name: "chargeId", language: "simple", value: "CHG-X") as charge
         compensate as undo-charge {
           store:audit(operation: "put", key: "refund", value: "${header.chargeId}") as rec-refund
             -> log as refund-done
         }
    -> log as ship
}
`
	prog, err := PrepareProgram(context.Background(), []ProgramSource{{Name: "crash.dil", Data: []byte(src)}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("PrepareProgram: %v", err)
	}
	loaded, err := prog.Load(context.Background(), rt, nil, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	fl := loaded.Flows[0]
	if err := fl.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer fl.Stop()

	lookup := func(id string) (*engine.Runner, error) {
		return fl.Runner, nil
	}

	rep, err := rt.Rollback(context.Background(), lookup, RollbackRequest{MessageID: mid, Incomplete: true})
	if err != nil {
		t.Fatalf("Rollback incomplete: %v", err)
	}
	if len(rep.Items) != 1 || rep.Items[0].Outcome != RollbackCompleted {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if !slices.Equal(rep.Items[0].SkippedSteps, []string{"charge"}) || !slices.Equal(rep.Items[0].Steps, []string{"reserve"}) {
		t.Fatalf("expected charge skipped and only reserve compensated, got skipped=%v steps=%v", rep.Items[0].SkippedSteps, rep.Items[0].Steps)
	}
	audit := rt.channels.Store("audit")
	if _, ok, _ := audit.Get("refund"); ok {
		t.Fatalf("charge was already compensated and must not run again")
	}
	if v, ok, _ := audit.Get("release"); !ok || v != "RES-CRASH" {
		t.Fatalf("reserve compensation must use reconstructed RES-CRASH state, got %v (ok=%v)", v, ok)
	}
}

func TestCompensatePolicyCapabilitiesAndTestRunner(t *testing.T) {
	src := `flow checkout(rollback: "auto") {
  message as in
    -> https://warehouse.example:443/reserve as reserve
         compensate as undo-reserve {
           https://warehouse.example:443/release as release-warehouse
         }
    -> https://shipping.example:443/ship as ship
}

test rollback-on-ship-failure {
  flow: "checkout"
  input: { body: "order-1" }
  mocks: [
    { step: "reserve", headers: { reservationId: "RES-7" }, called: 1 }
    { step: "ship", error: "carrier down", called: 1 }
    { step: "release-warehouse", called: 1 }
  ]
  expect: {
    status: "error"
    errorContains: "carrier down"
    trailContains: ["release-warehouse"]
  }
}
`
	prog, err := PrepareProgram(context.Background(), []ProgramSource{{Name: "test.dil", Data: []byte(src)}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("PrepareProgram: %v", err)
	}

	// Empty policy must catch external net.connect inside release-warehouse (compensate route)!
	emptyPolicy, err := NewPolicy(nil)
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	diags := prog.Info().CheckPolicy(emptyPolicy)
	foundCompCap := false
	for _, d := range diags {
		if d.Step == "release-warehouse" && d.Code == CodeNotPermitted {
			foundCompCap = true
		}
	}
	if !foundCompCap {
		t.Fatalf("expected not-permitted diagnostic for compensate step release-warehouse, got %+v", diags)
	}

	// Declarative test runner must mock compensate steps and pass!
	report, err := prog.RunTests(context.Background())
	if err != nil {
		t.Fatalf("RunTests: %v", err)
	}
	if report.Total != 1 || report.Passed != 1 {
		t.Fatalf("RunTests failed: %+v", report)
	}
}

func TestFlowcheckValidatesCompensateHeaders(t *testing.T) {
	src := `flow checkout {
  timer:t(period: 1000) as in
    -> setheader(name: "resId", language: "simple", value: "R1") as reserve
         compensate as undo-reserve {
           setbody(language: "simple", expression: "${header.resId}-${header.rollback.step}-${header.neverSet}") as build-undo
             -> log as done-undo
         }
    -> log as done
}
`
	prog, err := PrepareProgram(context.Background(), []ProgramSource{{Name: "check.dil", Data: []byte(src)}}, ProgramLimits{})
	if err != nil {
		t.Fatalf("PrepareProgram: %v", err)
	}
	diags := prog.Info().Flows[0].Flow.Diagnostics
	var headerWarns []string
	for _, d := range diags {
		if d.Step == "build-undo" && d.Code == "header-not-set" {
			headerWarns = append(headerWarns, d.Message)
		}
	}
	if len(headerWarns) != 1 || !strings.Contains(headerWarns[0], "neverSet") {
		t.Fatalf("expected single header-not-set warning for neverSet only (not resId or rollback.step), got: %v", headerWarns)
	}
}

func TestRollbackOptionEnumDiagnostic(t *testing.T) {
	src := `flow bad(rollback: "invalid") {
  message as in -> log as out
}`
	_, err := PrepareProgram(context.Background(), []ProgramSource{{Name: "bad.dil", Data: []byte(src)}}, ProgramLimits{})
	if err == nil {
		t.Fatalf("expected validation error")
	}
	var de *DiagnosticsError
	if !errors.As(err, &de) || len(de.Diagnostics) == 0 {
		t.Fatalf("expected DiagnosticsError, got %T: %v", err, err)
	}
	d := de.Diagnostics[0]
	if d.Code != CodeOptionEnum || d.Option != "rollback" || d.Line != 1 {
		t.Fatalf("unexpected diagnostic: %+v", d)
	}
	_ = stepdef.Action
}
