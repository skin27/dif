package api

import (
	"fmt"
	"sync"

	flowdef "dif/flows/definition"
	flowimpl "dif/flows/impl"
	stepdef "dif/steps/definition"
	stepimpl "dif/steps/impl"
	"dif/steps/registry"
)

// defaults is what the package-level functions use, built on first use and
// never at import: the step registry, which every runtime shares (it holds the
// built-in steps and those added with RegisterStep), and the default runtime of
// the flows loaded without one. A construction error is returned to the
// caller that needed the part, and the next call tries again.
var defaults defaultWiring

type defaultWiring struct {
	mu      sync.Mutex
	steps   *registry.Registry
	runtime *Runtime
}

// registry returns the step registry, building it on first use.
func (d *defaultWiring) registry() (*registry.Registry, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.steps == nil {
		r := registry.New()
		if err := stepimpl.Register(r); err != nil {
			return nil, fmt.Errorf("register the built-in steps: %w", err)
		}
		d.steps = r
	}
	return d.steps, nil
}

// defaultRuntime returns the runtime of the flows loaded without one, building
// it on first use: in-memory channels, with no history.
func (d *defaultWiring) defaultRuntime() (*Runtime, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.runtime == nil {
		rt, err := NewRuntime(ChannelConfig{})
		if err != nil {
			return nil, fmt.Errorf("default runtime: %w", err)
		}
		d.runtime = rt
	}
	return d.runtime, nil
}

// built returns the default runtime if it was built, else nil: what the
// functions that only read its state use, since a runtime nothing was loaded
// into has no state to read.
func (d *defaultWiring) built() *Runtime {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.runtime
}

// defaultChannels returns the channels of the default runtime if it was built,
// else nil; it does not build it.
func defaultChannels() *stepimpl.Channels {
	if rt := defaults.built(); rt != nil {
		return rt.channels
	}
	return nil
}

// stepRegistry returns the step registry of every runtime.
func stepRegistry() (*registry.Registry, error) { return defaults.registry() }

// loaderOptions are the collaborators the flow loader takes: the Simple
// language for options.partitionBy, and the registry for which steps exist.
func loaderOptions(steps *registry.Registry) flowimpl.Options {
	return flowimpl.Options{PartitionKey: stepimpl.CompilePartitionKey, StepKnown: steps.Has}
}

// processor creates the processor of n with the registry steps, bound to the
// runtime r: its channels, stores, views, cookies and listeners.
func (r *Runtime) processor(steps *registry.Registry, n *flowdef.Node) (stepdef.Processor, error) {
	return steps.ProcessorWithParams(n, stepdef.Params{stepimpl.ChannelRuntimeKey: r.channels, stepimpl.FlowRuntimeKey: n.Flow})
}
