// Package api is the public entry point for running DIF flows.
package api

import (
	"dif/engine"
	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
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

// RegisterStep adds a step processor that flows loaded afterwards can use, in
// every runtime: the step registry is the one thing the runtimes share. Its
// schema may put it in the core tier of the catalog ("tier": "core"), and its
// Examples are shown by dif catalog as those of a built-in step.
func RegisterStep(d StepDefinition) error {
	steps, err := stepRegistry()
	if err != nil {
		return err
	}
	return steps.Register(d)
}

// StepCatalog returns the steps flows can use: the built-in steps and those
// added with RegisterStep, sorted by name and kind. It is empty when the
// built-in steps cannot be registered, an error Load and the other functions
// that build flows return.
func StepCatalog() []StepInfo {
	steps, err := stepRegistry()
	if err != nil {
		return nil
	}
	return steps.Steps()
}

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
//
// The flows loaded without a Runtime share the default runtime, made on the
// first call: in-memory channels, stores, views, cookies and https listeners.
func LoadBytes(data []byte, onResult func(*Result, error)) (*Flow, error) {
	rt, err := defaults.defaultRuntime()
	if err != nil {
		return nil, err
	}
	steps, err := stepRegistry()
	if err != nil {
		return nil, err
	}
	f, err := parseFlow(steps, data, func(n *flowdef.Node) (stepdef.Processor, error) { return rt.processor(steps, n) })
	if err != nil {
		return nil, err
	}
	return newFlow(f, onResult, rt.events, rt.errors, nil, nil), nil
}
