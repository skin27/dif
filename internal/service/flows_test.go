package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dif/api"
	"dif/engine"
	stepdef "dif/steps/definition"
)

// startGateway runs a service in gateway mode until the test ends, and
// returns it, its registry and a function that stops it and returns what Run
// returned. configure, if not nil, changes the options first.
func startGateway(t *testing.T, logs io.Writer, configure func(*Options), args ...string) (*Service, *flows, func() error) {
	t.Helper()
	if logs == nil {
		logs = io.Discard
	}
	o := options(t, append([]string{"--gateway-address", "127.0.0.1:0", "--shutdown-timeout=2s"}, args...)...)
	if configure != nil {
		configure(&o)
	}
	s := New(o, logs)
	cancel, done := startService(t, s)
	await(t, func() bool { ready, _, _, _ := s.snapshot(); return ready })
	f := s.installed()
	if f == nil {
		t.Fatal("gateway mode has no registry")
	}
	return s, f, func() error { t.Helper(); cancel(); return finish(t, done) }
}

// install installs a flow and fails the test when it is not installed.
func install(t *testing.T, f *flows, id string, dil []byte) *InstallReport {
	t.Helper()
	rep := f.Install(id, dil, time.Second)
	if rep.Err != nil {
		t.Fatalf("install %s: %v (stage %s, diagnostics %v)", id, rep.Err, rep.Stage, rep.Diagnostics)
	}
	return rep
}

// stateOf returns the state of an installed flow; ok false when it is not.
func stateOf(f *flows, id string) FlowState {
	st, _ := f.Get(id)
	return st
}

// step is an action step with an id of its own, for flows with several.
func step(id, uri string, opts map[string]any) map[string]any {
	return map[string]any{"id": id, "type": "action", "uri": uri, "options": opts}
}

// get answers a GET of the monitor of s.
func get(s *Service, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestGatewayStartsEmptyAndReady(t *testing.T) {
	s, f, stop := startGateway(t, nil, nil)
	if rec := get(s, "/readyz"); rec.Code != http.StatusOK {
		t.Fatalf("/readyz: %d", rec.Code)
	}
	var status struct {
		Ready bool              `json:"ready"`
		Flows []json.RawMessage `json:"flows"`
	}
	if err := json.Unmarshal(get(s, "/status").Body.Bytes(), &status); err != nil || !status.Ready || len(status.Flows) != 0 {
		t.Fatalf("/status: %+v, %v", status, err)
	}
	if list := f.List(); len(list) != 0 {
		t.Fatalf("flows: %+v", list)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if err := f.Start("any"); !errors.Is(err, ErrStopping) {
		t.Fatalf("operation after shutdown: %v", err)
	}
}

func TestGatewayOptions(t *testing.T) {
	none := func(string) string { return "" }
	for _, args := range [][]string{
		{"--file", "a.json"},
		{"--dir", "flows"},
		{"--url", "https://example.com/flow.json"},
		{"--watch"},
		{"--sha256", strings.Repeat("ab", 32)},
	} {
		_, err := ParseOptions(append([]string{"--gateway-address", ":8080"}, args...), none, false)
		if err == nil || !strings.Contains(err.Error(), "gateway-address excludes") {
			t.Errorf("gateway with %v: %v", args, err)
		}
	}
	if _, err := ParseOptions([]string{"--gateway-address", " "}, none, false); err == nil {
		t.Error("blank gateway address accepted")
	}
	if _, err := ParseOptions(nil, none, false); err == nil || !strings.Contains(err.Error(), "provide at least one") {
		t.Errorf("without gateway and inputs: %v", err)
	}
	o, err := ParseOptions([]string{"--gateway-address", ":8080"}, none, false)
	if err != nil || o.GatewayAddress != ":8080" {
		t.Errorf("gateway: %+v, %v", o, err)
	}
	env := func(k string) string { return map[string]string{"DIF_GATEWAY_ADDRESS": ":9090"}[k] }
	if o, err := ParseOptions(nil, env, false); err != nil || o.GatewayAddress != ":9090" {
		t.Errorf("gateway from the environment: %+v, %v", o, err)
	}
	if o, err := ParseOptions([]string{"--gateway-address=:7070"}, env, false); err != nil || o.GatewayAddress != ":7070" {
		t.Errorf("flag over environment: %+v, %v", o, err)
	}
	config := filepath.Join(t.TempDir(), "service.json")
	if err := os.WriteFile(config, []byte(`{"gatewayAddress":":6060"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if o, err := ParseOptions([]string{"--config", config}, none, false); err != nil || o.GatewayAddress != ":6060" {
		t.Errorf("gateway from the configuration: %+v, %v", o, err)
	}
	// validate has no gateway mode: not the flag, not the variable, not the configuration.
	if _, err := ParseOptions([]string{"--gateway-address", ":8080", "--file", "a.json"}, none, true); err == nil || !strings.Contains(err.Error(), "unknown option --gateway-address") {
		t.Errorf("validate with the flag: %v", err)
	}
	if o, err := ParseOptions([]string{"--config", config, "--file", "a.json"}, env, true); err != nil || o.GatewayAddress != "" {
		t.Errorf("validate with a gateway configuration: %+v, %v", o, err)
	}
	if !strings.Contains(Usage, "--gateway-address") {
		t.Error("usage does not list --gateway-address")
	}

	// --install-dir: only with a gateway, run only.
	for _, args := range [][]string{{"--install-dir", "installed"}, {"--install-dir", "installed", "--file", "a.json"}} {
		if _, err := ParseOptions(args, none, false); err == nil || !strings.Contains(err.Error(), "install-dir requires gateway-address") {
			t.Errorf("%v: %v", args, err)
		}
	}
	if _, err := ParseOptions([]string{"--gateway-address", ":8080", "--install-dir", " "}, none, false); err == nil {
		t.Error("blank install dir accepted")
	}
	if o, err := ParseOptions([]string{"--gateway-address", ":8080", "--install-dir", "installed"}, none, false); err != nil || o.InstallDir != "installed" {
		t.Errorf("install dir: %+v, %v", o, err)
	}
	dirEnv := func(k string) string {
		return map[string]string{"DIF_GATEWAY_ADDRESS": ":9090", "DIF_INSTALL_DIR": "from-env"}[k]
	}
	if o, err := ParseOptions(nil, dirEnv, false); err != nil || o.InstallDir != "from-env" {
		t.Errorf("install dir from the environment: %+v, %v", o, err)
	}
	if o, err := ParseOptions([]string{"--install-dir=from-flag"}, dirEnv, false); err != nil || o.InstallDir != "from-flag" {
		t.Errorf("flag over environment: %+v, %v", o, err)
	}
	if _, err := ParseOptions(nil, func(k string) string { return map[string]string{"DIF_INSTALL_DIR": "x"}[k] }, false); err == nil || !strings.Contains(err.Error(), "install-dir requires gateway-address") {
		t.Errorf("install dir from the environment without a gateway: %v", err)
	}
	stored := filepath.Join(t.TempDir(), "service.json")
	if err := os.WriteFile(stored, []byte(`{"gatewayAddress":":6060","installDir":"from-config"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if o, err := ParseOptions([]string{"--config", stored}, none, false); err != nil || o.InstallDir != "from-config" {
		t.Errorf("install dir from the configuration: %+v, %v", o, err)
	}
	if _, err := ParseOptions([]string{"--install-dir", "installed", "--file", "a.json"}, none, true); err == nil || !strings.Contains(err.Error(), "unknown option --install-dir") {
		t.Errorf("validate with the flag: %v", err)
	}
	if o, err := ParseOptions([]string{"--config", stored, "--file", "a.json"}, dirEnv, true); err != nil || o.InstallDir != "" {
		t.Errorf("validate with an install dir configured: %+v, %v", o, err)
	}
	if !strings.Contains(Usage, "--install-dir") {
		t.Error("usage does not list --install-dir")
	}
}

func TestInstallStartsFlowSharingRuntime(t *testing.T) {
	_, f, stop := startGateway(t, nil, nil)
	var count atomic.Int64
	queue := fmt.Sprintf("queue:shared%d", processorID.Add(1))
	counter := register(t, stepdef.Action, countAction{count: &count})
	producer := register(t, stepdef.Source, burstSource(5))
	if rep := install(t, f, "consumer", flowDoc(t, 0, "consumer", queue, nil, []map[string]any{action(counter, nil)})); len(rep.Warnings) != 0 || rep.Flow == nil || rep.Flow.ID != "consumer" {
		t.Fatalf("consumer: %+v", rep)
	}
	if rep := install(t, f, "producer", flowDoc(t, 0, "producer", producer, nil, []map[string]any{action(queue, map[string]any{"delivery": "enqueue"})})); len(rep.Warnings) != 0 {
		t.Fatalf("producer: %+v", rep)
	}
	await(t, func() bool { return count.Load() == 5 })
	list := f.List()
	if len(list) != 2 || list[0].ID != "consumer" || list[1].ID != "producer" || list[0].State != engine.Started || list[0].Info == nil {
		t.Fatalf("list: %+v", list)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestInstallProducerBeforeConsumerWarns(t *testing.T) {
	_, f, stop := startGateway(t, nil, nil)
	var count atomic.Int64
	queue := fmt.Sprintf("queue:backlog%d", processorID.Add(1))
	counter := register(t, stepdef.Action, countAction{count: &count})
	producer := register(t, stepdef.Source, burstSource(3))
	rep := install(t, f, "producer", flowDoc(t, 0, "producer", producer, nil, []map[string]any{action(queue, map[string]any{"delivery": "enqueue"})}))
	if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], queue) {
		t.Fatalf("warnings: %q", rep.Warnings)
	}
	await(t, func() bool { return stateOf(f, "producer").Completed == 3 })
	install(t, f, "consumer", flowDoc(t, 0, "consumer", queue, nil, []map[string]any{action(counter, nil)}))
	await(t, func() bool { return count.Load() == 3 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestInstallFlowlinkBeforeTarget(t *testing.T) {
	_, f, stop := startGateway(t, nil, nil)
	var count atomic.Int64
	counter := register(t, stepdef.Action, countAction{count: &count})
	target := fmt.Sprintf("callee%d", processorID.Add(1))
	rep := install(t, f, "caller", flowDoc(t, 0, "caller", "message:manual", nil, []map[string]any{action("flowlink", map[string]any{"targetFlowId": target})}))
	if want := []string{fmt.Sprintf("flowlink target %q is not installed", target)}; !slices.Equal(rep.Warnings, want) {
		t.Fatalf("warnings: %q, want %q", rep.Warnings, want)
	}
	if rep := install(t, f, target, flowDoc(t, 0, target, "flowlink", map[string]any{"flowId": target}, []map[string]any{action(counter, nil)})); len(rep.Warnings) != 0 {
		t.Fatalf("target: %+v", rep)
	}
	r, _ := f.runner("caller")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := r.Request(ctx, r.NewMessage()); err != nil {
		t.Fatal(err)
	}
	if count.Load() != 1 {
		t.Fatalf("the target took %d messages", count.Load())
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestInstallRejectsWrongIDAndMultipleFlows(t *testing.T) {
	_, f, stop := startGateway(t, nil, nil)
	rep := f.Install("expected", flowDoc(t, 0, "other", "message:manual", nil, nil), time.Second)
	if rep.Err == nil || rep.Stage != stageResolve || !strings.Contains(rep.Err.Error(), `configured flow id "expected" does not match flow id "other"`) {
		t.Fatalf("wrong id: %+v", rep)
	}
	two := []byte("flow one {\n  message as in\n    -> passthrough as out\n}\n\nflow two {\n  message as in\n    -> passthrough as out\n}\n")
	rep = f.Install("one", two, time.Second)
	if rep.Err == nil || rep.Stage != stageResolve || !strings.Contains(rep.Err.Error(), "document has 2 flows, expected one") {
		t.Fatalf("two flows: %+v", rep)
	}
	rep = f.Install("", flowDoc(t, 0, "x", "message:manual", nil, nil), time.Second)
	if rep.Err == nil {
		t.Fatal("empty id accepted")
	}
	if list := f.List(); len(list) != 0 || len(f.entries) != 0 {
		t.Fatalf("something is installed: %+v", list)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestInstallReplaceKeepsOldOnBuildFailure(t *testing.T) {
	_, f, stop := startGateway(t, nil, nil)
	var count atomic.Int64
	counter := register(t, stepdef.Action, countAction{count: &count})
	ticks := register(t, stepdef.Source, tickSource{})
	broken := fmt.Sprintf("brokenconstructor%d", processorID.Add(1))
	if err := api.RegisterStep(stepdef.Definition{Name: broken, Kind: stepdef.Action, Schema: []byte(`{"type":"object"}`), New: func(string, stepdef.Params) (stepdef.Processor, error) {
		return nil, errors.New("cannot construct")
	}}); err != nil {
		t.Fatal(err)
	}
	install(t, f, "ticking", flowDoc(t, 0, "ticking", ticks, nil, []map[string]any{action(counter, nil)}))
	r, _ := f.runner("ticking")
	for _, tc := range []struct {
		stage string
		doc   []byte
	}{
		{stageResolve, flowDoc(t, 1, "ticking", ticks, nil, []map[string]any{action("nosuchstep", nil)})},
		{stageLoad, flowDoc(t, 2, "ticking", ticks, nil, []map[string]any{action(broken, nil)})},
		{stageResolve, []byte("{not dil")},
	} {
		rep := f.Install("ticking", tc.doc, time.Second)
		if rep.Err == nil || rep.Stage != tc.stage {
			t.Fatalf("broken version: %+v, want stage %s", rep, tc.stage)
		}
		now, _ := f.runner("ticking")
		if now != r || r.State() != engine.Started {
			t.Fatal("the running version was touched")
		}
		before := count.Load()
		await(t, func() bool { return count.Load() > before+2 })
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestInstallReplaceSwapsRunner(t *testing.T) {
	_, f, stop := startGateway(t, nil, nil)
	var count atomic.Int64
	counter := register(t, stepdef.Action, countAction{count: &count})
	ticks := register(t, stepdef.Source, tickSource{})
	install(t, f, "swapped", flowDoc(t, 0, "swapped", ticks, nil, []map[string]any{action(counter, nil)}))
	await(t, func() bool { return stateOf(f, "swapped").Completed > 2 })
	old, _ := f.runner("swapped")
	rep := install(t, f, "swapped", flowDoc(t, 1, "swapped", "message:manual", nil, []map[string]any{step("second", "passthrough", nil)}))
	next, _ := f.runner("swapped")
	if next == old || old.State() != engine.Stopped || next.State() != engine.Started {
		t.Fatalf("old %s, new %s, same %v", old.State(), next.State(), next == old)
	}
	st := stateOf(f, "swapped")
	if st.Completed != 0 || st.Failed != 0 || st.Info != rep.Flow || !slices.ContainsFunc(st.Info.Steps, func(n api.NodeInfo) bool { return n.ID == "second" }) {
		t.Fatalf("new version: %+v", st)
	}
	if !frozen(&count) {
		t.Fatal("the old version still runs")
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestInstallStartFailureLeavesNothing(t *testing.T) {
	_, f, stop := startGateway(t, nil, nil)
	failing := register(t, stepdef.Source, controlledSource{startupError: true})
	rep := f.Install("failing", flowDoc(t, 0, "failing", failing, nil, nil), time.Second)
	if rep.Err == nil || rep.Stage != stageStart || rep.Step != "source" || rep.Flow == nil {
		t.Fatalf("start failure: %+v", rep)
	}
	if _, ok := f.Get("failing"); ok {
		t.Fatal("a flow that did not start is installed")
	}
	// A replacement that does not start leaves nothing either: the version it
	// replaced was stopped to make room for it.
	install(t, f, "replaced", flowDoc(t, 0, "replaced", "message:manual", nil, nil))
	old, _ := f.runner("replaced")
	rep = f.Install("replaced", flowDoc(t, 1, "replaced", failing, nil, nil), time.Second)
	if rep.Err == nil || rep.Stage != stageStart || !strings.Contains(rep.Err.Error(), "nothing is installed") {
		t.Fatalf("replacement start failure: %+v", rep)
	}
	if _, ok := f.Get("replaced"); ok || old.State() != engine.Stopped || len(f.entries) != 0 {
		t.Fatal("something stays installed after a failed start")
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestInstallReportCarriesStepDiagnostics(t *testing.T) {
	_, f, stop := startGateway(t, nil, nil)
	strict := register(t, stepdef.Action, countAction{count: new(atomic.Int64)})
	for _, tc := range []struct {
		action map[string]any
		code   string
		option string
	}{
		{step("bad", "nosuchstep", nil), api.CodeUnknownStep, ""},
		{step("bad", strict, map[string]any{"bogus": true}), api.CodeUnknownOption, "bogus"},
	} {
		rep := f.Install("diagnosed", flowDoc(t, 0, "diagnosed", "message:manual", nil, []map[string]any{tc.action}), time.Second)
		if rep.Err == nil || rep.Stage != stageResolve || len(rep.Diagnostics) != 1 {
			t.Fatalf("%s: %+v", tc.code, rep)
		}
		d := rep.Diagnostics[0]
		if d.Code != tc.code || d.Flow != "diagnosed" || d.Step != "bad" || d.Option != tc.option {
			t.Fatalf("%s: diagnostic %+v", tc.code, d)
		}
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestInstallOutsidePolicyRejected(t *testing.T) {
	_, f, stop := startGateway(t, nil, nil, "--sandbox")
	out := filepath.Join(t.TempDir(), "outbox")
	rep := f.Install("writer", flowDoc(t, 0, "writer", "message:manual", nil, []map[string]any{action("file:"+out, nil)}), time.Second)
	if rep.Err == nil || rep.Stage != stagePolicy || len(rep.Diagnostics) != 1 {
		t.Fatalf("outside the policy: %+v", rep)
	}
	if d := rep.Diagnostics[0]; d.Code != api.CodeNotPermitted || d.Step != "action" || d.Flow != "writer" {
		t.Fatalf("diagnostic: %+v", d)
	}
	if _, ok := f.Get("writer"); ok {
		t.Fatal("a flow outside the policy is installed")
	}
	install(t, f, "harmless", flowDoc(t, 0, "harmless", "message:manual", nil, nil))
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestStopStartPauseResume(t *testing.T) {
	s, f, stop := startGateway(t, nil, nil)
	var count atomic.Int64
	counter := register(t, stepdef.Action, countAction{count: &count})
	ticks := register(t, stepdef.Source, tickSource{})
	install(t, f, "lifecycle", flowDoc(t, 0, "lifecycle", ticks, nil, []map[string]any{action(counter, nil)}))
	ready := func() {
		t.Helper()
		if rec := get(s, "/readyz"); rec.Code != http.StatusOK {
			t.Fatalf("/readyz: %d", rec.Code)
		}
	}
	expect := func(want engine.State) {
		t.Helper()
		if got := stateOf(f, "lifecycle").State; got != want {
			t.Fatalf("state %s, want %s", got, want)
		}
	}
	await(t, func() bool { return stateOf(f, "lifecycle").Completed > 2 })
	if !strings.Contains(get(s, "/status").Body.String(), `"ID":"lifecycle"`) || !strings.Contains(get(s, "/metrics").Body.String(), `flow="lifecycle"`) {
		t.Fatal("the monitor does not show the installed flow")
	}

	if err := f.Pause("lifecycle"); err != nil {
		t.Fatal(err)
	}
	expect(engine.Paused)
	ready()
	if err := f.Resume("lifecycle"); err != nil {
		t.Fatal(err)
	}
	expect(engine.Started)
	if err := f.Pause("lifecycle"); err != nil {
		t.Fatal(err)
	}
	if err := f.Start("lifecycle"); err != nil { // resumes a paused flow
		t.Fatal(err)
	}
	expect(engine.Started)

	if err := f.Stop("lifecycle", time.Second); err != nil {
		t.Fatal(err)
	}
	expect(engine.Stopped)
	ready()
	if err := f.Stop("lifecycle", time.Second); err != nil {
		t.Fatalf("stop of a stopped flow: %v", err)
	}
	if err := f.Pause("lifecycle"); err == nil {
		t.Fatal("a stopped flow paused")
	}
	stopped := stateOf(f, "lifecycle").Completed
	if !frozen(&count) {
		t.Fatal("a stopped flow runs")
	}
	if err := f.Start("lifecycle"); err != nil {
		t.Fatal(err)
	}
	if err := f.Start("lifecycle"); err != nil {
		t.Fatalf("start of a started flow: %v", err)
	}
	expect(engine.Started)
	await(t, func() bool { return stateOf(f, "lifecycle").Completed > stopped+2 })

	for name, op := range map[string]func() error{
		"start":     func() error { return f.Start("unknown") },
		"stop":      func() error { return f.Stop("unknown", time.Second) },
		"pause":     func() error { return f.Pause("unknown") },
		"resume":    func() error { return f.Resume("unknown") },
		"uninstall": func() error { return f.Uninstall("unknown", time.Second) },
	} {
		if err := op(); !errors.Is(err, ErrNotInstalled) {
			t.Errorf("%s of an unknown flow: %v", name, err)
		}
	}
	if _, ok := f.Get("unknown"); ok || len(f.entries) != 1 {
		t.Fatal("an unknown flow is known")
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestUninstallGracefulThenForced(t *testing.T) {
	for _, graceful := range []bool{true, false} {
		t.Run(fmt.Sprint("graceful=", graceful), func(t *testing.T) {
			s, f, stop := startGateway(t, nil, nil)
			var count atomic.Int64
			entered, release := make(chan struct{}, 1), make(chan struct{})
			counter := register(t, stepdef.Action, countAction{&count, entered, release})
			install(t, f, "blocked", flowDoc(t, 0, "blocked", register(t, stepdef.Source, burstSource(1)), nil, []map[string]any{action(counter, nil)}))
			<-entered
			r, _ := f.runner("blocked")
			timeout := 100 * time.Millisecond
			if graceful {
				timeout = 3 * time.Second
				go func() { time.Sleep(20 * time.Millisecond); close(release) }()
			}
			began := time.Now()
			if err := f.Uninstall("blocked", timeout); err != nil {
				t.Fatal(err)
			}
			if !graceful && time.Since(began) < timeout {
				t.Fatalf("cancelled after %v, before the timeout", time.Since(began))
			}
			if _, ok := f.Get("blocked"); ok || r.State() != engine.Stopped {
				t.Fatal("the flow is still installed")
			}
			st := r.Status()
			if graceful && (st.Completed != 1 || st.Failed != 0) || !graceful && (st.Completed != 0 || st.Failed != 1) {
				t.Fatalf("message outcome: %+v", st)
			}
			await(t, func() bool { a, q := s.work.Counts(); return a == 0 && q == 0 })
			if err := stop(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// exclusiveSource counts its runs that are running, and the most at once.
type exclusiveSource struct{ running, most *atomic.Int64 }

func (s exclusiveSource) Run(ctx context.Context, emit stepdef.Emit) error {
	return s.RunReady(ctx, emit, func() {})
}
func (s exclusiveSource) RunReady(ctx context.Context, _ stepdef.Emit, ready func()) error {
	n := s.running.Add(1)
	defer s.running.Add(-1)
	for {
		most := s.most.Load()
		if n <= most || s.most.CompareAndSwap(most, n) {
			break
		}
	}
	ready()
	<-ctx.Done()
	return nil
}

func TestUninstallDuringInstallAndConcurrentInstalls(t *testing.T) {
	_, f, stop := startGateway(t, nil, nil)
	var running, most atomic.Int64
	source := register(t, stepdef.Source, exclusiveSource{&running, &most})
	docs := make([][]byte, 32)
	for i := range docs {
		docs[i] = flowDoc(t, i, "shared", source, nil, nil)
	}
	var wg sync.WaitGroup
	for i := range docs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch i % 4 {
			case 0, 1:
				f.Install("shared", docs[i], time.Second)
			case 2:
				f.Uninstall("shared", time.Second)
			default:
				f.Stop("shared", time.Second)
				f.Start("shared")
			}
		}()
	}
	wg.Wait()
	list := f.List()
	f.mu.RLock()
	entries := len(f.entries)
	f.mu.RUnlock()
	if len(list) > 1 || entries != len(list) {
		t.Fatalf("%d entries, %d installed: %+v", entries, len(list), list)
	}
	if len(list) == 1 {
		switch list[0].State {
		case engine.Started:
			await(t, func() bool { return running.Load() == 1 })
		case engine.Stopped:
			await(t, func() bool { return running.Load() == 0 })
		default:
			t.Fatalf("state %s", list[0].State)
		}
	} else {
		await(t, func() bool { return running.Load() == 0 })
	}
	// The registry is still consistent: it installs and uninstalls.
	install(t, f, "shared", docs[0])
	await(t, func() bool { return running.Load() == 1 })
	if err := f.Uninstall("shared", time.Second); err != nil {
		t.Fatal(err)
	}
	if running.Load() != 0 || most.Load() != 1 {
		t.Fatalf("running %d, at most %d at once", running.Load(), most.Load())
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// hangingSource does not get ready while hang is set: it waits until its
// start is cancelled.
type hangingSource struct {
	hang    *atomic.Bool
	entered chan struct{}
}

func (s hangingSource) Run(ctx context.Context, emit stepdef.Emit) error {
	return s.RunReady(ctx, emit, func() {})
}
func (s hangingSource) RunReady(ctx context.Context, _ stepdef.Emit, ready func()) error {
	if s.hang.Load() {
		s.entered <- struct{}{}
		<-ctx.Done()
		return nil
	}
	ready()
	<-ctx.Done()
	return nil
}

func TestStopCancelsActivatingStart(t *testing.T) {
	_, f, stop := startGateway(t, nil, nil)
	var hang atomic.Bool
	hang.Store(true)
	entered := make(chan struct{}, 1)
	source := register(t, stepdef.Source, hangingSource{&hang, entered})
	doc := flowDoc(t, 0, "activating", source, nil, nil)

	// An install whose source does not get ready: a stop ends it, and
	// nothing is installed.
	reports := make(chan *InstallReport, 1)
	began := time.Now()
	go func() { reports <- f.Install("activating", doc, time.Second) }()
	<-entered
	if err := f.Stop("activating", time.Second); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("stop of an install that did not start: %v", err)
	}
	if rep := <-reports; rep.Err == nil || rep.Stage != stageStart || time.Since(began) > 10*time.Second {
		t.Fatalf("install: %+v after %v", rep, time.Since(began))
	}
	if _, ok := f.Get("activating"); ok {
		t.Fatal("installed")
	}

	// A start of a stopped flow: the stop ends it, and the flow stays
	// installed and stopped.
	hang.Store(false)
	install(t, f, "activating", doc)
	if err := f.Stop("activating", time.Second); err != nil {
		t.Fatal(err)
	}
	hang.Store(true)
	started := make(chan error, 1)
	go func() { started <- f.Start("activating") }()
	<-entered
	if err := f.Stop("activating", time.Second); err != nil {
		t.Fatal(err)
	}
	if err := <-started; err == nil {
		t.Fatal("a cancelled start succeeded")
	}
	if st, ok := f.Get("activating"); !ok || st.State != engine.Stopped || !strings.Contains(st.Failure, "start failed") {
		t.Fatalf("after a cancelled start: %+v, %v", st, ok)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestSourceFailureStopsOnlyThatFlow(t *testing.T) {
	s, f, stop := startGateway(t, nil, nil)
	var count atomic.Int64
	counter := register(t, stepdef.Action, countAction{count: &count})
	failure := make(chan struct{})
	install(t, f, "failing", flowDoc(t, 0, "failing", register(t, stepdef.Source, controlledSource{fail: failure}), nil, nil))
	install(t, f, "steady", flowDoc(t, 0, "steady", register(t, stepdef.Source, tickSource{}), nil, []map[string]any{action(counter, nil)}))
	close(failure)
	await(t, func() bool { st := stateOf(f, "failing"); return st.State == engine.Stopped && st.Failure != "" })
	if st := stateOf(f, "failing"); !strings.Contains(st.Failure, "runtime failure") {
		t.Fatalf("failure: %q", st.Failure)
	}
	before := count.Load()
	await(t, func() bool { return count.Load() > before+2 })
	if st := stateOf(f, "steady"); st.State != engine.Started || st.Failure != "" {
		t.Fatalf("steady: %+v", st)
	}
	if rec := get(s, "/readyz"); rec.Code != http.StatusOK {
		t.Fatalf("/readyz: %d", rec.Code)
	}
	if err := stop(); err != nil {
		t.Fatalf("the service ended with: %v", err)
	}
}

// viewFlow is a flow with a live view of its own steps, named view.
func viewFlow(id, view, key string) []byte {
	return fmt.Appendf(nil, `flow %s {
  message as in
    -> passthrough as out
}

view %s {
  from: "%s/out"
  durable: false
  start: "latest"
  key: "${header.%s}"
  fields: {
    n: { op: "count" }
  }
}
`, id, view, id, key)
}

func TestViewsUnionAcrossInstalls(t *testing.T) {
	s, f, stop := startGateway(t, nil, nil)
	names := func() []string {
		var list []string
		for _, v := range s.viewsStatus() {
			list = append(list, v.Name)
		}
		slices.Sort(list)
		return list
	}
	install(t, f, "va", viewFlow("va", "view-a", "k"))
	install(t, f, "vb", viewFlow("vb", "view-b", "k"))
	if got := names(); !slices.Equal(got, []string{"view-a", "view-b"}) {
		t.Fatalf("views: %v", got)
	}
	rep := f.Install("vc", viewFlow("vc", "view-a", "other"), time.Second)
	if rep.Err == nil || rep.Stage != stageLoad || !strings.Contains(rep.Err.Error(), `view "view-a" is declared differently by installed flow "va"`) {
		t.Fatalf("conflicting view: %+v", rep)
	}
	install(t, f, "va", viewFlow("va", "view-a", "k")) // the same view again: kept
	if got := names(); !slices.Equal(got, []string{"view-a", "view-b"}) {
		t.Fatalf("views after a reinstall: %v", got)
	}
	if err := f.Uninstall("va", time.Second); err != nil {
		t.Fatal(err)
	}
	if got := names(); !slices.Equal(got, []string{"view-b"}) {
		t.Fatalf("views after an uninstall: %v", got)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestShutdownWithOrphanedBacklogIsPrompt(t *testing.T) {
	s, f, stop := startGateway(t, nil, nil, "--shutdown-timeout=30s")
	queue := fmt.Sprintf("queue:orphan%d", processorID.Add(1))
	producer := register(t, stepdef.Source, burstSource(3))
	install(t, f, "producer", flowDoc(t, 0, "producer", producer, nil, []map[string]any{action(queue, map[string]any{"delivery": "enqueue"})}))
	await(t, func() bool { return stateOf(f, "producer").Completed == 3 })
	if _, queued := s.work.Counts(); queued == 0 {
		t.Fatal("the backlog is not queued work")
	}
	if err := stop(); err != nil { // finish fails the test after 4 seconds
		t.Fatal(err)
	}
}

func TestShutdownDrainsInstalledFlows(t *testing.T) {
	s, f, stop := startGateway(t, nil, nil)
	var count atomic.Int64
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	queue := fmt.Sprintf("queue:drained%d", processorID.Add(1))
	counter := register(t, stepdef.Action, countAction{&count, entered, release})
	install(t, f, "consumer", flowDoc(t, 0, "consumer", queue, nil, []map[string]any{action(counter, nil)}))
	install(t, f, "producer", flowDoc(t, 0, "producer", register(t, stepdef.Source, burstSource(20)), nil, []map[string]any{action(queue, map[string]any{"delivery": "enqueue"})}))
	<-entered
	await(t, func() bool { return stateOf(f, "producer").Completed == 20 })
	stopped := make(chan error, 1)
	go func() { stopped <- stop() }()
	await(t, func() bool { _, _, stopping, _ := s.snapshot(); return stopping })
	select {
	case err := <-stopped:
		t.Fatalf("exited before the consumer drained: %v", err)
	case <-time.After(300 * time.Millisecond): // longer than the stall limit
	}
	close(release)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if count.Load() != 20 {
		t.Fatalf("processed %d messages", count.Load())
	}
	if a, q := s.work.Counts(); a != 0 || q != 0 {
		t.Fatalf("work leaked: %d %d", a, q)
	}
	for _, st := range f.List() {
		if st.State != engine.Stopped {
			t.Fatalf("%s: %s", st.ID, st.State)
		}
	}
}

func TestReplayFindsInstalledFlow(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(ReplayTokenEnv, "s3cret")
	s, f, stop := startGateway(t, nil, func(o *Options) {
		o.Channels = &api.ChannelConfig{Directory: filepath.Join(dir, "channels"), History: &api.HistoryConfig{}}
	})
	install(t, f, "orders", fmt.Appendf(nil, replayOrders, 1))
	await(t, func() bool { return stateOf(f, "orders").Failed == 3 })
	r := report(t, post(s, "Bearer s3cret", `{"flow":"orders","status":"failed","set":{"approved":"yes"}}`))
	if len(r.Items) != 3 {
		t.Fatalf("replay = %+v", r)
	}
	for _, it := range r.Items {
		if it.Outcome != api.ReplayCompleted {
			t.Errorf("item = %+v", it)
		}
	}
	if st := stateOf(f, "orders"); st.Completed != 3 {
		t.Errorf("after the replay: %+v", st)
	}
	var notFound *engine.NotFoundError
	if _, err := s.replayRunner("order"); !errors.As(err, &notFound) || !slices.Contains(notFound.Suggestions, "orders") {
		t.Errorf("unknown flow: %v", err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// TestBuiltinSourcesRestartAfterStop: a stopped installed flow starts again
// on the same runner, for a timer and for a queue consumer.
func TestBuiltinSourcesRestartAfterStop(t *testing.T) {
	_, f, stop := startGateway(t, nil, nil)
	queue := fmt.Sprintf("restart%d", processorID.Add(1))
	install(t, f, "ticker", fmt.Appendf(nil, "flow ticker {\n  timer:restart(period: 5)\n    -> queue:%s(delivery: \"enqueue\") as send\n}\n", queue))
	install(t, f, "consumer", fmt.Appendf(nil, "flow consumer {\n  queue:%s as in\n    -> passthrough as out\n}\n", queue))
	for _, id := range []string{"ticker", "consumer"} {
		await(t, func() bool { return stateOf(f, id).Completed > 2 })
		for range 2 {
			if err := f.Stop(id, time.Second); err != nil {
				t.Fatal(err)
			}
			stopped := stateOf(f, id).Completed
			if err := f.Start(id); err != nil {
				t.Fatalf("%s did not start again: %v", id, err)
			}
			await(t, func() bool { return stateOf(f, id).Completed > stopped+2 })
		}
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}
