package mcp

import (
	"context"

	"dif/api"
	"dif/engine"
)

// What the runtime tools read of a running service. The service implements
// these interfaces over its own state, beside its REST gateway and never
// through it; each is optional in Config, and without one its tools are not
// registered. What they return is the core's state as it is: the tools shape
// and bound it into their answers (see tools_runtime.go), so that what may
// leave the process is decided here.

// FlowReader reads the state of the service and of its flows.
type FlowReader interface {
	// Status returns the state of the service and of every flow it runs.
	Status(ctx context.Context) RuntimeState
	// Flow returns the state of the flow id; ok is false when the service
	// runs no flow of that id.
	Flow(ctx context.Context, id string) (state FlowState, ok bool)
}

// ErrorReader reads the failures the runtime recorded.
type ErrorReader interface {
	// Errors returns the recorded failures of flow and of group ("" for any),
	// oldest first: all the runtime keeps, which is bounded. They hold no
	// message body or header; their error texts may quote the failing system.
	Errors(ctx context.Context, flow, group string) []api.ErrorRecord
}

// HistorySearcher searches the message history of the service.
type HistorySearcher interface {
	// History returns the last transitions that match f, at most last, oldest
	// first, within ctx. f never asks for what a transition changed.
	History(ctx context.Context, f api.HistoryFilter, last int) ([]api.HistoryTransition, error)
}

// The run modes of a service, as RuntimeState.Mode names them.
const (
	ModeFiles   = "files"   // a fixed program of files and URLs
	ModeWatch   = "watch"   // a program reloaded when its files change
	ModeGateway = "gateway" // flows installed one at a time
)

// RuntimeState is the state of a running service, as FlowReader.Status
// reports it.
type RuntimeState struct {
	Ready    bool // started, and every flow of its program runs
	Started  bool // startup completed
	Stopping bool // the service drains
	Mode     string

	Active, Queued int64 // work in flight and waiting on local channels

	Flows    []engine.FlowStatus
	Channels api.ChannelStatus
	History  *api.HistoryStatus // nil: the service keeps no message history

	Reload          *ReloadState     // watch mode only: the last reload
	RestoreFailures []RestoreFailure // gateway mode only
}

// ReloadState is the last reload of a watching service.
type ReloadState struct {
	Generation int    // the generation that runs; 1 is the one it started with
	Time       string // RFC 3339
	Result     string // ok, rejected or rolled-back
	Error      string // why a candidate was rejected; never a value of a document
}

// RestoreFailure is a stored flow of a gateway that did not come back at
// startup.
type RestoreFailure struct {
	ID, Stage, Error string
}

// FlowState is the state of one flow, as FlowReader.Flow reports it.
type FlowState struct {
	Status  engine.FlowStatus
	Failure string        // why its source, or its start, failed; "" otherwise
	Info    *api.FlowInfo // a flow installed through the gateway: as installed; nil otherwise
}

// The answers of the runtime tools: stable JSON objects sized for a model's
// context window. Field names are lowerCamelCase, durations milliseconds and
// times RFC 3339, omitted when zero; a list that is cut says so. They hold no
// DIL, option value, URI, message body or header.

// statusAnswer is the answer of dif_runtime_status.
type statusAnswer struct {
	Ready           bool                   `json:"ready"`
	Started         bool                   `json:"started"`
	Stopping        bool                   `json:"stopping"`
	Mode            string                 `json:"mode"`
	Active          int64                  `json:"active"`
	Queued          int64                  `json:"queued"`
	Flows           []flowSummary          `json:"flows"`
	FlowsTotal      int                    `json:"flowsTotal"`
	FlowsTruncated  bool                   `json:"flowsTruncated,omitempty"`
	Channels        channelSummary         `json:"channels"`
	History         historySummary         `json:"history"`
	Reload          *reloadAnswer          `json:"reload,omitempty"`
	RestoreFailures []restoreFailureAnswer `json:"restoreFailures,omitempty"`
}

// flowSummary is one flow of dif_runtime_status.
type flowSummary struct {
	ID        string `json:"id"`
	Group     string `json:"group,omitempty"`
	State     string `json:"state"`            // started, paused or stopped
	Source    string `json:"source,omitempty"` // starting, ready, running, completed, failed or cancelled
	Completed int64  `json:"completed"`
	Failed    int64  `json:"failed"`
	InFlight  int64  `json:"inFlight"`
}

// channelSummary is the local channels of dif_runtime_status.
type channelSummary struct {
	Queues          []queueSummary `json:"queues"`
	Topics          []topicSummary `json:"topics"`
	Stores          []storeSummary `json:"stores"`
	Truncated       bool           `json:"truncated,omitempty"` // a list was cut at maxListed
	JournalBytes    int64          `json:"journalBytes"`
	StorageFailures uint64         `json:"storageFailures"`
	Failed          bool           `json:"failed"`
}

type queueSummary struct {
	Name         string `json:"name"`
	Durable      bool   `json:"durable"`
	Waiting      int    `json:"waiting"`
	InFlight     int    `json:"inFlight"`
	Parked       int    `json:"parked"`
	Blocked      int    `json:"blocked"`
	Redeliveries uint64 `json:"redeliveries"`
}

type topicSummary struct {
	Name          string `json:"name"`
	Subscriptions int    `json:"subscriptions"`
	Waiting       int    `json:"waiting"`
	Blocked       int    `json:"blocked"`
}

type storeSummary struct {
	Name    string `json:"name"`
	Durable bool   `json:"durable"`
	Keys    int    `json:"keys"`
}

// historySummary says whether the service keeps a message history and, when
// it does, what the history holds.
type historySummary struct {
	Kept     bool   `json:"kept"`
	Segments int    `json:"segments,omitempty"`
	Bytes    int64  `json:"bytes,omitempty"`
	Records  int64  `json:"records,omitempty"`
	Dropped  int64  `json:"dropped,omitempty"`
	Failed   bool   `json:"failed,omitempty"`
	Oldest   string `json:"oldest,omitempty"`
}

type reloadAnswer struct {
	Generation int    `json:"generation"`
	Time       string `json:"time,omitempty"`
	Result     string `json:"result"`
	Error      string `json:"error,omitempty"`
}

type restoreFailureAnswer struct {
	ID    string `json:"id"`
	Stage string `json:"stage"`
	Error string `json:"error"`
}

// flowAnswer is the answer of dif_flow_get.
type flowAnswer struct {
	ID             string        `json:"id"`
	Name           string        `json:"name,omitempty"`
	Integration    string        `json:"integration,omitempty"`
	Group          string        `json:"group,omitempty"`
	State          string        `json:"state"`
	Source         string        `json:"source,omitempty"`
	Since          string        `json:"since,omitempty"`
	Completed      int64         `json:"completed"`
	Failed         int64         `json:"failed"`
	InFlight       int64         `json:"inFlight"`
	ProcessingMs   int64         `json:"processingMs"`
	MaxDurationMs  int64         `json:"maxDurationMs"`
	LastDurationMs int64         `json:"lastDurationMs"`
	LastCompleted  string        `json:"lastCompleted,omitempty"`
	LastFailed     string        `json:"lastFailed,omitempty"`
	Failure        string        `json:"failure,omitempty"`
	Steps          []stepAnswer  `json:"steps,omitempty"`
	RecentErrors   []errorAnswer `json:"recentErrors,omitempty"`
}

// stepAnswer is a step of an installed flow: never its options.
type stepAnswer struct {
	ID    string   `json:"id"`
	Kind  string   `json:"kind"`
	Step  string   `json:"step"`            // the step type, such as rest or setbody
	Links []string `json:"links,omitempty"` // the ids of the steps it links to
}

// errorsAnswer is the answer of dif_errors.
type errorsAnswer struct {
	Errors    []errorAnswer `json:"errors"`
	Total     int           `json:"total"`
	Truncated bool          `json:"truncated,omitempty"`
}

type errorAnswer struct {
	Time          string `json:"time,omitempty"`
	Flow          string `json:"flow"`
	Group         string `json:"group,omitempty"`
	Step          string `json:"step,omitempty"`
	Class         string `json:"class"`
	Error         string `json:"error"`
	Handler       string `json:"handler,omitempty"`
	Attempts      int    `json:"attempts,omitempty"`
	Outcome       string `json:"outcome"`
	MessageID     string `json:"messageId,omitempty"`
	CorrelationID string `json:"correlationId,omitempty"`
}

// historyAnswer is the answer of dif_history. A search of the history cannot
// count every match cheaply, so a cut list says only that more matched.
type historyAnswer struct {
	Transitions []transitionAnswer `json:"transitions"`
	Truncated   bool               `json:"truncated,omitempty"`
}

type transitionAnswer struct {
	Time          string `json:"time,omitempty"`
	Flow          string `json:"flow,omitempty"`
	Version       string `json:"version,omitempty"`
	Step          string `json:"step,omitempty"`
	Kind          string `json:"kind,omitempty"`
	Scheme        string `json:"scheme,omitempty"` // of the step's URI, never the URI
	Status        string `json:"status"`
	DurationMs    int64  `json:"durationMs"`
	ID            string `json:"id"`
	Parent        string `json:"parent,omitempty"`
	Exec          string `json:"exec"`
	MessageID     string `json:"messageId,omitempty"`
	CorrelationID string `json:"correlationId,omitempty"`
	TraceID       string `json:"traceId,omitempty"`
	Error         string `json:"error,omitempty"`
	ErrorClass    string `json:"errorClass,omitempty"`
	Handler       string `json:"handler,omitempty"`
	Attempts      int    `json:"attempts,omitempty"`
	Note          string `json:"note,omitempty"`
}
