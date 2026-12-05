package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"dif/engine"
	"dif/internal/mcp"
	"dif/internal/suggest"
)

// mcpOperator implements mcp.FlowOperator over the installed flows of a
// gateway: the same methods of flows its REST gateway calls, beside the
// gateway and never through one of its routes. Like the gateway it runs each
// operation on the lifetime of the service, so ctx, the request's, does not
// abort an install or an uninstall in flight. It logs one audit line per call.
type mcpOperator struct{ s *Service }

// Outcomes of the audit line of an operate call.
const (
	outcomeOK           = "ok"
	outcomePartial      = "partial" // uninstalled, but not everything went to plan
	outcomeFailed       = "failed"
	outcomeNotInstalled = "not_installed"
	outcomeStopping     = "stopping"
)

// Install installs the flow of dil under id, as POST .../install does.
func (o mcpOperator) Install(_ context.Context, id string, dil []byte, stopTimeout time.Duration) mcp.InstallOutcome {
	began := time.Now()
	f := o.s.installed()
	if f == nil {
		o.audit("install", id, outcomeStopping, "", began)
		return mcp.InstallOutcome{Err: mcp.ErrServiceStopping}
	}
	rep := f.Install(id, dil, stopTimeout)
	out := mcp.InstallOutcome{Flow: rep.Flow, Stage: rep.Stage, Diagnostics: rep.Diagnostics, Warnings: rep.Warnings, Step: rep.Step,
		Err: operateError(f, id, rep.Err)}
	if st, ok := f.Get(id); ok {
		out.State = st.State
	}
	o.audit("install", id, outcomeOf(out.Err), rep.Stage, began)
	return out
}

// Control applies action to the flow installed under id, as the lifecycle
// calls of the gateway do: a restart is a stop and then a start.
func (o mcpOperator) Control(_ context.Context, id string, action mcp.FlowAction, stopTimeout time.Duration) (engine.State, error) {
	began := time.Now()
	f := o.s.installed()
	var err error
	switch {
	case f == nil:
		err = ErrStopping
	case action == mcp.ActionStart:
		err = f.Start(id)
	case action == mcp.ActionStop:
		err = f.Stop(id, stopTimeout)
	case action == mcp.ActionRestart:
		if err = f.Stop(id, stopTimeout); err == nil {
			err = f.Start(id)
		}
	case action == mcp.ActionPause:
		err = f.Pause(id)
	case action == mcp.ActionResume:
		err = f.Resume(id)
	default:
		err = fmt.Errorf("unknown action %q", action)
	}
	err = operateError(f, id, err)
	var state engine.State
	if st, ok := f.Get(id); ok && err == nil {
		state = st.State
	}
	o.audit(string(action), id, outcomeOf(err), "", began)
	return state, err
}

// Uninstall uninstalls the flow installed under id. flows.Uninstall joins
// (errors.Join) what went wrong after the flow was uninstalled, its views or
// its install store: those become warnings, and the flow counts as
// uninstalled. Any other error leaves it installed.
func (o mcpOperator) Uninstall(_ context.Context, id string, stopTimeout time.Duration) ([]string, error) {
	began := time.Now()
	f := o.s.installed()
	err := ErrStopping
	if f != nil {
		err = f.Uninstall(id, stopTimeout)
	}
	var joined interface{ Unwrap() []error }
	if err != nil && !errors.Is(err, ErrStopping) && !errors.Is(err, ErrNotInstalled) && errors.As(err, &joined) {
		var warnings []string
		for _, e := range joined.Unwrap() {
			warnings = append(warnings, e.Error())
		}
		o.audit("uninstall", id, outcomePartial, "", began)
		return warnings, nil
	}
	err = operateError(f, id, err)
	o.audit("uninstall", id, outcomeOf(err), "", began)
	return nil, err
}

// operateError maps an error of f to one the MCP tools recognise: a flow that
// is not installed, with the installed ids that look like id, or a service
// that stops.
func operateError(f *flows, id string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrStopping):
		return mcp.ErrServiceStopping
	case errors.Is(err, ErrNotInstalled):
		ne := &mcp.NotInstalledError{ID: id, Similar: suggest.Matching(id, f.ids(), 3)}
		// An uninstall of a stored id may add why the store still has it.
		var joined interface{ Unwrap() []error }
		if errors.As(err, &joined) {
			for _, e := range joined.Unwrap() {
				if e != ErrNotInstalled {
					ne.Note = "its stored version could not be deleted, so it returns at the next restart: " + e.Error()
				}
			}
		}
		return ne
	}
	return err
}

// outcomeOf is the outcome of the audit line of a call that ended with err.
func outcomeOf(err error) string {
	var notInstalled *mcp.NotInstalledError
	switch {
	case err == nil:
		return outcomeOK
	case errors.Is(err, mcp.ErrServiceStopping):
		return outcomeStopping
	case errors.As(err, &notInstalled):
		return outcomeNotInstalled
	}
	return outcomeFailed
}

// audit logs an operate call that came through MCP, as logFlowCall logs one
// of the gateway: never the document, a diagnostic, a step URI or an option.
func (o mcpOperator) audit(action, id, outcome, stage string, began time.Time) {
	attrs := []any{"via", "mcp", "action", action, "flow", logName(id), "outcome", outcome}
	if stage != "" && outcome != outcomeOK {
		attrs = append(attrs, "stage", stage)
	}
	attrs = append(attrs, "duration_ms", time.Since(began).Milliseconds())
	o.s.logger.Info("mcp flow call", attrs...)
}
