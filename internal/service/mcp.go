package service

import (
	"context"
	"errors"

	"dif/api"
	"dif/engine"
	"dif/internal/mcp"
)

// mcpRuntime is what the runtime tools of the MCP endpoint read of the
// service: it implements mcp.FlowReader and mcp.ErrorReader over the state the
// monitor reads, beside the gateway and never through one of its routes. It
// takes Service.mu only as the monitor does, never across a search.
type mcpRuntime struct{ s *Service }

// Status reports the service as /status does, with its mode.
func (a mcpRuntime) Status(context.Context) mcp.RuntimeState {
	s := a.s
	ready, started, stopping, flows := s.snapshot()
	active, queued := s.work.Counts()
	st := mcp.RuntimeState{
		Ready: ready, Started: started, Stopping: stopping, Mode: s.mode(),
		Active: active, Queued: queued,
		Flows: flows, Channels: s.channelStatus(), History: s.historyStatus(),
	}
	if r := s.reloadStatus(); r != nil {
		st.Reload = &mcp.ReloadState{Generation: r.Generation, Time: r.Time, Result: r.Result, Error: r.Error}
	}
	for _, f := range s.installed().RestoreFailures() {
		st.RestoreFailures = append(st.RestoreFailures, mcp.RestoreFailure{ID: f.ID, Stage: f.Stage, Error: f.Error})
	}
	return st
}

// Flow reports the flow id of the program that runs, or the flow installed
// under id in gateway mode.
func (a mcpRuntime) Flow(_ context.Context, id string) (mcp.FlowState, bool) {
	s := a.s
	var runner *engine.Runner
	s.mu.RLock()
	for _, r := range s.runners {
		if r.ID() == id {
			runner = r
			break
		}
	}
	s.mu.RUnlock()
	if runner != nil {
		st := mcp.FlowState{Status: runner.Status()}
		if st.Status.Source == "failed" {
			if err := runner.SourceError(); err != nil {
				st.Failure = "source failed: " + err.Error()
			}
		}
		return st, true
	}
	if f, ok := s.installed().Get(id); ok {
		return mcp.FlowState{Status: f.FlowStatus, Failure: f.Failure, Info: f.Info}, true
	}
	return mcp.FlowState{}, false
}

// Errors returns the recorded failures, as /errors does.
func (a mcpRuntime) Errors(_ context.Context, flow, group string) []api.ErrorRecord {
	return a.s.recordedErrorsFiltered(flow, group, 0)
}

// mcpHistory implements mcp.HistorySearcher over the message history of the
// runtime, as /history searches it.
type mcpHistory struct{ s *Service }

func (h mcpHistory) History(ctx context.Context, f api.HistoryFilter, last int) ([]api.HistoryTransition, error) {
	h.s.mu.RLock()
	runtime := h.s.runtime
	h.s.mu.RUnlock()
	var reader *api.HistoryReader
	if runtime != nil {
		reader = runtime.History()
	}
	if reader == nil {
		return nil, errors.New("the service keeps no message history")
	}
	return reader.Last(ctx, f, last)
}

// mode is the run mode of the service, as the MCP tools name it.
func (s *Service) mode() string {
	switch {
	case s.options.GatewayAddress != "":
		return mcp.ModeGateway
	case s.options.Watch:
		return mcp.ModeWatch
	}
	return mcp.ModeFiles
}
