package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dif/engine"
	stepdef "dif/steps/definition"
)

// storedDocs returns the documents of a store by id, failing the test when a
// file does not read.
func storedDocs(t *testing.T, store InstallStore) map[string]string {
	t.Helper()
	list, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	docs := map[string]string{}
	for _, f := range list {
		docs[f.ID] = string(f.Document)
	}
	return docs
}

// openStore opens the install store of dir, failing the test on an error.
func openStore(t *testing.T, dir string) InstallStore {
	t.Helper()
	store, err := OpenInstallDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// memoryStore is an install store in memory whose writes or deletes can be
// made to fail.
type memoryStore struct {
	mu                sync.Mutex
	flows             map[string][]byte
	putErr, deleteErr error
}

func (m *memoryStore) Put(f StoredFlow) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.putErr != nil {
		return m.putErr
	}
	m.flows[f.ID] = f.Document
	return nil
}

func (m *memoryStore) Delete(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.deleteErr != nil {
		return m.deleteErr
	}
	delete(m.flows, id)
	return nil
}

func (m *memoryStore) List() ([]StoredFlow, error) { return nil, nil }

func (m *memoryStore) has(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.flows[id]
	return ok
}

func (m *memoryStore) fail(put, del error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.putErr, m.deleteErr = put, del
}

func TestInstallStoresAndUninstallDeletes(t *testing.T) {
	dir := t.TempDir()
	_, f, stop := startGateway(t, nil, nil, "--install-dir", dir)
	store := openStore(t, dir)
	v0, v1 := flowDoc(t, 0, "stored", "message:manual", nil, nil), flowDoc(t, 1, "stored", "message:manual", nil, nil)
	install(t, f, "stored", v0)
	if docs := storedDocs(t, store); len(docs) != 1 || docs["stored"] != string(v0) {
		t.Fatalf("after an install: %q", docs)
	}
	install(t, f, "stored", v1)
	if docs := storedDocs(t, store); len(docs) != 1 || docs["stored"] != string(v1) {
		t.Fatalf("after a replace: %q", docs)
	}
	// A version that does not build changes nothing: the installed one stays
	// stored, and an id that never installed is not stored.
	if rep := f.Install("stored", []byte("{not dil"), time.Second); rep.Err == nil {
		t.Fatal("a broken document installed")
	}
	if rep := f.Install("other", []byte("{not dil"), time.Second); rep.Err == nil {
		t.Fatal("a broken document installed")
	}
	if docs := storedDocs(t, store); len(docs) != 1 || docs["stored"] != string(v1) {
		t.Fatalf("after failed builds: %q", docs)
	}
	// Stop, start, pause and resume leave the store alone.
	for _, op := range []func() error{
		func() error { return f.Stop("stored", time.Second) },
		func() error { return f.Start("stored") },
		func() error { return f.Pause("stored") },
		func() error { return f.Resume("stored") },
	} {
		if err := op(); err != nil {
			t.Fatal(err)
		}
		if docs := storedDocs(t, store); len(docs) != 1 || docs["stored"] != string(v1) {
			t.Fatalf("after a lifecycle operation: %q", docs)
		}
	}
	if err := f.Uninstall("stored", time.Second); err != nil {
		t.Fatal(err)
	}
	if docs := storedDocs(t, store); len(docs) != 0 {
		t.Fatalf("after an uninstall: %q", docs)
	}
	if err := f.Uninstall("stored", time.Second); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("second uninstall: %v", err)
	}
	if len(f.entries) != 0 {
		t.Fatalf("entries left: %d", len(f.entries))
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestRestartRestoresFlowsStarted(t *testing.T) {
	dir := t.TempDir()
	var consumed, called atomic.Int64
	consumer := register(t, stepdef.Action, countAction{count: &consumed})
	callee := register(t, stepdef.Action, countAction{count: &called})
	ticks := register(t, stepdef.Source, tickSource{})
	queue := fmt.Sprintf("queue:restored%d", processorID.Add(1))
	target := fmt.Sprintf("z-callee%d", processorID.Add(1))
	// In the store's order, by id, the producer and the caller come before
	// what they need.
	docs := map[string][]byte{
		"a-producer": flowDoc(t, 0, "a-producer", ticks, nil, []map[string]any{action(queue, map[string]any{"delivery": "enqueue"})}),
		"a-caller":   flowDoc(t, 0, "a-caller", "message:manual", nil, []map[string]any{action("flowlink", map[string]any{"targetFlowId": target})}),
		"b-consumer": flowDoc(t, 0, "b-consumer", queue, nil, []map[string]any{action(consumer, nil)}),
		target:       flowDoc(t, 0, target, "flowlink", map[string]any{"flowId": target}, []map[string]any{action(callee, nil)}),
	}
	_, f, stop := startGateway(t, nil, nil, "--install-dir", dir)
	for _, id := range []string{"b-consumer", target, "a-producer", "a-caller"} {
		install(t, f, id, docs[id])
	}
	await(t, func() bool { return consumed.Load() > 2 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}

	logs := &lockedBuffer{}
	s, f, stop := startGateway(t, logs, nil, "--install-dir", dir)
	list := f.List()
	if len(list) != len(docs) {
		t.Fatalf("restored %d flows: %+v", len(list), list)
	}
	for _, st := range list {
		if st.State != engine.Started || st.Failure != "" {
			t.Fatalf("%s: %+v", st.ID, st)
		}
		f.mu.RLock()
		dil := string(f.entries[st.ID].dil)
		f.mu.RUnlock()
		if dil != string(docs[st.ID]) {
			t.Fatalf("%s: installed from %q", st.ID, dil)
		}
	}
	before := consumed.Load()
	await(t, func() bool { return consumed.Load() > before+2 })
	r, _ := f.runner("a-caller")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := r.Request(ctx, r.NewMessage()); err != nil {
		t.Fatal(err)
	}
	if called.Load() != 1 {
		t.Fatalf("the callee took %d messages", called.Load())
	}
	if failures := f.RestoreFailures(); len(failures) != 0 {
		t.Fatalf("restore failures: %+v", failures)
	}
	if body := get(s, "/status").Body.String(); strings.Contains(body, "restoreFailures") {
		t.Fatalf("/status: %s", body)
	}
	out := logs.String()
	for _, warning := range []string{"restore warning", "not installed", "no installed flow consumes"} {
		if strings.Contains(out, warning) {
			t.Fatalf("the restore warned %q:\n%s", warning, out)
		}
	}
	if !strings.Contains(out, `"msg":"installed flows restored","restored":4,"failed":0`) {
		t.Fatalf("no summary:\n%s", out)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreReportsBadFlowAndStartsOthers(t *testing.T) {
	dir := t.TempDir()
	store := openStore(t, dir)
	var count atomic.Int64
	counter := register(t, stepdef.Action, countAction{count: &count})
	ticks := register(t, stepdef.Source, tickSource{})
	broken := func(id string) []byte {
		return flowDoc(t, 0, id, "message:manual", nil, []map[string]any{action("nosuchstep", nil)})
	}
	putFlow(t, store, "good", string(flowDoc(t, 0, "good", ticks, nil, []map[string]any{action(counter, nil)})))
	putFlow(t, store, "broken", string(broken("broken")))
	putFlow(t, store, "gone", string(broken("gone")))
	putFlow(t, store, "failing", string(flowDoc(t, 0, "failing", register(t, stepdef.Source, controlledSource{startupError: true}), nil, nil)))

	logs := &lockedBuffer{}
	s, f, stop := startGateway(t, logs, nil, "--install-dir", dir)
	await(t, func() bool { return count.Load() > 2 })
	if ids := f.ids(); len(ids) != 1 || ids[0] != "good" {
		t.Fatalf("installed: %q", ids)
	}
	var status struct {
		Ready    bool             `json:"ready"`
		Failures []RestoreFailure `json:"restoreFailures"`
	}
	if err := json.Unmarshal(get(s, "/status").Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if !status.Ready || len(status.Failures) != 3 {
		t.Fatalf("/status: %+v", status)
	}
	for i, want := range []RestoreFailure{{ID: "broken", Stage: stageResolve}, {ID: "failing", Stage: stageStart}, {ID: "gone", Stage: stageResolve}} {
		if got := status.Failures[i]; got.ID != want.ID || got.Stage != want.Stage || got.Error == "" {
			t.Fatalf("failure %d: %+v, want %+v", i, got, want)
		}
	}
	if out := logs.String(); !strings.Contains(out, `"flow_id":"broken","stage":"resolve"`) || !strings.Contains(out, `"restored":1,"failed":3`) {
		t.Fatalf("logs:\n%s", out)
	}
	// What did not come back stays stored.
	if docs := storedDocs(t, store); len(docs) != 4 {
		t.Fatalf("stored: %q", docs)
	}
	// An install of a failed id replaces it and clears its failure; an
	// uninstall deletes it.
	fixed := flowDoc(t, 0, "broken", "message:manual", nil, nil)
	install(t, f, "broken", fixed)
	if err := f.Uninstall("gone", time.Second); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("uninstall of a failed id: %v", err)
	}
	failures := f.RestoreFailures()
	if len(failures) != 1 || failures[0].ID != "failing" {
		t.Fatalf("failures: %+v", failures)
	}
	docs := storedDocs(t, store)
	if _, ok := docs["gone"]; ok || docs["broken"] != string(fixed) || len(docs) != 3 {
		t.Fatalf("stored: %q", docs)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestStoppedFlowComesBackStartedAfterRestart(t *testing.T) {
	dir := t.TempDir()
	var count atomic.Int64
	counter := register(t, stepdef.Action, countAction{count: &count})
	ticks := register(t, stepdef.Source, tickSource{})
	_, f, stop := startGateway(t, nil, nil, "--install-dir", dir)
	install(t, f, "stopped", flowDoc(t, 0, "stopped", ticks, nil, []map[string]any{action(counter, nil)}))
	if err := f.Stop("stopped", time.Second); err != nil {
		t.Fatal(err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	_, f, stop = startGateway(t, nil, nil, "--install-dir", dir)
	if st := stateOf(f, "stopped"); st.State != engine.Started {
		t.Fatalf("after a restart: %+v", st)
	}
	before := count.Load()
	await(t, func() bool { return count.Load() > before+2 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestInstallFailsWhenStoreFails(t *testing.T) {
	_, f, stop := startGateway(t, nil, nil)
	store := &memoryStore{flows: map[string][]byte{}}
	f.store = store // before any operation, from the goroutine that makes them
	var count atomic.Int64
	counter := register(t, stepdef.Action, countAction{count: &count})
	ticks := register(t, stepdef.Source, tickSource{})
	doc := func(version int) []byte {
		return flowDoc(t, version, "ticking", ticks, nil, []map[string]any{action(counter, nil)})
	}
	store.fail(errors.New("disk full"), nil)
	rep := f.Install("ticking", doc(0), time.Second)
	if rep.Err == nil || rep.Stage != stageStore || !strings.Contains(rep.Err.Error(), "could not be stored, so it is not installed") || !strings.Contains(rep.Err.Error(), "disk full") {
		t.Fatalf("install: %+v", rep)
	}
	if _, ok := f.Get("ticking"); ok || len(f.entries) != 0 || !frozen(&count) {
		t.Fatal("a flow that could not be stored is installed or runs")
	}
	// A replacement that cannot be stored: nothing is installed, and the
	// version it replaced is no longer stored.
	store.fail(nil, nil)
	install(t, f, "ticking", doc(0))
	old, _ := f.runner("ticking")
	store.fail(errors.New("disk full"), nil)
	if rep := f.Install("ticking", doc(1), time.Second); rep.Stage != stageStore {
		t.Fatalf("replacement: %+v", rep)
	}
	if _, ok := f.Get("ticking"); ok || old.State() != engine.Stopped || store.has("ticking") || !frozen(&count) {
		t.Fatal("something stays installed, stored or running")
	}
	// An uninstall whose delete fails uninstalls, and says the flow returns.
	store.fail(nil, nil)
	install(t, f, "ticking", doc(0))
	store.fail(nil, errors.New("read-only"))
	err := f.Uninstall("ticking", time.Second)
	if err == nil || !strings.Contains(err.Error(), "uninstalled now") || !strings.Contains(err.Error(), "returns at the next restart") {
		t.Fatalf("uninstall: %v", err)
	}
	if _, ok := f.Get("ticking"); ok || !store.has("ticking") {
		t.Fatal("the flow is still installed, or no longer stored")
	}
	if err := f.Uninstall("ticking", time.Second); !errors.Is(err, ErrNotInstalled) || !strings.Contains(err.Error(), "returns at the next restart") {
		t.Fatalf("uninstall of a stored id: %v", err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestFailedStartDeletesStoredVersion(t *testing.T) {
	dir := t.TempDir()
	_, f, stop := startGateway(t, nil, nil, "--install-dir", dir)
	store := openStore(t, dir)
	failing := register(t, stepdef.Source, controlledSource{startupError: true})
	install(t, f, "replaced", flowDoc(t, 0, "replaced", "message:manual", nil, nil))
	rep := f.Install("replaced", flowDoc(t, 1, "replaced", failing, nil, nil), time.Second)
	if rep.Err == nil || rep.Stage != stageStart || len(rep.Warnings) != 0 {
		t.Fatalf("replacement: %+v", rep)
	}
	if rep := f.Install("new", flowDoc(t, 0, "new", failing, nil, nil), time.Second); rep.Stage != stageStart {
		t.Fatalf("new: %+v", rep)
	}
	if _, ok := f.Get("replaced"); ok {
		t.Fatal("installed")
	}
	if docs := storedDocs(t, store); len(docs) != 0 {
		t.Fatalf("stored: %q", docs)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestShutdownDuringInstallKeepsStoredFlow(t *testing.T) {
	dir := t.TempDir()
	var hang atomic.Bool
	entered := make(chan struct{}, 1)
	source := register(t, stepdef.Source, hangingSource{&hang, entered})
	v0, v1 := flowDoc(t, 0, "kept", source, nil, nil), flowDoc(t, 1, "kept", source, nil, nil)
	_, f, stop := startGateway(t, nil, nil, "--install-dir", dir)
	install(t, f, "kept", v0)
	hang.Store(true)
	reports := make(chan *InstallReport, 1)
	go func() { reports <- f.Install("kept", v1, time.Second) }()
	<-entered
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if rep := <-reports; rep.Err == nil || rep.Stage != stageStart {
		t.Fatalf("install during the shutdown: %+v", rep)
	}
	if docs := storedDocs(t, openStore(t, dir)); len(docs) != 1 || docs["kept"] != string(v0) {
		t.Fatalf("stored: %q", docs)
	}
	hang.Store(false)
	_, f, stop = startGateway(t, nil, nil, "--install-dir", dir)
	if st := stateOf(f, "kept"); st.State != engine.Started {
		t.Fatalf("after a restart: %+v", st)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestNoInstallDirPersistsNothing(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("TMP", dir)
	t.Setenv("TMPDIR", dir)
	for range 2 {
		_, f, stop := startGateway(t, io.Discard, nil)
		if f.store != nil {
			t.Fatal("a store without --install-dir")
		}
		if ids := f.ids(); len(ids) != 0 {
			t.Fatalf("restored: %q", ids)
		}
		install(t, f, "memory", flowDoc(t, 0, "memory", "message:manual", nil, nil))
		install(t, f, "memory", flowDoc(t, 1, "memory", "message:manual", nil, nil))
		install(t, f, "kept", flowDoc(t, 0, "kept", "message:manual", nil, nil))
		if err := f.Uninstall("memory", time.Second); err != nil {
			t.Fatal(err)
		}
		if err := stop(); err != nil {
			t.Fatal(err)
		}
	}
	// The working directory and the temporary directory of the process are
	// dir; flowDoc writes its documents beside it, in directories of the test.
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("written: %v, %v", entries, err)
	}
}
