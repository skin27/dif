// Package api is the public entry point for running DIF flows.
package api

import (
	"dif/engine"
	flowimpl "dif/flows/impl"
	"dif/message"
	stepdef "dif/steps/definition"
	stepimpl "dif/steps/impl"
	"dif/steps/registry"
)

type (
	Message        = message.Message
	Result         = engine.Result
	State          = engine.State
	Engine         = engine.Engine
	FlowStatus     = engine.FlowStatus
	GroupStatus    = engine.GroupStatus
	StepDefinition = stepdef.Definition
	StepInfo       = registry.StepInfo
	OptionInfo     = registry.OptionInfo
	EffectInfo     = registry.EffectInfo
	StepExample    = stepdef.Example
)

// Tiers of the step catalog (StepInfo.Tier).
const (
	TierCore     = registry.TierCore
	TierExtended = registry.TierExtended
)

// Body is the message key of the body.
const Body = message.Body

const (
	Stopped = engine.Stopped
	Started = engine.Started
	Paused  = engine.Paused
)

// steps is the processor registry used by Load, holding the built-in steps.
var steps = func() *registry.Registry {
	r := registry.New()
	if err := stepimpl.Register(r); err != nil {
		panic(err) // the built-in schemas are embedded, so this is a programming error
	}
	return r
}()

// loaderOptions are the collaborators the flow loader takes: the Simple
// language for options.partitionBy, and the registry for which steps exist.
func loaderOptions() flowimpl.Options {
	return flowimpl.Options{PartitionKey: stepimpl.CompilePartitionKey, StepKnown: steps.Has}
}

// RegisterStep adds a step processor that flows loaded afterwards can use. Its
// schema may put it in the core tier of the catalog ("tier": "core"), and its
// Examples are shown by dif catalog as those of a built-in step.
func RegisterStep(d StepDefinition) error { return steps.Register(d) }

// StepCatalog returns the steps flows can use: the built-in steps and those
// added with RegisterStep, sorted by name and kind.
func StepCatalog() []StepInfo { return steps.Steps() }

// NewEngine returns an engine without flows; register loaded flows with Add.
func NewEngine() *Engine { return engine.New() }

// Flow is a loaded flow with lifecycle methods (Start, Pause, Resume, Stop,
// State, Wait), Send to hand it a message while it runs (one-way), Request to
// call it like a function and get its reply (request-reply), and NewMessage
// to build its configured message.
type Flow struct {
	*engine.Runner
}

// Load reads a DIL flow from path and builds it. Every step's options are
// validated against its schema; a flow with an unknown or invalid step is
// not loaded. The flow is Stopped until Start is called; onResult is called
// for every message it processes. A .dil file is DIL text (docs/dil-language.md).
func Load(path string, onResult func(*Result, error)) (*Flow, error) {
	data, err := readDocument(path)
	if err != nil {
		return nil, err
	}

	return LoadBytes(data, onResult)
}

// LoadBytes builds a flow from an already resolved document. Relative resource
// paths retain their existing meaning: relative to the process working directory.
// The document is DIL JSON, or DIL text when it is not JSON and starts with a
// comment or a word.
func LoadBytes(data []byte, onResult func(*Result, error)) (*Flow, error) {
	f, err := parseFlow(data, steps.Processor)
	if err != nil {
		return nil, err
	}
	return newFlow(f, onResult, defaultEvents, defaultErrors, nil, nil), nil
}
