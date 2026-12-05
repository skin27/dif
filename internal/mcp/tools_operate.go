package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"dif/api"
)

// Names of the operate tools.
const (
	toolFlowInstall   = "dif_flow_install"
	toolFlowControl   = "dif_flow_control"
	toolFlowUninstall = "dif_flow_uninstall"
)

// operateNote is what every operate tool says about the lifetime of its call.
const operateNote = " The operation runs on the lifetime of the service: it is not aborted when the client disconnects."

// operateTools returns the operate tools when s has an operator, in their
// listing order. Their annotations are hints a host uses to decide what to
// confirm with its user; each is chosen for the worst case of its tool.
func (s *Server) operateTools() []registeredTool {
	if s.operator == nil {
		return nil
	}
	return []registeredTool{
		{def: Tool{
			Name:  toolFlowInstall,
			Title: "Install a flow in the running DIF service",
			Description: "Install a flow in this running DIF service, or replace the flow installed under the same id. It builds the flow of source, one DIL document (.dil text, DIL JSON, YAML or XML, inline) with exactly one flow whose id is id, " +
				"stops the version installed under id (gracefully within stopTimeoutMs, then by cancelling what it still does) and starts the new one, which then talks to the systems its steps name. " +
				"The install is subject to the service's capability policy. Until the new version is built the installed one keeps running: a document that does not validate, is not permitted or cannot be built changes nothing, " +
				"and a new version that does not start leaves nothing installed under id. Validate the document with dif_validate and test it with dif_test first. " +
				"On success it answers the flow's id, name, state and steps (ids, kinds, step types, the steps they link to) and the warnings of the install. " +
				"A failure is an error whose answer gives the stage that failed (resolve, policy, load, stop, start or store), the diagnostics as dif_validate gives them, the failing step when known, and installedNow: what is installed under id now. " +
				"This changes what the service runs and may replace a running flow: a host should confirm the install, and the id, with its user." + operateNote + errorTextNote,
			InputSchema: closedSchema(map[string]any{
				"id":            map[string]any{"type": "string", "minLength": 1, "description": "The id to install the flow under: the id of the one flow of source."},
				"source":        map[string]any{"type": "string", "minLength": 1, "description": "One DIL document, inline: .dil text, DIL JSON, YAML or XML, with exactly one flow, whose id is id."},
				"stopTimeoutMs": stopTimeoutSchema("the version it replaces"),
			}, "id", "source"),
			// Not read-only. Destructive: it replaces and stops the version
			// installed under id, and a new version that does not start leaves
			// nothing installed. Not idempotent: installing the same document
			// again stops and starts the flow again, interrupting its work.
			// Open world: the flow it starts talks to the systems its steps
			// name (endpoints, files, brokers), outside this service.
			Annotations: &ToolAnnotations{ReadOnlyHint: false, DestructiveHint: true, IdempotentHint: false, OpenWorldHint: true},
		}, run: s.toolFlowInstall},
		{def: Tool{
			Name:  toolFlowControl,
			Title: "Start, stop, restart, pause or resume a flow of the running DIF service",
			Description: "Change the state of a flow installed in this running DIF service and answer its state afterwards (started, paused or stopped). " +
				"start starts a stopped flow and resumes a paused one; stop stops it, gracefully within stopTimeoutMs and then by cancelling what it still does, and it stays installed; restart is a stop and then a start; " +
				"pause makes it take no new messages, letting those in progress complete; resume lets it take messages again. An action the flow's state does not allow is an error with the reason. " +
				"A stop or restart interrupts the work of the flow, and a start, restart or resume lets it talk to the systems its steps name again: a host should confirm the action with its user. " +
				"An unknown id is an error that names the installed ids that look like it." + operateNote + errorTextNote,
			InputSchema: closedSchema(map[string]any{
				"id": map[string]any{"type": "string", "minLength": 1, "description": "The id of an installed flow, as dif_runtime_status lists it."},
				"action": map[string]any{"type": "string", "enum": flowActions,
					"description": "start, stop, restart, pause or resume."},
				"stopTimeoutMs": stopTimeoutSchema("the flow, for stop and restart,"),
			}, "id", "action"),
			// Not read-only. Destructive: a stop or restart cancels what the
			// flow still does after the timeout, so messages in progress may
			// fail; no single action is merely additive. Not idempotent: a
			// restart interrupts the flow every time, and a pause of a paused
			// flow is refused. Open world: a start, restart or resume lets the
			// flow talk to the systems its steps name again.
			Annotations: &ToolAnnotations{ReadOnlyHint: false, DestructiveHint: true, IdempotentHint: false, OpenWorldHint: true},
		}, run: s.toolFlowControl},
		{def: Tool{
			Name:  toolFlowUninstall,
			Title: "Uninstall a flow from the running DIF service",
			Description: "Uninstall a flow from this running DIF service: stop it, gracefully within stopTimeoutMs and then by cancelling what it still does, and forget it, also in the service's install directory, so that it does not return at a restart. " +
				"Installing it again needs its source. The answer lists in warnings what did not go to plan after the flow was uninstalled, such as an install directory that still holds it, so that it returns at the next restart. " +
				"A flow that does not stop stays installed, and the call is an error. An unknown id is an error that names the installed ids that look like it. " +
				"This cannot be undone from here: a host should confirm the uninstall with its user." + operateNote + errorTextNote,
			InputSchema: closedSchema(map[string]any{
				"id":            map[string]any{"type": "string", "minLength": 1, "description": "The id of an installed flow, as dif_runtime_status lists it."},
				"stopTimeoutMs": stopTimeoutSchema("the flow"),
			}, "id"),
			// Not read-only. Destructive: it stops the flow and deletes it.
			// Idempotent: once it is uninstalled, the same call finds nothing
			// and changes nothing. Closed world: it starts no flow and reaches
			// nothing but this process and its install directory.
			Annotations: &ToolAnnotations{ReadOnlyHint: false, DestructiveHint: true, IdempotentHint: true, OpenWorldHint: false},
		}, run: s.toolFlowUninstall},
	}
}

func stopTimeoutSchema(what string) map[string]any {
	return map[string]any{
		"type": "integer", "minimum": 0, "maximum": MaxStopTimeout.Milliseconds(), "default": DefaultStopTimeout.Milliseconds(),
		"description": fmt.Sprintf("How many milliseconds %s gets to stop gracefully before what it still does is cancelled: %d by default, at most %d.",
			what, DefaultStopTimeout.Milliseconds(), MaxStopTimeout.Milliseconds()),
	}
}

// stopTimeoutOf returns the stop timeout of a call: ms when it is given and
// in range.
func stopTimeoutOf(ms *int64) (time.Duration, error) {
	if ms == nil {
		return DefaultStopTimeout, nil
	}
	if *ms < 0 || *ms > MaxStopTimeout.Milliseconds() {
		return 0, fmt.Errorf("stopTimeoutMs must be between 0 and %d milliseconds", MaxStopTimeout.Milliseconds())
	}
	return time.Duration(*ms) * time.Millisecond, nil
}

// requiredID returns id, or an error when it is blank.
func requiredID(id string) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("id is required: the id of a flow")
	}
	return nil
}

// operationError is the error a tool answers for err of the operator. A
// *NotInstalledError already names the ids that look like the unknown one.
func operationError(err error) error {
	if errors.Is(err, ErrServiceStopping) {
		return errors.New("the service is stopping: it takes no operation on its flows any more")
	}
	return err
}

// The answers of the operate tools.

// installAnswer is the answer of a successful dif_flow_install.
type installAnswer struct {
	ID       string       `json:"id"`
	Name     string       `json:"name,omitempty"`
	State    string       `json:"state"`
	Steps    []stepAnswer `json:"steps"`
	Warnings []string     `json:"warnings,omitempty"`
}

// installFailure is the answer of a failed dif_flow_install: what a model
// needs to fix the document, and what is installed under the id now.
type installFailure struct {
	ID                   string           `json:"id"`
	Error                string           `json:"error"`
	Stage                string           `json:"stage"`
	Diagnostics          []api.Diagnostic `json:"diagnostics"`
	DiagnosticsTruncated bool             `json:"diagnosticsTruncated,omitempty"`
	Step                 string           `json:"step,omitempty"`
	Warnings             []string         `json:"warnings,omitempty"`
	InstalledNow         string           `json:"installedNow"`
}

// controlAnswer is the answer of dif_flow_control.
type controlAnswer struct {
	ID     string `json:"id"`
	Action string `json:"action"`
	State  string `json:"state"`
}

// uninstallAnswer is the answer of dif_flow_uninstall.
type uninstallAnswer struct {
	ID          string   `json:"id"`
	Uninstalled bool     `json:"uninstalled"`
	Warnings    []string `json:"warnings,omitempty"`
}

func (s *Server) toolFlowInstall(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		ID            string `json:"id"`
		Source        string `json:"source"`
		StopTimeoutMs *int64 `json:"stopTimeoutMs"`
	}
	if err := decodeRuntimeArgs(raw, &args, "id, source, stopTimeoutMs"); err != nil {
		return nil, err
	}
	if err := requiredID(args.ID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(args.Source) == "" {
		return nil, errors.New("source is required: one DIL document with exactly one flow, whose id is id")
	}
	timeout, err := stopTimeoutOf(args.StopTimeoutMs)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := s.operator.Install(ctx, args.ID, []byte(args.Source), timeout)
	if out.Err != nil {
		if out.Stage == "" || errors.Is(out.Err, ErrServiceStopping) {
			return nil, operationError(out.Err)
		}
		return nil, failWith(installFailureOf(args.ID, out), out.Err)
	}
	answer := installAnswer{ID: args.ID, State: string(out.State), Steps: []stepAnswer{}, Warnings: out.Warnings}
	if out.Flow != nil {
		answer.Name = out.Flow.Name
		answer.Steps = stepsOf(out.Flow)
	}
	return answer, nil
}

// installFailureOf is the answer of an install of id that failed with out.
func installFailureOf(id string, out InstallOutcome) installFailure {
	ds, cut := capped(out.Diagnostics, maxListed)
	if ds == nil {
		ds = []api.Diagnostic{}
	}
	return installFailure{ID: id, Error: out.Err.Error(), Stage: out.Stage, Diagnostics: ds, DiagnosticsTruncated: cut,
		Step: out.Step, Warnings: out.Warnings, InstalledNow: installedNow(id, out)}
}

// installedNow says what is installed under id after an install that failed
// at out.Stage: before the stop of the installed version nothing changed;
// from the start of the new one on nothing is installed.
func installedNow(id string, out InstallOutcome) string {
	switch out.Stage {
	case StageStop:
		return fmt.Sprintf("The version installed before did not stop in time; it stays installed under %q (%s), and the new version is not installed.", id, stateWord(out.State))
	case StageStart:
		return fmt.Sprintf("The new version did not start, so nothing is installed under %q any more: the version installed before, if any, was stopped and removed.", id)
	case StageStore:
		return fmt.Sprintf("The new version could not be stored, so it was stopped and nothing is installed under %q any more: the version installed before, if any, was stopped and removed.", id)
	}
	if out.State != "" {
		return fmt.Sprintf("Nothing changed: the version installed before still runs under %q (%s).", id, stateWord(out.State))
	}
	return fmt.Sprintf("Nothing changed: nothing is installed under %q.", id)
}

func stateWord[T ~string](state T) string {
	if state == "" {
		return "state unknown"
	}
	return string(state)
}

func (s *Server) toolFlowControl(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		ID            string `json:"id"`
		Action        string `json:"action"`
		StopTimeoutMs *int64 `json:"stopTimeoutMs"`
	}
	if err := decodeRuntimeArgs(raw, &args, "id, action, stopTimeoutMs"); err != nil {
		return nil, err
	}
	if err := requiredID(args.ID); err != nil {
		return nil, err
	}
	action := FlowAction(args.Action)
	if !slices.Contains(flowActions, action) {
		return nil, errors.New("action must be start, stop, restart, pause or resume")
	}
	timeout, err := stopTimeoutOf(args.StopTimeoutMs)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	state, err := s.operator.Control(ctx, args.ID, action, timeout)
	if err != nil {
		return nil, operationError(err)
	}
	return controlAnswer{ID: args.ID, Action: args.Action, State: string(state)}, nil
}

func (s *Server) toolFlowUninstall(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		ID            string `json:"id"`
		StopTimeoutMs *int64 `json:"stopTimeoutMs"`
	}
	if err := decodeRuntimeArgs(raw, &args, "id, stopTimeoutMs"); err != nil {
		return nil, err
	}
	if err := requiredID(args.ID); err != nil {
		return nil, err
	}
	timeout, err := stopTimeoutOf(args.StopTimeoutMs)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	warnings, err := s.operator.Uninstall(ctx, args.ID, timeout)
	if err != nil {
		return nil, operationError(err)
	}
	return uninstallAnswer{ID: args.ID, Uninstalled: true, Warnings: warnings}, nil
}
