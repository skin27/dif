package gateway

import (
	"encoding/json"
	"net/http"
	"time"
)

// TimestampFormat is the format of Envelope.Timestamp.
const TimestampFormat = "2006-01-02 15:04:05.000"

// The details of an envelope.
const (
	DetailsSuccess = "successful"
	DetailsFailure = "failed. See the log for a complete stack trace"
)

// Envelope is the answer of the Assimbly gateway to a management call that a
// client asked for as JSON.
type Envelope struct {
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
	Status    int    `json:"status"`
	Details   string `json:"details"`
	Path      string `json:"path"`
	Message   string `json:"message"`
}

// NewEnvelope returns the envelope of an answer with status at now. path is
// the route template without the /api prefix, such as
// /integration/flow/{flowId}/status.
func NewEnvelope(status int, path, message string, now time.Time) Envelope {
	details := DetailsSuccess
	if status >= 400 {
		details = DetailsFailure
	}
	// The gateway's id is the id of its one connector, always 1.
	return Envelope{ID: "1", Timestamp: now.Format(TimestampFormat), Status: status, Details: details, Path: path, Message: message}
}

// Write answers with status and message: as an Envelope when accept, the
// Accept header of the request, is exactly application/json, else as the
// bare message in plain text.
func Write(w http.ResponseWriter, accept string, status int, path, message string) {
	if accept == "application/json" {
		data, err := json.Marshal(NewEnvelope(status, path, message, time.Now()))
		if err == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			w.Write(data)
			return
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	w.Write([]byte(message))
}
