// Package message defines the Message that flows through every step.
package message

import (
	"crypto/rand"
	"encoding/hex"
	"maps"
	"strings"
	"time"
)

// Message is the unit of data passed between steps: one mutable map holding
// the body (key Body), user-defined headers and metadata headers (keys
// prefixed with MetadataPrefix). Keys are case-sensitive.
//
// Header values are strings, booleans, ints, []byte, decoded JSON (maps and
// slices) or XML (as a string). Metadata is internal to DIF; HTTP explicitly
// maps TraceID to DIF-Trace-Id without exposing other metadata.
//
// A Message is a plain map. Durable channels use a type-preserving encoding
// for supported values and reject unsupported values before admission.
type Message map[string]any

// Fixed keys.
const (
	Body = "body"

	// ContentType is the media type of the body, such as application/json.
	// It is a user header: steps that produce a known format set it, https
	// sends it outside and setheader can change it.
	ContentType = "Content-Type"

	// Identity headers travel with the logical message, including on retries.
	MessageID     = "Message-Id"
	CorrelationID = "Correlation-Id"
	CausationID   = "Causation-Id"

	// Request headers identify a single asynchronous exchange within a conversation.
	ReplyTo       = "Reply-To"
	RequestID     = "Request-Id"
	ReplyDeadline = "Reply-Deadline" // RFC 3339 nano, absolute response deadline
	ReplyStatus   = "Reply-Status"   // success, error, or timeout
	ReplyReason   = "Reply-Reason"   // classification of an unmatched response

	// Headers the engine sets on a message it sends along the error route.
	ErrorMessage     = "error.message"     // what went wrong
	ErrorStep        = "error.step"        // id of the step that failed
	ErrorClass       = "error.class"       // the type of the error
	ErrorStackTrace  = "error.stacktrace"  // the error with everything it wraps, one cause after the other
	ErrorBody        = "error.body"        // structured fault payload from a contracted service reply
	ErrorContentType = "error.contentType" // media type of error.body when present

	// Headers the engine sets on a message it sends along a compensation route.
	RollbackStep        = "rollback.step"        // id of the step being compensated
	RollbackFailedStep  = "rollback.failedStep"  // id of the step that failed (or "" for manual rollback)
	RollbackError       = "rollback.error"       // error text of the failure or reason for rollback
	RollbackTargetState = "rollback.targetState" // history state id of the compensated step's output
	RollbackMode        = "rollback.mode"        // "auto" or "manual"

	MetadataPrefix = "metadata."
	TraceID        = MetadataPrefix + "traceid"
	Timestamp      = MetadataPrefix + "timestamp"   // RFC 3339 string
	WireHeaders    = MetadataPrefix + "wireheaders" // internal ingress marker for wire-text header parsing

	// Inbound records the headers a wire source (an HTTPS request, a STOMP
	// SEND) brought in, as a map[string]any from header name to its value as
	// it arrived, query parameters that became headers included. It travels
	// with the message, also through channels to other flows, until another
	// wire source receives it. A step that sends headers to a wire in a flow
	// with scoped headers does not send a header whose value still equals its
	// inbound value (see RecordInbound).
	Inbound = MetadataPrefix + "inbound"

	// Trail lists the steps the message entered, as space-separated "kind:id"
	// entries, across flows: entering a flow adds "flow:id". It is a string, so
	// copies of a message never share a trail they append to.
	Trail        = MetadataPrefix + "trail"
	Step         = MetadataPrefix + "step"          // id of the step the message is in, or was last in
	StepDuration = MetadataPrefix + "step.duration" // duration in milliseconds (int64) of the measured step
	StepTarget   = MetadataPrefix + "step.target"   // id of the step an after or onError interceptor advises

	// OriginalBody is the body as the message entered its current flow.
	OriginalBody = MetadataPrefix + "originalbody"

	// Vars holds flow-scoped variables as a map[string]any. Variables stay
	// inside the current flow: they are cleared on flow entry, never exported
	// as wire headers or persisted on durable channels, and cloned by Copy and
	// Child so parallel router branches never share a map.
	Vars = MetadataPrefix + "vars"

	// State is the id of the state of the message in the message history: of
	// the last transition recorded for it. It is set only when history is on,
	// is opaque outside internal/history, travels with the message through
	// Copy, Child and durable channels, and is the parent of the next
	// transition. See docs/message-history.md.
	State = MetadataPrefix + "state"

	// Redelivery is set by a source that delivers a message again after an
	// earlier delivery of it failed or was interrupted, as a durable queue
	// does: the number of this delivery, 2 or more (an int). It belongs to
	// the delivery, not to the message: the engine reads it when the message
	// enters the flow and removes it. It is never stored.
	Redelivery = MetadataPrefix + "redelivery"

	// ExchangePattern is InOnly once the exchange of the message in its
	// current flow is one-way: its sender, if it waits for a reply, gets one
	// at once and the flow goes on without it. InOut, request-reply, is the
	// default.
	ExchangePattern = MetadataPrefix + "exchangepattern"
)

// Exchange patterns.
const (
	InOnly = "InOnly" // one-way, fire and forget
	InOut  = "InOut"  // request-reply
)

// New returns a Message with fresh message and trace IDs, the current time and body.
func New(body any) Message {
	m := Message{
		Timestamp: time.Now().Format(time.RFC3339Nano),
		Body:      body,
	}
	m.EnsureIdentity()
	return m
}

// EnsureIdentity initializes missing, empty or non-string message, correlation
// and trace IDs on a non-nil message. Supplied non-empty strings are preserved.
// A root's correlation ID defaults to its message ID; causation is optional.
func (m Message) EnsureIdentity() {
	for _, key := range []string{MessageID, TraceID} {
		if id, _ := m[key].(string); id == "" {
			m[key] = newTraceID()
		}
	}
	if id, _ := m[CorrelationID].(string); id == "" {
		m[CorrelationID] = m[MessageID]
	}
}

// Child copies m into a new logical message, retaining correlation and trace,
// and recording m as its cause. It initializes m's identity if needed. Like
// Copy, it shares payload values: processors must replace rather than mutate them.
func (m Message) Child(body any) Message {
	m.EnsureIdentity()
	c := m.Copy()
	c[MessageID] = newTraceID()
	c[CausationID] = m[MessageID]
	c[Timestamp] = time.Now().Format(time.RFC3339Nano)
	c[Body] = body
	return c
}

// Copy returns a copy of m to send down another path, such as a router's
// branch. Values are shared, which is safe as steps replace values rather than
// change them, except Vars whose inner map is cloned so concurrent branches
// never race on flow variables. All IDs are preserved; use Child to create a
// new logical message.
func (m Message) Copy() Message {
	c := maps.Clone(m)
	if vars, ok := c[Vars].(map[string]any); ok && vars != nil {
		c[Vars] = maps.Clone(vars)
	}
	return c
}

// SetVar stores val under flow-scoped variable name. Variable lookup is
// case-insensitive, so setting a name replaces any existing entry whose name
// differs only in case.
func (m Message) SetVar(name string, val any) {
	if m == nil || name == "" {
		return
	}
	vars, ok := m[Vars].(map[string]any)
	if !ok || vars == nil {
		vars = map[string]any{}
		m[Vars] = vars
	}
	if _, exact := vars[name]; !exact {
		for k := range vars {
			if strings.EqualFold(k, name) {
				delete(vars, k)
				break
			}
		}
	}
	vars[name] = val
}

// Var returns the value of flow-scoped variable name and whether it is set.
// Lookup is case-insensitive: an exact match wins, else the lexicographically
// smallest case-folded match.
func (m Message) Var(name string) (any, bool) {
	vars, _ := m[Vars].(map[string]any)
	if len(vars) == 0 {
		return nil, false
	}
	if v, ok := vars[name]; ok {
		return v, true
	}
	best, found := "", false
	for k := range vars {
		if strings.EqualFold(k, name) && (!found || k < best) {
			best, found = k, true
		}
	}
	if found {
		return vars[best], true
	}
	return nil, false
}

// DeleteVar removes flow-scoped variable name (matching case-insensitively).
func (m Message) DeleteVar(name string) {
	vars, _ := m[Vars].(map[string]any)
	if len(vars) == 0 {
		return
	}
	delete(vars, name)
	for k := range vars {
		if strings.EqualFold(k, name) {
			delete(vars, k)
		}
	}
	if len(vars) == 0 {
		delete(m, Vars)
	}
}

// ClearVars removes all flow-scoped variables from m.
func (m Message) ClearVars() {
	delete(m, Vars)
}

// VarsCopy returns a shallow clone of m's flow-scoped variables, or an empty
// map if none are set.
func (m Message) VarsCopy() map[string]any {
	vars, _ := m[Vars].(map[string]any)
	if len(vars) == 0 {
		return map[string]any{}
	}
	return maps.Clone(vars)
}

// RecordInbound records the user headers m has now, the body and metadata
// excepted, as the headers that came in over the wire (see Inbound). A wire
// source calls it once it has copied the headers of a request into m; the
// record replaces one from an earlier entry.
func (m Message) RecordInbound() {
	in := make(map[string]any, len(m))
	for k, v := range m {
		if k != Body && !IsMetadata(k) {
			in[k] = v
		}
	}
	m[Inbound] = in
}

// InboundValue returns the value header name had as it came in over the wire,
// and whether it came in at all (see Inbound).
func (m Message) InboundValue(name string) (any, bool) {
	in, _ := m[Inbound].(map[string]any)
	v, ok := in[name]
	return v, ok
}

// IsMetadata reports whether key is a metadata header.
func IsMetadata(key string) bool { return strings.HasPrefix(key, MetadataPrefix) }

func newTraceID() string {
	var b [16]byte
	rand.Read(b[:]) // never returns an error (Go 1.24+); a zero id is harmless anyway
	return hex.EncodeToString(b[:])
}
