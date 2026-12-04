package impl

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"dif/engine"
	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

// The processors that keep a connection, pool or client between messages
// have the stop hook the engine calls when their flow stops.
var _ = []stepdef.Stopper{
	(*sqlStep)(nil),
	(*remoteSink)(nil), (*remoteEnrich)(nil), sinkAction{},
	httpsAction{}, restAction{}, restOpenAPIAction{}, graphqlAction{}, (*soapAction)(nil),
	(*oauth2TokenSink)(nil), awsS3Action{}, headersToPdfAction{}, (*aiChatAction)(nil),
	(*as2Action)(nil), (*as2Source)(nil), driveAction{}, driveSource{},
}

// stepRunner runs p as the only step of a flow fed by Send.
func stepRunner(t *testing.T, kind string, p stepdef.Processor) (*engine.Runner, chan error) {
	t.Helper()
	step := &flowdef.Node{ID: "step", Kind: kind, Processor: p}
	f := &flowdef.Flow{ID: "stop-flow", Source: &flowdef.Node{ID: "in", Kind: flowdef.Source, Next: []*flowdef.Node{step}}}
	results := make(chan error, 10)
	r := engine.NewRunner(f, func(_ *engine.Result, err error) { results <- err })
	t.Cleanup(func() {
		if r.State() != engine.Stopped {
			_ = r.Stop()
		}
	})
	return r, results
}

// sendOne sends m to the running flow and waits for its outcome.
func sendOne(t *testing.T, r *engine.Runner, results chan error, m message.Message) {
	t.Helper()
	if err := r.Send(m); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-results:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no result within 5s")
	}
}

func TestSQLPoolClosedWhenTheFlowStops(t *testing.T) {
	db := installFakeDB(t, func(string, []driver.Value) fakeAnswer { return fakeAnswer{} })
	p := sqlProcessor(t, nil)
	step := p.(*sqlStep)
	r, results := stepRunner(t, flowdef.Action, p)
	for run := int32(1); run <= 2; run++ {
		if err := r.Start(); err != nil {
			t.Fatal(err)
		}
		sendOne(t, r, results, message.New("select 1"))
		if n := step.pool.size(); n != 1 {
			t.Fatalf("run %d: pool size = %d while the flow runs, want 1", run, n)
		}
		if err := r.Stop(); err != nil {
			t.Fatal(err)
		}
		if n := step.pool.size(); n != 0 {
			t.Errorf("run %d: pool size = %d after stop, want 0", run, n)
		}
		if opened, closed := db.opened.Load(), db.closed.Load(); opened != run || closed != run {
			t.Errorf("run %d: opened %d, connections closed %d; want the handle of each run opened and closed", run, opened, closed)
		}
	}
}

func TestSQLPoolCloseLeavesAHandleInUse(t *testing.T) {
	db := installFakeDB(t, func(string, []driver.Value) fakeAnswer { return fakeAnswer{} })
	step := sqlProcessor(t, nil).(*sqlStep)
	c := sqlSettings{host: "db.example"}
	h, release, err := step.pool.get("k", func() (*sql.DB, error) { return step.open(c) })
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Ping(); err != nil { // the handle holds a connection
		t.Fatal(err)
	}
	if err := step.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := step.pool.size(); n != 0 {
		t.Errorf("pool size = %d, want the handle out of the pool", n)
	}
	if err := h.Ping(); err != nil {
		t.Fatalf("the handle was closed under its statement: %v", err)
	}
	release()
	if err := h.Ping(); err == nil || db.closed.Load() != 1 {
		t.Errorf("ping = %v, closed = %d: want the handle closed by its last release", err, db.closed.Load())
	}
	// A new statement opens a new handle.
	runSQL(t, step, "select 1", nil)
	if n := db.opened.Load(); n != 2 {
		t.Errorf("opened = %d, want 2", n)
	}
}

func TestSQLPoolCloseStopsTheIdleTimer(t *testing.T) {
	db := installFakeDB(t, func(string, []driver.Value) fakeAnswer { return fakeAnswer{} })
	step := sqlProcessor(t, nil).(*sqlStep)
	runSQL(t, step, "select 1", nil) // the handle is idle, its timer set
	if err := step.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	step.pool.mu.Lock()
	n := len(step.pool.dbs)
	step.pool.mu.Unlock()
	if n != 0 || db.closed.Load() != 1 {
		t.Errorf("handles = %d, closed = %d; want none left and one closed", n, db.closed.Load())
	}
	if err := step.Stop(context.Background()); err != nil { // a second stop has nothing to do
		t.Errorf("second stop: %v", err)
	}
}

func TestRemoteConnectionClosedWhenTheFlowStops(t *testing.T) {
	forEachProtocol(t, func(t *testing.T, e remoteEnv) {
		kept := sinkStep(t, e, "d", map[string]any{"disconnect": false})
		c := kept.(*remoteSink).t.conn
		r, results := stepRunner(t, flowdef.Sink, kept)
		for run := 1; run <= 2; run++ {
			if err := r.Start(); err != nil {
				t.Fatal(err)
			}
			before := e.conns()
			for _, name := range []string{"a", "b"} {
				m := message.New("x")
				m[FileName] = name
				sendOne(t, r, results, m)
			}
			if n := e.conns() - before; n != 1 {
				t.Errorf("run %d: %d connections for two messages, want 1 kept connection", run, n)
			}
			if err := r.Stop(); err != nil {
				t.Fatal(err)
			}
			c.mu.Lock()
			open := c.cur != nil
			c.mu.Unlock()
			if open {
				t.Errorf("run %d: the kept connection is open after stop", run)
			}
		}
	})
}

func TestSMBActionForwardsStop(t *testing.T) {
	e := newSMBEnv(t)
	a := mustProcessor(t, stepdef.Action, e.uri("smb", "d"), e.opts(map[string]any{"disconnect": false})).(stepdef.ActionProcessor)
	m := message.New("x")
	m[FileName] = "a"
	if _, err := a.Process(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	c := a.(sinkAction).sink.(*remoteSink).t.conn
	if err := a.(stepdef.Stopper).Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cur != nil {
		t.Error("the smb action kept its connection after stop")
	}
}

func TestHTTPStepClosesIdleConnectionsOnStop(t *testing.T) {
	var closed atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateClosed {
			closed.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	p := mustProcessor(t, stepdef.Action, "rest", map[string]any{
		"host": srv.URL, "path": "x", "method": "get", "trustStoreFile": testTrustStore, "trustStorePassword": testPassword,
	})
	r, results := stepRunner(t, flowdef.Action, p)
	for run := int32(1); run <= 2; run++ {
		if err := r.Start(); err != nil {
			t.Fatal(err)
		}
		sendOne(t, r, results, message.New(""))
		if n := closed.Load(); n != run-1 {
			t.Fatalf("run %d: %d connections closed while the flow runs, want the call's kept alive", run, n)
		}
		if err := r.Stop(); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the idle connection to be closed", func() bool { return closed.Load() == run })
	}
}
