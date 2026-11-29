package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dif/api"
	"dif/internal/channels"
	"dif/internal/service"
	"dif/message"
)

const cliViewDIL = `flow orders(history: true) {
  message as in
    -> setheader(name: "customerId", language: "simple", value: "${jq('.customer')}") as customer
    -> setheader(name: "amount", language: "simple", value: "${jq('.amount')}") as amount
    -> passthrough as charge
}

view customer-totals {
  from: "orders/charge"
  durable: true
  key: "${header.customerId}"
  fields: {
    orders: { op: "count" }
    total:  { op: "sum", value: "${header.amount}" }
  }
}
`

func TestCLIViewOfflineJournalAndMaterialize(t *testing.T) {
	workDir := t.TempDir()
	dataDir := t.TempDir()
	flowPath := filepath.Join(workDir, "orders.dil")
	if err := os.WriteFile(flowPath, []byte(cliViewDIL), 0600); err != nil {
		t.Fatal(err)
	}

	// Produce messages into history and durable view journal.
	rt, err := api.NewRuntime(api.ChannelConfig{
		Directory: dataDir,
		History:   &api.HistoryConfig{Record: channels.HistoryRecordAll},
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := api.PrepareProgram(context.Background(), []api.ProgramSource{{Name: flowPath, Path: flowPath}}, api.ProgramLimits{})
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := p.Load(context.Background(), rt, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := loaded.StartViews(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, f := range loaded.Flows {
		if err := f.Start(); err != nil {
			t.Fatal(err)
		}
	}
	for _, body := range []string{
		`{"customer":"alice","amount":120}`,
		`{"customer":"alice","amount":40}`,
		`{"customer":"bob","amount":80}`,
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if _, err := loaded.Flows[0].Request(ctx, message.New(body)); err != nil {
			cancel()
			t.Fatal(err)
		}
		cancel()
	}
	// Wait for durable view to project all 3 events.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if vs := rt.Views(); len(vs) == 1 && vs[0].Events == 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	for _, f := range loaded.Flows {
		f.Stop()
	}
	rt.Close()

	// 1. Offline journal list: dif view --dir <dataDir>
	var out, errOut bytes.Buffer
	code := Run([]string{"view", "--dir", dataDir}, nil, &out, &errOut)
	if code != 0 || !strings.Contains(out.String(), "customer-totals") {
		t.Fatalf("view --dir code=%d out=%q err=%q", code, out.String(), errOut.String())
	}

	// 2. Offline journal query: dif view customer-totals --dir <dataDir> --where "total>=100" --sort -total --limit 5
	out.Reset()
	errOut.Reset()
	code = Run([]string{"view", "customer-totals", "--dir", dataDir, "--where", "total>=100", "--sort", "-total", "--limit", "5"}, nil, &out, &errOut)
	if code != 0 || !strings.Contains(out.String(), "alice") || strings.Contains(out.String(), "bob") {
		t.Fatalf("view query code=%d out=%q err=%q", code, out.String(), errOut.String())
	}

	// 3. Offline ad-hoc materialization from history + .dil file (JSON output)
	out.Reset()
	errOut.Reset()
	code = Run([]string{"view", "customer-totals", "--dir", dataDir, "--file", flowPath, "--sort", "-total", "--output", "json"}, nil, &out, &errOut)
	if code != 0 {
		t.Fatalf("view --file code=%d err=%q", code, errOut.String())
	}
	var rows []map[string]any
	if err := json.Unmarshal(out.Bytes(), &rows); err != nil {
		t.Fatalf("decode json: %v\n%s", err, out.String())
	}
	if len(rows) != 2 || rows[0]["key"] != "alice" || rows[0]["total"] != float64(160) || rows[1]["key"] != "bob" {
		t.Fatalf("materialized rows = %+v", rows)
	}

	// 4. dif describe shows VIEW
	out.Reset()
	errOut.Reset()
	code = Run([]string{"describe", flowPath}, nil, &out, &errOut)
	if code != 0 || !strings.Contains(out.String(), "VIEW: customer-totals; from: orders/charge") {
		t.Fatalf("describe code=%d out=%q err=%q", code, out.String(), errOut.String())
	}

	// 5. dif explain covers all 4 view diagnostic codes
	for _, diagCode := range []string{"view-invalid", "view-unknown-flow", "view-unknown-step", "view-no-history"} {
		out.Reset()
		errOut.Reset()
		if code := Run([]string{"explain", diagCode}, nil, &out, &errOut); code != 0 || !strings.Contains(out.String(), diagCode) {
			t.Errorf("explain %s failed: code=%d out=%q err=%q", diagCode, code, out.String(), errOut.String())
		}
	}
}

func TestCLIViewRemoteAddress(t *testing.T) {
	workDir := t.TempDir()
	dataDir := t.TempDir()
	src := `flow orders(history: true) {
  timer(repeatCount: 2, period: 10) as in
    -> setheader(name: "customerId", language: "constant", value: "alice") as c
    -> setheader(name: "amount", language: "constant", value: "30") as a
    -> passthrough as charge
}

view customer-totals {
  from: "orders/charge"
  durable: true
  key: "${header.customerId}"
  fields: {
    orders: { op: "count" }
    total:  { op: "sum", value: "${header.amount}" }
  }
}
`
	flowPath := filepath.Join(workDir, "orders.dil")
	if err := os.WriteFile(flowPath, []byte(src), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(replayTokenEnv, "cli-view-token")

	opts, err := service.ParseOptions([]string{"--file", flowPath}, func(string) string { return "" }, false)
	if err != nil {
		t.Fatal(err)
	}
	opts.Channels = &api.ChannelConfig{
		Directory: dataDir,
		History:   &api.HistoryConfig{Record: channels.HistoryRecordAll},
	}
	var logs bytes.Buffer
	svc := service.New(opts, &logs)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- svc.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		svc.Handler().ServeHTTP(w, r)
	}))
	defer srv.Close()

	// Wait until remote view has projected both ticks.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var out, errOut bytes.Buffer
		if code := Run([]string{"view", "customer-totals", "--address", srv.URL, "--key", "alice", "--output", "json"}, nil, &out, &errOut); code == 0 && strings.Contains(out.String(), `"total": 60`) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("remote dif view did not observe total=60 in time; logs:\n%s", logs.String())
}

func TestCLIValidateViewDiagnostics(t *testing.T) {
	dir := t.TempDir()
	badPath := filepath.Join(dir, "bad.dil")
	src := `flow orders { message as in -> passthrough as charge }
view broken {
  from: "orders/missing"
  start: "latest"
  key: "${header.id}"
  fields: { n: { op: "count" } }
}
`
	if err := os.WriteFile(badPath, []byte(src), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code := Run([]string{"validate", badPath}, nil, &out, &errOut)
	if code == 0 || !strings.Contains(out.String(), "view-unknown-step") {
		t.Fatalf("validate bad view: code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
}
