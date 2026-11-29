package definition

import (
	"context"
	"errors"
	"time"

	"dif/message"
)

// Statuses of a NodeRecord, and of what a subscription asks for.
const (
	NodeCompleted = "completed" // the message left the step
	NodeFailed    = "failed"    // the step failed
	NodeAny       = "any"       // either, when asking
)

// NodeRecord is a message as it left a step of a flow, or as it was when the
// step failed: what a subscription to that step delivers.
type NodeRecord struct {
	// State is the id of the state of the message in the message history; ""
	// when the flow is not recorded.
	State      string
	Flow, Step string
	// Status is NodeCompleted or NodeFailed.
	Status string
	// Link is the outbound link a router sent the message along; else -1.
	Link int
	// Time is when the message left the step, or failed there.
	Time time.Time
	// Message is the message; nil when a NodeLog can no longer put it
	// together, because the history that held it was dropped.
	Message message.Message
	// Incomplete are the keys of Message whose value the history did not
	// keep (too large, or of a type it cannot store): they are missing.
	Incomplete []string
	// Error and ErrorClass are the failure of a NodeFailed record.
	Error, ErrorClass string
}

// ErrCursorExpired is the error of NodeLog.Scan for a cursor that is older
// than what the log retains: continue at the oldest cursor of Bounds.
var ErrCursorExpired = errors.New("the position is older than the retained message history")

// NodeLog is the durable log of what left the steps of the flows of a
// runtime, in the order it happened: the message history, as a subscription
// reads it. A cursor is a position in the log, opaque text that can be saved;
// "" is the oldest record that is retained. A NodeLog is safe for concurrent
// use.
type NodeLog interface {
	// Bounds returns the cursor of the oldest retained record and the cursor
	// after the last one.
	Bounds() (oldest, end string, err error)
	// Scan calls fn with the records of step of flow that have status
	// (NodeCompleted, NodeFailed or NodeAny), in log order, starting at the
	// cursor from, until fn returns false, the log ends or ctx is done. next
	// is the cursor after the record fn got. Scan returns the cursor to
	// continue at: after the last record it examined, matching or not. It
	// returns ErrCursorExpired when from is older than what is retained.
	Scan(ctx context.Context, flow, step, status, from string, fn func(rec NodeRecord, next string) bool) (string, error)
	// Changed returns a channel that is closed the next time records are
	// written, and when the log is closed: ask again after each.
	Changed() <-chan struct{}
	// Recorded reports whether the messages of flow are written to the log;
	// known is false for a flow the runtime has not loaded.
	Recorded(flow string) (recorded, known bool)
}
