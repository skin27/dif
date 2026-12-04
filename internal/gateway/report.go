package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// The status words of a flow, as the Assimbly gateway names them; also the
// values of the filterByStatus parameter.
const (
	StatusStarted      = "started"
	StatusSuspended    = "suspended" // paused
	StatusStopped      = "stopped"
	StatusUnconfigured = "unconfigured" // nothing is installed under the id
)

// The status of a flow report.
const (
	ReportSuccess = "success"
	ReportFailed  = "failed"
)

// The status of a step of a flow report.
const (
	StepSuccess = "success"
	StepError   = "error"
)

// The events of a flow report. An install and a restart report a start, an
// uninstall a stop, as the Assimbly gateway does.
const (
	EventStart  = "start"
	EventStop   = "stop"
	EventPause  = "pause"
	EventResume = "resume"
)

// The messages of a flow report, as the Assimbly gateway words them.
const (
	MessageStarted      = "Started flow successfully"
	MessageStopped      = "Stopped flow successfully"
	MessagePaused       = "Paused flow successfully"
	MessageResumed      = "Resumed flow successfully"
	MessageNotInstalled = "Flow is not installed"
)

// MessageMax is the most bytes of a message of a flow report or a step.
const MessageMax = 2000

// FlowReport is the answer of the Assimbly gateway to a lifecycle call: an
// install, uninstall, start, stop, restart, pause or resume of a flow.
type FlowReport struct {
	Flow ReportFlow `json:"flow"`
}

// ReportFlow is the flow of a FlowReport. Installed and Steps are only of an
// install; Warnings is DIF's own.
type ReportFlow struct {
	ID        string       `json:"id"`
	Name      string       `json:"name"`
	Version   string       `json:"version,omitempty"`
	Event     string       `json:"event"`
	Time      string       `json:"time"`
	Message   string       `json:"message"`
	Status    string       `json:"status"`
	Installed *StepCounts  `json:"installed,omitempty"`
	Steps     []ReportStep `json:"steps,omitempty"`
	Warnings  []string     `json:"warnings,omitempty"`
}

// StepCounts counts the steps of an install.
type StepCounts struct {
	Total   int `json:"total"`
	Success int `json:"success"`
	Failed  int `json:"failed"`
}

// ReportStep is a step of an install: Status is StepSuccess or StepError,
// and Message says what failed.
type ReportStep struct {
	ID      string `json:"id"`
	URI     string `json:"uri,omitempty"`
	Type    string `json:"type,omitempty"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

// NewReport returns the report of an operation on the flow id that took
// took: a success with message when failure is "", else a failure that says
// failure (on one line, at most MessageMax bytes). Its name is the id, as
// that of the Assimbly gateway.
func NewReport(id, event, message, failure string, took time.Duration) FlowReport {
	status := ReportSuccess
	if failure != "" {
		status, message = ReportFailed, OneLine(failure)
	}
	return FlowReport{Flow: ReportFlow{ID: id, Name: id, Event: event, Time: fmt.Sprintf("%d milliseconds", took.Milliseconds()), Message: message, Status: status}}
}

// SetSteps makes r the report of an install of a flow of total steps, with
// the steps it reports on, and counts them: those that are not StepError
// succeeded. A failed install reports only the steps that failed, so total
// can be more than len(steps).
func (r *FlowReport) SetSteps(total int, steps []ReportStep) {
	c := &StepCounts{Total: max(total, len(steps))}
	for _, s := range steps {
		if s.Status == StepError {
			c.Failed++
		} else {
			c.Success++
		}
	}
	r.Flow.Installed, r.Flow.Steps = c, steps
}

// HTTPStatus is the status code of r: 200 for a success, else 400.
func (r FlowReport) HTTPStatus() int {
	if r.Flow.Status == ReportSuccess {
		return http.StatusOK
	}
	return http.StatusBadRequest
}

// WriteReport answers with r as JSON, whatever the request accepts, with
// status, or with r.HTTPStatus() when status is 0.
func WriteReport(w http.ResponseWriter, status int, r FlowReport) {
	if status == 0 {
		status = r.HTTPStatus()
	}
	WriteJSON(w, status, r)
}

// WriteJSON answers with v as JSON.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "cannot write the answer", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(data)
}

// OneLine returns s on one line, its line breaks spaces, cut to at most
// MessageMax bytes.
func OneLine(s string) string {
	s = strings.Join(strings.Fields(strings.ReplaceAll(s, "\r\n", "\n")), " ")
	if len(s) <= MessageMax {
		return s
	}
	cut := MessageMax - len("...")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// FlowInfo is the answer to an info call of a flow, and an element of the
// details of the list of flows.
type FlowInfo struct {
	Flow InfoFlow `json:"flow"`
}

// InfoFlow is the flow of a FlowInfo. A flow not installed has only ID,
// IsRunning and Status (StatusUnconfigured). Failure is DIF's own.
type InfoFlow struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	IsRunning   bool   `json:"isRunning"`
	Status      string `json:"status"`
	Version     string `json:"version,omitempty"`
	Environment string `json:"environment,omitempty"`
	Tenant      string `json:"tenant,omitempty"`
	Uptime      string `json:"uptime,omitempty"`
	Failure     string `json:"failure,omitempty"`
}

// ListedFlow is an element of the list of flows.
type ListedFlow struct {
	ID string `json:"id"`
}

// Uptime says how long a flow has run, such as 1m2s, as the Assimbly gateway
// does; "0" when it does not run.
func Uptime(d time.Duration) string {
	if d <= 0 {
		return "0"
	}
	return d.Round(time.Second).String()
}
