package api

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dif/message"
)

// TestRestOneWayExchange checks that a rest source with exchange: "one-way"
// behaves as one with exchangePattern: "InOnly": the client gets its request
// back at once, and the flow goes on without it to its end.
func TestRestOneWayExchange(t *testing.T) {
	for _, option := range []string{`exchange: "one-way"`, `exchangePattern: "InOnly"`, `exchange: "one-way", exchangePattern: "InOnly"`} {
		t.Run(option, func(t *testing.T) {
			addr, c := freeLocalAddr(t), boundaryClient(t)
			path := filepath.Join(t.TempDir(), "intake.dil")
			src := fmt.Sprintf(`flow intake {
  rest(method: "post", path: "/orders", address: %q, serverIdentityFile: %q, serverIdentityPassword: %q, %s) as in
    -> delay(milliseconds: 500) as wait
    -> setbody(language: "constant", expression: "processed") as done
}
`, addr, boundaryIdentity, boundaryPassword, option)
			if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
				t.Fatal(err)
			}
			rt, err := NewRuntime(ChannelConfig{})
			if err != nil {
				t.Fatal(err)
			}
			results := make(chan *Result, 4)
			prog, err := rt.LoadProgram(path, func(_ string, res *Result, err error) {
				if err == nil {
					results <- res
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range prog.Flows {
				if err := f.Start(); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() {
				for _, f := range prog.Flows {
					f.Stop()
				}
				rt.Close()
			})
			url := "https://" + addr + "/orders"
			waitURL(t, c, url)
			start := time.Now()
			status, body := postOrder(t, c, url)
			if status != 200 || body != `{"sku":"BOOK-1"}` {
				t.Fatalf("reply = %d %q, want the request at once", status, body)
			}
			if d := time.Since(start); d >= 500*time.Millisecond {
				t.Errorf("the reply took %v: it waited for the flow", d)
			}
			select {
			case res := <-results:
				if res.Message[message.Body] != "processed" {
					t.Errorf("the flow ended with %v", res.Message[message.Body])
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the flow did not go on to its end")
			}
		})
	}
}

// programDiagnostics prepares the DIL text src as file name and returns the
// diagnostics of the program.
func programDiagnostics(t *testing.T, name, src string) []Diagnostic {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := PrepareProgram(context.Background(), []ProgramSource{{Name: name, Path: path}}, ProgramLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.CheckFlowLinks(nil); err != nil {
		t.Fatal(err)
	}
	return p.Info().Diagnostics
}

func withCode(ds []Diagnostic, codes ...string) []Diagnostic {
	var out []Diagnostic
	for _, d := range ds {
		for _, c := range codes {
			if d.Code == c {
				out = append(out, d)
			}
		}
	}
	return out
}

const nightly = `flow nightly {
  timer:nightly(period: 86400000) as tick
    -> setoneway
    -> https:/report(connection: "erp") as send
    -> return(expression: "done")
}

connection erp {
  type: "https"
  url: "https://erp.example/api"
}
`

// TestNightlyExchangeDiagnostics checks the nightly flow of the README: the
// setoneway step is an exchange-step info and the return a reply-unused
// warning, both at their steps and with hints, that show no value.
func TestNightlyExchangeDiagnostics(t *testing.T) {
	ds := withCode(programDiagnostics(t, "nightly.dil", nightly), "exchange-step", "reply-unused", "exchange-mismatch")
	want := []struct {
		code, severity, step, message, hint string
		line, col                           int
	}{
		{"exchange-step", SeverityInfo, "setoneway-1", "the exchange is set in the middle of the flow", "a timer source is always one-way; remove this step", 3, 8},
		{"reply-unused", SeverityWarning, "return-1", "the timer source is one-way, so nothing receives this reply", "remove this step", 5, 8},
	}
	if len(ds) != len(want) {
		t.Fatalf("got %v", ds)
	}
	for i, w := range want {
		d := ds[i]
		if d.Code != w.code || d.Severity != w.severity || d.Step != w.step || d.Message != w.message || !strings.HasPrefix(d.Hint, w.hint) ||
			d.File != "nightly.dil" || d.Line != w.line || d.Col != w.col {
			t.Errorf("%d: %+v, want %+v", i, d, w)
		}
		if strings.Contains(d.Message+d.Hint, "done") || strings.Contains(d.Message+d.Hint, "erp.example") {
			t.Errorf("%d: shows a value: %+v", i, d)
		}
	}
	for _, code := range []string{"exchange-step", "reply-unused", "exchange-mismatch"} {
		if text, ok := ExplainDiagnostic(code); !ok || text == "" {
			t.Errorf("dif explain %s has no text", code)
		}
	}
}

// TestReplyUnusedFalsePositives checks that return is not reported where a
// sender may wait for the reply: a source that has the choice and keeps
// request-reply, a flowlink source (the target of request-reply flowlinks), a
// message source (send or request by hand), a queue source (the sender
// decides) and a service source (its contract decides).
func TestReplyUnusedFalsePositives(t *testing.T) {
	for name, src := range map[string]string{
		"rest": `flow f {
  rest(method: "post", path: "/x") as in -> return(expression: "ok")
}`,
		"rest request-reply": `flow f {
  rest(method: "post", path: "/x", exchange: "request-reply") as in -> return(expression: "ok")
}`,
		"flowlink target": `flow caller {
  timer:t as tick -> flowlink(targetFlowId: "f", exchange: "request-reply") as call -> log
}
flow f {
  flowlink as in -> return(expression: "ok")
}`,
		"message": `flow f {
  message as in -> return(expression: "ok")
}`,
		"queue": `flow f {
  queue:orders as in -> return(expression: "ok")
}`,
	} {
		ds := programDiagnostics(t, "f.dil", src+"\n")
		if got := withCode(ds, "reply-unused", "exchange-mismatch"); len(got) != 0 {
			t.Errorf("%s: %v", name, got)
		}
	}
	// A source set to one-way: its reply went out at once.
	ds := withCode(programDiagnostics(t, "f.dil", `flow f {
  rest(method: "post", path: "/x", exchange: "one-way") as in -> return(expression: "ok")
}
`), "reply-unused")
	if len(ds) != 1 || ds[0].Step != "return-1" || !strings.Contains(ds[0].Message, "source in is set to one-way") || !strings.Contains(ds[0].Hint, `exchange: "request-reply"`) {
		t.Errorf("one-way rest: %v", ds)
	}
}

// TestExchangeMismatch checks the exchange-mismatch warning: a request-reply
// flowlink into a flow whose flowlink source is one-way, at the flowlink step;
// nothing for a one-way flowlink, nor for a request-reply one into a source
// that keeps request-reply.
func TestExchangeMismatch(t *testing.T) {
	program := func(callerOpts, sourceOpts string) string {
		return fmt.Sprintf(`flow front {
  rest(method: "post", path: "/orders") as in
    -> flowlink(targetFlowId: "back"%s) as to-back
}

flow back {
  flowlink%s as from-front
    -> log
}
`, callerOpts, sourceOpts)
	}
	ds := withCode(programDiagnostics(t, "link.dil", program("", `(exchange: "one-way")`)), "exchange-mismatch")
	if len(ds) != 1 {
		t.Fatalf("got %v, want one exchange-mismatch", ds)
	}
	d := ds[0]
	if d.Severity != SeverityWarning || d.Flow != "front" || d.Step != "to-back" || d.Line != 3 || d.Col != 8 || d.File != "link.dil" ||
		!strings.Contains(d.Message, "flow back") || !strings.Contains(d.Message, "source from-front is one-way") || !strings.Contains(d.Hint, `exchange: "one-way"`) {
		t.Errorf("%+v", d)
	}
	for _, tc := range []struct{ caller, source string }{
		{`, exchange: "one-way"`, `(exchange: "one-way")`},
		{`, exchangePattern: "InOnly"`, `(exchange: "one-way")`},
		{"", ""},
		{"", `(exchange: "request-reply")`},
	} {
		if got := withCode(programDiagnostics(t, "link.dil", program(tc.caller, tc.source)), "exchange-mismatch"); len(got) != 0 {
			t.Errorf("caller %q, source %q: %v", tc.caller, tc.source, got)
		}
	}
	// The designer's spelling of the caller counts too.
	if got := withCode(programDiagnostics(t, "link.dil", program(`, exchangePattern: "InOut"`, `(exchange: "one-way")`)), "exchange-mismatch"); len(got) != 1 {
		t.Errorf("InOut caller: %v", got)
	}
}

// TestExchangeOptionsContradict checks that exchange and exchangePattern set
// to different exchanges on one step is an option-enum error at exchange,
// which shows neither value.
func TestExchangeOptionsContradict(t *testing.T) {
	src := "flow f {\n  rest(method: \"post\", path: \"/x\", exchange: \"one-way\", exchangePattern: \"InOut\") as in\n    -> log\n}\n"
	path := filepath.Join(t.TempDir(), "f.dil")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := PrepareProgram(context.Background(), []ProgramSource{{Name: "f.dil", Path: path}}, ProgramLimits{})
	ds := ErrorDiagnostics(err)
	if len(ds) != 1 {
		t.Fatalf("err = %v, diagnostics %v", err, ds)
	}
	d := ds[0]
	if d.Code != CodeOptionEnum || d.Option != "exchange" || d.Step != "in" || d.Line != 2 || d.Col != 36 || d.Severity != SeverityError {
		t.Errorf("%+v", d)
	}
	var de *DiagnosticsError
	if !errors.As(err, &de) || strings.Contains(err.Error(), "InOut") || strings.Contains(err.Error(), "-way") {
		t.Errorf("err = %v", err)
	}
}
