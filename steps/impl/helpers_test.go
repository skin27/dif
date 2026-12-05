package impl

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"strings"
	"sync"
	"testing"

	flowdef "dif/flows/definition"
	"dif/internal/channels"
	"dif/message"
	stepdef "dif/steps/definition"
	"dif/steps/registry"
)

// steps holds the built-in steps. Tests create processors through it, so
// every test also exercises the step's schema.
var steps = func() *registry.Registry {
	r := registry.New()
	if err := Register(r); err != nil {
		panic(err)
	}
	return r
}()

// testRuntimes are the channel runtimes of the running tests, by the name of
// the top-level test: the steps a test and its subtests build share one, as
// the flows of one DIF runtime do, and no two tests share one.
var testRuntimes sync.Map // string → *Channels

// testChannels returns the channel runtime of the test t, made on first use
// and closed when the test that made it ends.
func testChannels(t testing.TB) *Channels {
	t.Helper()
	root, _, _ := strings.Cut(t.Name(), "/")
	if c, ok := testRuntimes.Load(root); ok {
		return c.(*Channels)
	}
	c, err := NewChannels(channels.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if prev, loaded := testRuntimes.LoadOrStore(root, c); loaded {
		if err := c.Close(); err != nil { // a parallel subtest made one first
			t.Fatal(err)
		}
		return prev.(*Channels)
	}
	t.Cleanup(func() {
		testRuntimes.Delete(root)
		if err := c.Close(); err != nil {
			t.Errorf("close the channels of the test: %v", err)
		}
	})
	return c
}

// testBindings are what the loader binds to a step: the runtime of the test.
func testBindings(t testing.TB) stepdef.Params {
	return stepdef.Params{ChannelRuntimeKey: testChannels(t)}
}

func newProcessor(t testing.TB, kind, uri string, opts map[string]any) (stepdef.Processor, error) {
	return steps.ProcessorWithParams(&flowdef.Node{ID: "test-step", Kind: kind, URI: uri, Options: opts}, testBindings(t))
}

func mustProcessor(t *testing.T, kind, uri string, opts map[string]any) stepdef.Processor {
	t.Helper()
	p, err := newProcessor(t, kind, uri, opts)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// wantInvalid checks that the options are rejected with an error containing want.
func wantInvalid(t *testing.T, kind, uri string, opts map[string]any, want string) {
	t.Helper()
	_, err := newProcessor(t, kind, uri, opts)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s %v: err = %v, want containing %q", uri, opts, err, want)
	}
}

// process runs m through the action step uri with opts.
func process(t *testing.T, uri string, opts map[string]any, m message.Message) message.Message {
	t.Helper()
	p := mustProcessor(t, stepdef.Action, uri, opts).(stepdef.ActionProcessor)
	out, err := p.Process(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// newRouter creates the router step uri, in a position of kind, with opts
// and the given outbound links.
func newRouter(t testing.TB, kind, uri string, opts map[string]any, links ...stepdef.Link) (stepdef.RouterProcessor, error) {
	p, err := steps.ProcessorWithParams(&flowdef.Node{ID: "test-step", Kind: kind, URI: uri, Options: opts, Links: links, Next: make([]*flowdef.Node, len(links))}, testBindings(t))
	if err != nil {
		return nil, err
	}
	return p.(stepdef.RouterProcessor), nil
}

// route runs m through the router step uri and returns its routes.
func route(t *testing.T, uri string, opts map[string]any, links []stepdef.Link, m message.Message) []stepdef.Route {
	t.Helper()
	r, err := newRouter(t, stepdef.Router, uri, opts, links...)
	if err != nil {
		t.Fatal(err)
	}
	routes, err := r.Route(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	return routes
}

// captureLog sends the standard logger's output to the returned buffer for
// the rest of the test: what is logged to slog.Default() without a logger in
// the context, as slog.Default() writes to the standard logger.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	out, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(out)
		log.SetFlags(flags)
	})
	return &buf
}

// textLog returns a logger that writes text records without their time to w.
func textLog(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{ReplaceAttr: dropTime}))
}

// dropTime leaves the time out of a record, for a test to compare it.
func dropTime(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 && a.Key == slog.TimeKey {
		return slog.Attr{}
	}
	return a
}

// TestEverySchemaIsRegistered guards against a schema file without a step.
func TestEverySchemaIsRegistered(t *testing.T) {
	files, err := fs.Glob(schemas, "schemas/*.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		base := strings.TrimSuffix(strings.TrimPrefix(f, "schemas/"), ".json")
		idx := strings.LastIndex(base, "-")
		name, kind := base[:idx], base[idx+1:]
		if _, err := newProcessor(t, kind, name+":x", map[string]any{"path": "x", "name": "x"}); err != nil &&
			strings.Contains(err.Error(), "no processor") {
			t.Errorf("%s: %v", f, err)
		}
	}
	if len(files) != 138 {
		t.Errorf("found %d schemas, want 138", len(files))
	}
}
