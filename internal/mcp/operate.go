package mcp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"dif/api"
	"dif/engine"
	"dif/internal/suggest"
)

// FlowOperator changes the flows of a service that installs them one at a
// time, a gateway: the operate tools (dif_flow_install, dif_flow_control,
// dif_flow_uninstall) call it. It is optional in Config; without it those
// tools are not registered. The service implements it over the same core its
// REST gateway calls, never through the gateway.
//
// An operation runs on the lifetime of the service, not of ctx: once begun, an
// install or an uninstall is not aborted when the client goes away. Every
// method answers ErrServiceStopping while the service stops.
type FlowOperator interface {
	// Install builds the flow of dil, a DIL document with exactly one flow
	// whose id is id, and starts it in place of the flow installed under id;
	// the version it replaces gets stopTimeout to stop. The outcome says what
	// failed, if anything, and what is installed under id afterwards.
	Install(ctx context.Context, id string, dil []byte, stopTimeout time.Duration) InstallOutcome
	// Control applies action to the flow installed under id and returns its
	// state afterwards; stop and restart give it stopTimeout to stop. An
	// action its state does not allow is an error with the engine's reason.
	// A flow that is not installed is a *NotInstalledError.
	Control(ctx context.Context, id string, action FlowAction, stopTimeout time.Duration) (engine.State, error)
	// Uninstall stops the flow installed under id within stopTimeout and
	// forgets it. With a nil error it is uninstalled; warnings then say, in
	// words, what did not go to plan afterwards, such as an install store
	// that still holds it. An error means it is not uninstalled; a flow that
	// is not installed is a *NotInstalledError.
	Uninstall(ctx context.Context, id string, stopTimeout time.Duration) (warnings []string, err error)
}

// FlowAction is an action of dif_flow_control.
type FlowAction string

// The actions of dif_flow_control.
const (
	ActionStart   FlowAction = "start"   // start a stopped flow, resume a paused one
	ActionStop    FlowAction = "stop"    // stop it; it stays installed
	ActionRestart FlowAction = "restart" // stop, then start
	ActionPause   FlowAction = "pause"   // take no new messages
	ActionResume  FlowAction = "resume"  // take messages again
)

// flowActions are the actions of dif_flow_control, in the order its schema
// lists them.
var flowActions = []FlowAction{ActionStart, ActionStop, ActionRestart, ActionPause, ActionResume}

// The stages at which an install fails, as InstallOutcome.Stage names them.
const (
	StageResolve = "resolve" // the document does not parse, validate or hold the one flow id
	StagePolicy  = "policy"  // the capability policy of the service does not permit the flow
	StageLoad    = "load"    // its steps could not be built
	StageStop    = "stop"    // the version it replaces did not stop
	StageStart   = "start"   // it did not start
	StageStore   = "store"   // the install store did not keep it
)

// InstallOutcome is the outcome of FlowOperator.Install. Err is nil when the
// flow is installed and started; otherwise Stage says what failed, unless the
// service stops (ErrServiceStopping).
type InstallOutcome struct {
	Flow        *api.FlowInfo    // the flow of the document; nil when it could not be prepared
	State       engine.State     // the state of what is installed under the id afterwards; "" for nothing
	Stage       string           // "" on success; else one of the Stage constants
	Diagnostics []api.Diagnostic // the problems found, with their flow, step and option where known
	Warnings    []string         // what the install tolerated or what did not go to plan
	Step        string           // the step a failure belongs to when no diagnostic says
	Err         error
}

// ErrServiceStopping is the error of an operation that arrives while the
// service stops.
var ErrServiceStopping = errors.New("the service is stopping")

// NotInstalledError is the error of an operation on an id nothing is
// installed under.
type NotInstalledError struct {
	ID      string
	Similar []string // installed ids that look like ID
	Note    string   // what else the model should know, such as a stored version that returns at the next restart
}

func (e *NotInstalledError) Error() string {
	msg := fmt.Sprintf("flow %q is not installed in this service", e.ID)
	if e.Note != "" {
		msg += "; " + e.Note
	}
	if phrase := suggest.Phrase(e.Similar); phrase != "" {
		return msg + "; " + phrase
	}
	return msg + "; dif_runtime_status lists the flows"
}

// Bounds of the stopTimeoutMs argument of the operate tools.
const (
	// DefaultStopTimeout is how long a flow gets to stop gracefully when the
	// call does not say, as on the REST gateway.
	DefaultStopTimeout = 3 * time.Second
	// MaxStopTimeout bounds stopTimeoutMs.
	MaxStopTimeout = 60 * time.Second
)
