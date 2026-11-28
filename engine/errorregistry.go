package engine

import (
	"errors"
	"sync"
	"time"
	"unicode/utf8"

	stepdef "dif/steps/definition"
)

// Outcomes of an ErrorRecord.
const (
	OutcomeHandled = "handled" // an error handler's route took the failure; the message did not fail
	OutcomeFailed  = "failed"  // the message failed
)

// DefaultErrorRegistrySize is how many failures an ErrorRegistry keeps when
// it is made with size 0.
const DefaultErrorRegistrySize = 1000

// maxErrorText is the most characters of an error's text a record keeps.
const maxErrorText = 500

// ErrorRecord is a failure an ErrorRegistry recorded: an exchange that failed,
// or whose failure an error handler handled. It holds no body and no headers
// of the message, only its identity.
type ErrorRecord struct {
	Time          time.Time `json:"time"`
	Flow          string    `json:"flow"`
	Group         string    `json:"group,omitempty"`
	Step          string    `json:"step,omitempty"`     // the step that failed; "" when no step did
	Class         string    `json:"class"`              // the type of the error, such as *net.OpError
	Error         string    `json:"error"`              // the error's text, at most 500 characters
	Handler       string    `json:"handler,omitempty"`  // the id of the error handler that took it; "" if none
	Attempts      int       `json:"attempts,omitempty"` // how often the step was tried; 0 when unknown
	Outcome       string    `json:"outcome"`            // OutcomeHandled or OutcomeFailed
	MessageID     string    `json:"messageId,omitempty"`
	CorrelationID string    `json:"correlationId,omitempty"`
}

// ErrorRegistry is an Observer that records the failed and handled exchanges
// of the flows it observes, the last ones only: it keeps a fixed number of
// records and drops the oldest. It is safe for concurrent use, and allocates
// nothing until a message fails. Combine it with other observers with
// Observers.
type ErrorRegistry struct {
	mu      sync.Mutex
	size    int
	records []ErrorRecord // a ring once it holds size records
	next    int           // where the next record goes once the ring is full
}

// NewErrorRegistry returns a registry that keeps the last size failures;
// size 0 or less keeps DefaultErrorRegistrySize.
func NewErrorRegistry(size int) *ErrorRegistry {
	if size <= 0 {
		size = DefaultErrorRegistrySize
	}
	return &ErrorRegistry{size: size}
}

// Wants takes the events of failed and handled exchanges.
func (r *ErrorRegistry) Wants(t stepdef.EventType) bool {
	return t == stepdef.EventExchangeFailed || t == stepdef.EventExchangeHandled
}

// Observe records a failed or handled exchange.
func (r *ErrorRegistry) Observe(e Event) {
	if e.Err == nil || !r.Wants(e.Type) {
		return
	}
	cause := e.Err
	var se *StepError
	if errors.As(e.Err, &se) {
		cause = se.Err
	}
	outcome := OutcomeFailed
	if e.Type == stepdef.EventExchangeHandled {
		outcome = OutcomeHandled
	}
	r.add(ErrorRecord{
		Time: e.Time, Flow: e.FlowID, Group: e.Group, Step: e.Step,
		Class: errorClass(cause), Error: truncate(cause.Error(), maxErrorText),
		Handler: e.Handler, Attempts: e.Attempts, Outcome: outcome,
		MessageID: e.MessageID, CorrelationID: e.CorrelationID,
	})
}

func (r *ErrorRegistry) add(rec ErrorRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.records) < r.size {
		r.records = append(r.records, rec)
		return
	}
	r.records[r.next] = rec
	r.next = (r.next + 1) % r.size
}

// Errors returns the recorded failures, oldest first: those of flow (all
// flows when flow is ""), and of those the last last ones (all when last is 0
// or less).
func (r *ErrorRegistry) Errors(flow string, last int) []ErrorRecord {
	return r.filter(flow, "", last)
}

// ErrorsByGroup returns the recorded failures of flows belonging to group
// (all flows when group is ""), oldest first, limited to the last last records
// (all when last is 0 or less).
func (r *ErrorRegistry) ErrorsByGroup(group string, last int) []ErrorRecord {
	return r.filter("", group, last)
}

func (r *ErrorRegistry) filter(flow, group string, last int) []ErrorRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []ErrorRecord{}
	n := len(r.records)
	// Newest first, so that last can stop early; reversed at the end.
	for i := 0; i < n && (last <= 0 || len(out) < last); i++ {
		rec := r.records[(r.next+n-1-i)%n]
		if (flow == "" || rec.Flow == flow) && (group == "" || rec.Group == group) {
			out = append(out, rec)
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// truncate returns s cut to at most max characters, marked with … when cut.
func truncate(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	i, n := 0, 0
	for i = range s {
		if n == max-1 {
			break
		}
		n++
	}
	return s[:i] + "…"
}
