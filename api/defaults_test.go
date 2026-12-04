package api

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
)

// The default runtime is made by the first package-level function that needs
// it, not by importing the package, and not by explicit runtimes or by the
// functions that only read its state. The test runs itself in a process of
// its own, so that no other test has used the default runtime before.
func TestDefaultRuntimeIsLazy(t *testing.T) {
	if os.Getenv("DIF_TEST_DEFAULT_RUNTIME") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDefaultRuntimeIsLazy$", "-test.count=1")
		cmd.Env = append(os.Environ(), "DIF_TEST_DEFAULT_RUNTIME=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}

	if defaults.built() != nil || defaults.steps != nil {
		t.Fatal("importing the package made the default wiring")
	}
	hello := helloFlow(t)

	// An explicit runtime works without the default one.
	rt, err := NewRuntime(ChannelConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	f, err := rt.LoadBytes(hello, nil)
	if err != nil {
		t.Fatal(err)
	}
	if f == nil || defaults.built() != nil {
		t.Fatal("an explicit runtime made the default runtime")
	}

	// Reading the state of the default runtime does not make it.
	if Errors("", 0) != nil || ErrorsByGroup("", 0) != nil || DefaultViews() != nil {
		t.Error("the default runtime has state before anything was loaded into it")
	}
	if _, _, err := GetDefaultView("v", "k"); err != ErrViewNotFound {
		t.Errorf("GetDefaultView: err = %v, want ErrViewNotFound", err)
	}
	StopDefaultViews()
	if _, _, err := EvalExpression(context.Background(), "simple", "${store:s:k}", nil); err == nil || !strings.Contains(err.Error(), "no channel runtime is bound to the step") {
		t.Errorf("EvalExpression before the default runtime: err = %v, want the no-runtime error", err)
	}
	if defaults.built() != nil {
		t.Fatal("reading the default runtime made it")
	}

	// The first package-level load makes it.
	if _, err := LoadBytes(hello, nil); err != nil {
		t.Fatal(err)
	}
	if defaults.built() == nil || defaults.built() == rt {
		t.Fatal("LoadBytes did not make a default runtime of its own")
	}
}

// The first use of the default wiring from many goroutines at once makes one
// registry and one runtime (the race detector checks the rest).
func TestDefaultWiringConcurrentFirstUse(t *testing.T) {
	var d defaultWiring
	hello := helloFlow(t)
	const n = 16
	runtimes := make([]*Runtime, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			rt, err := d.defaultRuntime()
			if err != nil {
				t.Error(err)
			}
			if _, err := d.registry(); err != nil {
				t.Error(err)
			}
			runtimes[i] = rt
		})
	}
	wg.Wait()
	for _, rt := range runtimes[1:] {
		if rt != runtimes[0] {
			t.Fatal("more than one default runtime was made")
		}
	}
	if err := runtimes[0].Close(); err != nil {
		t.Error(err)
	}

	// The package-level functions from many goroutines at once.
	for range n {
		wg.Go(func() {
			if _, err := LoadBytes(hello, nil); err != nil {
				t.Error(err)
			}
			_ = StepCatalog()
			_ = Errors("", 0)
		})
	}
	wg.Wait()
}

// helloFlow reads a flow of one message source, which the tests load without
// starting it.
func helloFlow(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("../testdata/hello.json")
	if err != nil {
		t.Fatal(err)
	}
	return data
}
