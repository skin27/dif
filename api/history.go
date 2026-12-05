package api

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"dif/engine"
	flowdef "dif/flows/definition"
	"dif/internal/analytics"
	"dif/internal/channels"
	"dif/internal/history"
	stepdef "dif/steps/definition"
)

// HistoryConfig is the history block of a ChannelConfig: it turns on the
// message history, a durable record of every state transition of every
// message, kept in the history directory under the channels directory.
type HistoryConfig = channels.HistoryConfig

// HistoryStatus is what the message history of a Runtime holds on disk.
type HistoryStatus = history.Stats

// HistoryReader reads a message history; see Runtime.History and OpenHistory.
// docs/message-history.md describes what it guarantees.
type HistoryReader = history.Reader

// History types, as HistoryReader returns and takes them.
type (
	HistoryTransition   = history.Transition
	HistoryFilter       = history.Filter
	HistoryState        = history.State
	HistoryPosition     = history.Position
	HistoryChange       = history.Change
	HistoryPatchOp      = history.PatchOp
	HistorySelect       = history.Select
	HistoryBlameEntry   = history.BlameEntry
	HistoryLineageGraph = history.LineageGraph
	HistoryLineageNode  = history.LineageNode
	HistoryLineageEdge  = history.LineageEdge

	AnalyticsFilter             = analytics.Filter
	AnalyticsReport             = analytics.Report
	AnalyticsFlowStats          = analytics.FlowStats
	AnalyticsStepStats          = analytics.StepStats
	AnalyticsHourBucket         = analytics.HourBucket
	AnalyticsFieldMutationStats = analytics.FieldMutationStats
	AnalyticsLatencyStats       = analytics.LatencyStats
	AnalyticsErrorCount         = analytics.ErrorCount
)

// ComputeAnalytics computes operational analytics on demand from a HistoryReader.
func ComputeAnalytics(ctx context.Context, r *HistoryReader, f AnalyticsFilter) (AnalyticsReport, error) {
	return analytics.Compute(ctx, r, f)
}

// Errors of a HistoryReader.
var (
	ErrHistoryNotFound = history.ErrNotFound
	ErrHistoryExpired  = history.ErrExpired
)

// openHistory opens the history the configuration of c asks for; nil when it
// asks for none.
func openHistory(c *channels.Runtime, logger *slog.Logger) (*history.Writer, bool, error) {
	cfg, dir, ok := c.History()
	if !ok {
		return nil, false, nil
	}
	w, err := history.Open(dir, history.Options{
		MaxBytes:          cfg.MaxBytes,
		Retention:         time.Duration(cfg.RetentionMS) * time.Millisecond,
		SnapshotEvery:     cfg.SnapshotEvery,
		MaxValueBytes:     cfg.MaxValueBytes,
		SyncEveryExchange: cfg.Sync == channels.HistorySyncExchange,
		IndexKeys:         cfg.IndexKeys,
		OnError: func(err error) {
			logger.Error("message history recording stopped, the flows go on without it", stepdef.ErrorAttr(err))
		},
	})
	return w, cfg.Record == channels.HistoryRecordMarked, err
}

// History returns a reader of the message history of the runtime; nil when
// the runtime keeps none. It sees every transition recorded before a call.
func (r *Runtime) History() *HistoryReader {
	if r.history == nil {
		return nil
	}
	return r.history.Reader()
}

// HistoryStatus returns what the message history holds and whether the
// runtime keeps one.
func (r *Runtime) HistoryStatus() (HistoryStatus, bool) {
	if r.history == nil {
		return HistoryStatus{}, false
	}
	return r.history.Stats(), true
}

// HistoryChanged returns a channel that is closed the next time transitions
// are written to the history: the signal to read on with History. Ask for a
// new one after each. It is nil, and so never ready, without a history.
func (r *Runtime) HistoryChanged() <-chan struct{} {
	if r.history == nil {
		return nil
	}
	return r.history.Changed()
}

// startAnalytics starts the background incremental analytics projector when
// message history is enabled on r.
func (r *Runtime) startAnalytics() {
	if r.history == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	proj := analytics.NewProjector(r.history.Reader())
	done := make(chan struct{})
	r.analytics = proj
	r.analyticsStop = cancel
	r.analyticsDone = done
	go func() {
		defer close(done)
		_ = proj.Advance(ctx)
		for {
			ch := r.history.Changed()
			select {
			case <-ctx.Done():
				return
			case <-ch:
				if ctx.Err() != nil {
					return
				}
				_ = proj.Advance(ctx)
			}
		}
	}()
}

// stopAnalytics stops and drains the background analytics projector.
func (r *Runtime) stopAnalytics() {
	if r.analyticsStop == nil {
		return
	}
	r.analyticsStop()
	<-r.analyticsDone
	r.analyticsStop = nil
}

// Analytics returns operational analytics projected from the runtime's message
// history. When f is zero, it uses the live incremental projector; otherwise it
// computes filtered aggregates over the indexed history.
func (r *Runtime) Analytics(ctx context.Context, f AnalyticsFilter) (AnalyticsReport, error) {
	if r.history == nil {
		return AnalyticsReport{}, ErrHistoryNotFound
	}
	if f.IsZero() && r.analytics != nil {
		if err := r.analytics.Advance(ctx); err != nil {
			return AnalyticsReport{}, err
		}
		return r.analytics.Snapshot(), nil
	}
	return analytics.Compute(ctx, r.history.Reader(), f)
}

// OpenHistory returns a reader of the message history under a channels
// directory (the directory of a ChannelConfig). It takes no lock: it reads
// beside the service that writes the history, and after that has stopped.
func OpenHistory(channelsDirectory string) (*HistoryReader, error) {
	return history.OpenReader(filepath.Join(channelsDirectory, channels.HistoryDirectory))
}

// recorderFor returns the recorder for the messages of f: that of the
// runtime's history, unless the flow or the configuration keeps it out.
func (r *Runtime) recorderFor(f *flowdef.Flow) engine.Recorder {
	if r == nil || r.history == nil {
		return nil
	}
	if f.History != nil && !*f.History || f.History == nil && r.historyMarked {
		return nil
	}
	return historyRecorder{w: r.history, steps: f.Resume}
}

// historyRecorder writes the transitions the engine reports to a history.
// With steps, for a flow that resumes, every step that completes is written
// to the file before the next one runs: a redelivery continues from what the
// file holds.
type historyRecorder struct {
	w     *history.Writer
	steps bool
}

func (h historyRecorder) Record(t engine.Transition) string {
	// The scheme of a step's URI, as events have it: the rest may hold secrets.
	scheme, _, _ := strings.Cut(t.URI, ":")
	e := history.Entry{
		Exec: t.Exec, Parent: t.Parent, Joins: t.Joins,
		Step: t.Step, Kind: t.Kind, Scheme: scheme, Link: t.Link, Status: t.Status,
		Time: t.Time, Duration: t.Duration,
		Error: t.Error, ErrorClass: t.ErrorClass, Handler: t.Handler, Attempts: t.Attempts, Detached: t.Detached, Note: t.Note,
		Before: t.Before, After: t.After, Full: t.Full,
		MessageID: t.MessageID, CorrelationID: t.CorrelationID, TraceID: t.TraceID,
	}
	if t.Flow != nil {
		e.Flow, e.Version = t.Flow.ID, t.Flow.Version
	}
	switch t.Status {
	case engine.StatusFailed, engine.StatusCompensated, engine.StatusCompensationFailed,
		engine.StatusExchangeCompleted, engine.StatusExchangeHandled, engine.StatusExchangeFailed,
		engine.StatusExchangeRolledBack, engine.StatusExchangeRollbackFailed:
		e.Commit = true // a failure, compensation outcome, and end of exchange are on disk when the message goes on
	case engine.StatusReceived, engine.StatusResumed, engine.StatusCompleted:
		e.Commit = h.steps && !t.Detached
	}
	return h.w.Append(e)
}
