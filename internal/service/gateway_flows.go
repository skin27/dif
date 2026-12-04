package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"dif/api"
	"dif/engine"
	"dif/internal/dilformat"
	"dif/internal/gateway"
)

const (
	// gatewayDefaultTimeout is how long a flow gets to stop gracefully when
	// a call carries no timeout header.
	gatewayDefaultTimeout = 3000 * time.Millisecond
	// gatewayMaxTimeout bounds the timeout header.
	gatewayMaxTimeout = 24 * time.Hour
)

// errBadTimeout is the failure of a call whose timeout header is not a whole
// number of milliseconds.
var errBadTimeout = errors.New("the timeout header must be a whole number of milliseconds")

// gatewayFlowRoutes registers the lifecycle calls of a flow and the lists of
// the installed flows, as the Assimbly gateway has them.
func (s *Service) gatewayFlowRoutes(mux *http.ServeMux) {
	const flow = "/api/integration/flow/{flowId}/"
	mux.HandleFunc("POST "+flow+"install", s.serveInstall)
	mux.HandleFunc("DELETE "+flow+"uninstall", s.serveLifecycle("uninstall", gateway.EventStop, gateway.MessageStopped, true,
		func(f *flows, id string, timeout time.Duration) error { return f.Uninstall(id, timeout) }))
	mux.HandleFunc("GET "+flow+"start", s.serveLifecycle("start", gateway.EventStart, gateway.MessageStarted, false,
		func(f *flows, id string, _ time.Duration) error { return f.Start(id) }))
	mux.HandleFunc("GET "+flow+"stop", s.serveLifecycle("stop", gateway.EventStop, gateway.MessageStopped, true,
		func(f *flows, id string, timeout time.Duration) error { return f.Stop(id, timeout) }))
	// A restart reports a start, as that of the Assimbly gateway does.
	mux.HandleFunc("GET "+flow+"restart", s.serveLifecycle("restart", gateway.EventStart, gateway.MessageStarted, true,
		func(f *flows, id string, timeout time.Duration) error {
			if err := f.Stop(id, timeout); err != nil {
				return err
			}
			return f.Start(id)
		}))
	mux.HandleFunc("GET "+flow+"pause", s.serveLifecycle("pause", gateway.EventPause, gateway.MessagePaused, false,
		func(f *flows, id string, _ time.Duration) error { return f.Pause(id) }))
	mux.HandleFunc("GET "+flow+"resume", s.serveLifecycle("resume", gateway.EventResume, gateway.MessageResumed, false,
		func(f *flows, id string, _ time.Duration) error { return f.Resume(id) }))
	mux.HandleFunc("GET "+flow+"info", func(w http.ResponseWriter, r *http.Request) {
		gateway.WriteJSON(w, http.StatusOK, flowInfo(s.installed(), r.PathValue("flowId")))
	})
	mux.HandleFunc("GET "+flow+"status", func(w http.ResponseWriter, r *http.Request) {
		word := gateway.StatusUnconfigured
		if st, ok := s.installed().Get(r.PathValue("flowId")); ok {
			word = statusWord(st.State)
		}
		gateway.Write(w, r.Header.Get("Accept"), http.StatusOK, "/integration/flow/{flowId}/status", word)
	})
	mux.HandleFunc("GET "+flow+"isstarted", func(w http.ResponseWriter, r *http.Request) {
		st, ok := s.installed().Get(r.PathValue("flowId"))
		started := strconv.FormatBool(ok && st.State == engine.Started)
		gateway.Write(w, r.Header.Get("Accept"), http.StatusOK, "/integration/flow/{flowId}/isstarted", started)
	})
	mux.HandleFunc("GET /api/integration/list/flows", s.serveFlowList(false))
	mux.HandleFunc("GET /api/integration/list/flows/details", s.serveFlowList(true))
}

// statusWord is the status word of a flow in state, as the Assimbly gateway
// says it; a flow not installed is gateway.StatusUnconfigured.
func statusWord(state engine.State) string {
	switch state {
	case engine.Started:
		return gateway.StatusStarted
	case engine.Paused:
		return gateway.StatusSuspended
	case engine.Stopped:
		return gateway.StatusStopped
	}
	return string(state)
}

// gatewayTimeout returns the timeout header of r: how long a flow gets to
// stop gracefully. ok is false when it is not a whole number of milliseconds.
func gatewayTimeout(r *http.Request) (timeout time.Duration, ok bool) {
	v := strings.TrimSpace(r.Header.Get("timeout"))
	if v == "" {
		return gatewayDefaultTimeout, true
	}
	ms, err := strconv.ParseInt(v, 10, 64)
	if err != nil || ms < 0 {
		return 0, false
	}
	return time.Duration(min(ms, gatewayMaxTimeout.Milliseconds())) * time.Millisecond, true
}

// failure is the message of a report of an operation that ended with err;
// "" for a success.
func failure(err error) string {
	switch {
	case err == nil:
		return ""
	case err == ErrNotInstalled:
		return gateway.MessageNotInstalled
	}
	return err.Error()
}

// reportStatus is the status code of the report of an operation that ended
// with err; 0 leaves it to the report.
func reportStatus(err error) int {
	if errors.Is(err, ErrStopping) {
		return http.StatusServiceUnavailable
	}
	return 0
}

// logFlowCall logs a lifecycle call of a flow: never its body, a step uri or
// an option.
func (s *Service) logFlowCall(r *http.Request, action, id string, rep gateway.FlowReport, began time.Time) {
	user, _ := gatewayUser(r)
	s.logger.Info("gateway flow call", "action", action, "flow_id", logName(id), "user", logName(user.Name),
		"outcome", rep.Flow.Status, "duration_ms", time.Since(began).Milliseconds())
}

// serveLifecycle answers a lifecycle call of an installed flow with the
// report of op: event and message are those of a success. With timeout the
// call takes the timeout header.
func (s *Service) serveLifecycle(action, event, message string, timeout bool, op func(f *flows, id string, timeout time.Duration) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		began := time.Now()
		id := r.PathValue("flowId")
		wait, ok := gatewayDefaultTimeout, true
		if timeout {
			wait, ok = gatewayTimeout(r)
		}
		var err error
		if f := s.installed(); !ok {
			err = errBadTimeout
		} else if f == nil {
			err = ErrStopping
		} else {
			err = op(f, id, wait)
		}
		rep := gateway.NewReport(id, event, message, failure(err), time.Since(began))
		s.logFlowCall(r, action, id, rep, began)
		gateway.WriteReport(w, reportStatus(err), rep)
	}
}

// serveInstall answers POST .../{flowId}/install: the body is a DIL document
// with the one flow to install under the id, in any format DIL has.
func (s *Service) serveInstall(w http.ResponseWriter, r *http.Request) {
	began := time.Now()
	id := r.PathValue("flowId")
	answer := func(status int, rep gateway.FlowReport) {
		s.logFlowCall(r, "install", id, rep, began)
		gateway.WriteReport(w, status, rep)
	}
	refuse := func(status int, problem string) {
		rep := gateway.NewReport(id, gateway.EventStart, gateway.MessageStarted, problem, time.Since(began))
		rep.SetSteps(0, nil)
		answer(status, rep)
	}
	timeout, ok := gatewayTimeout(r)
	if !ok {
		refuse(http.StatusBadRequest, errBadTimeout.Error())
		return
	}
	body, status := readGatewayBody(r)
	switch status {
	case http.StatusRequestEntityTooLarge:
		refuse(status, fmt.Sprintf("the body is larger than %d bytes", s.options.MaxBytes))
		return
	case http.StatusBadRequest:
		refuse(status, "the body did not read")
		return
	}
	if len(bytes.TrimSpace(body)) == 0 {
		refuse(http.StatusBadRequest, "the body must be a DIL document with one flow")
		return
	}
	f := s.installed()
	if f == nil {
		refuse(http.StatusServiceUnavailable, ErrStopping.Error())
		return
	}
	rep := f.Install(id, body, timeout)
	answer(reportStatus(rep.Err), installReport(id, body, rep, time.Since(began)))
}

// installReport is the report of an install of the flow id from dil. A
// successful one lists every step of the flow; a failed one only the steps
// known to have failed, as nothing is installed.
func installReport(id string, dil []byte, rep *InstallReport, took time.Duration) gateway.FlowReport {
	doc := readFlowDocument(id, dil)
	out := gateway.NewReport(id, gateway.EventStart, gateway.MessageStarted, failure(rep.Err), took)
	out.Flow.Version = doc.version
	out.Flow.Warnings = rep.Warnings
	kinds := map[string]string{}
	if rep.Flow != nil {
		for _, n := range rep.Flow.Steps {
			if !n.Interceptor {
				kinds[n.ID] = n.Kind
			}
		}
	}
	reported := func(id, status, message string) gateway.ReportStep {
		st := gateway.ReportStep{ID: id, Type: kinds[id], Status: status, Message: message}
		if s, ok := doc.step(id); ok {
			st.URI = s.uri
			if st.Type == "" {
				st.Type = s.typ
			}
		}
		return st
	}
	if rep.Err == nil {
		var steps []gateway.ReportStep
		if len(doc.steps) > 0 {
			for _, s := range doc.steps {
				steps = append(steps, reported(s.id, gateway.StepSuccess, ""))
			}
		} else if rep.Flow != nil {
			for _, n := range rep.Flow.Steps {
				if !n.Interceptor {
					steps = append(steps, reported(n.ID, gateway.StepSuccess, ""))
				}
			}
		}
		out.SetSteps(len(steps), steps)
		return out
	}
	total := len(doc.steps)
	if total == 0 {
		total = len(kinds)
	}
	var steps []gateway.ReportStep
	for _, f := range failedSteps(rep, doc, kinds) {
		steps = append(steps, reported(f.id, gateway.StepError, gateway.OneLine(strings.Join(f.messages, "; "))))
	}
	out.SetSteps(total, steps)
	return out
}

// failedStep is a step an install failed at, and why.
type failedStep struct {
	id       string
	messages []string
}

// failedSteps returns the steps a failed install is known to have failed at,
// in the order they are first named: those of its diagnostics, the step a
// start failed at, or else the step its error text begins with ("step <id>:",
// as the builder writes it) when that is a step of the flow.
func failedSteps(rep *InstallReport, doc flowDocument, kinds map[string]string) []*failedStep {
	var list []*failedStep
	byID := map[string]*failedStep{}
	add := func(id, message string) {
		f := byID[id]
		if f == nil {
			f = &failedStep{id: id}
			byID[id] = f
			list = append(list, f)
		}
		f.messages = append(f.messages, message)
	}
	for _, d := range rep.Diagnostics {
		if d.Step != "" && d.Severity == api.SeverityError {
			message := d.Message
			if d.Hint != "" {
				message += " (" + d.Hint + ")"
			}
			add(d.Step, message)
		}
	}
	if rep.Step != "" {
		add(rep.Step, rep.Err.Error())
	}
	if len(list) == 0 {
		text := rep.Err.Error()
		at, found := -1, ""
		// The builder's error comes wrapped, such as "static validation
		// failed: step x: ...": the step is at the start or after ": ".
		known := func(id string) {
			i := strings.Index(text, "step "+id+":")
			if (i == 0 || i >= 2 && text[i-2:i] == ": ") && (at < 0 || i < at) {
				at, found = i, id
			}
		}
		for _, s := range doc.steps {
			known(s.id)
		}
		for id := range kinds {
			known(id)
		}
		if found != "" {
			add(found, text)
		}
	}
	return list
}

// flowInfo is what the info call says about the flow id: its state when it
// is installed in f, else that it is not.
func flowInfo(f *flows, id string) gateway.FlowInfo {
	st, ok := f.Get(id)
	if !ok {
		return gateway.FlowInfo{Flow: gateway.InfoFlow{ID: id, Status: gateway.StatusUnconfigured}}
	}
	return infoOf(id, st, f.document(id))
}

// infoOf is what the info call says about the flow id, installed from dil,
// in state st.
func infoOf(id string, st FlowState, dil []byte) gateway.FlowInfo {
	doc := readFlowDocument(id, dil)
	info := gateway.InfoFlow{ID: id, IsRunning: st.State == engine.Started, Status: statusWord(st.State),
		Version: doc.version, Environment: doc.environment, Tenant: doc.tenant, Uptime: gateway.Uptime(0)}
	if st.Info != nil {
		info.Name = st.Info.Name
	}
	if st.State != engine.Stopped && !st.Since.IsZero() {
		info.Uptime = gateway.Uptime(time.Since(st.Since))
	}
	if st.Failure != "" {
		info.Failure = gateway.OneLine(st.Failure)
	}
	return gateway.FlowInfo{Flow: info}
}

// serveFlowList answers the list of the installed flows, sorted by id, or
// their details: only those of the status word filterByStatus, if given.
func (s *Service) serveFlowList(details bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		filter := strings.TrimSpace(r.URL.Query().Get("filterByStatus"))
		f := s.installed()
		ids, infos := []gateway.ListedFlow{}, []gateway.FlowInfo{}
		for _, st := range f.List() {
			if filter != "" && !strings.EqualFold(filter, statusWord(st.State)) {
				continue
			}
			if details {
				infos = append(infos, infoOf(st.ID, st, f.document(st.ID)))
			} else {
				ids = append(ids, gateway.ListedFlow{ID: st.ID})
			}
		}
		if details {
			gateway.WriteJSON(w, http.StatusOK, infos)
			return
		}
		gateway.WriteJSON(w, http.StatusOK, ids)
	}
}

// flowDocument is what a report and the info call take from the DIL
// document of a flow as it was written: its steps with their uris, and the
// options DIF does not keep.
type flowDocument struct {
	version, tenant, environment string
	steps                        []documentStep // in document order
}

type documentStep struct{ id, typ, uri string }

// step returns the step id of d.
func (d flowDocument) step(id string) (documentStep, bool) {
	for _, s := range d.steps {
		if s.id == id {
			return s, true
		}
	}
	return documentStep{}, false
}

// readFlowDocument reads the flow id of the DIL document dil, in any format
// DIL has. It is empty when dil does not convert or has not exactly one flow
// of that id.
func readFlowDocument(id string, dil []byte) flowDocument {
	if len(dil) == 0 {
		return flowDocument{}
	}
	data, err := dilformat.ToJSON("flow "+id, "", dil)
	if err != nil {
		return flowDocument{}
	}
	var doc struct {
		DIL struct {
			Integrations struct {
				Integration json.RawMessage `json:"integration"`
			} `json:"integrations"`
		} `json:"dil"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return flowDocument{}
	}
	var found []flowDocument
	for _, raw := range oneOrMany(doc.DIL.Integrations.Integration) {
		var in struct {
			Tenant      any `json:"tenant"`
			Environment any `json:"environment"`
			Flows       struct {
				Flow json.RawMessage `json:"flow"`
			} `json:"flows"`
		}
		if json.Unmarshal(raw, &in) != nil {
			continue
		}
		for _, raw := range oneOrMany(in.Flows.Flow) {
			var fl struct {
				ID      any `json:"id"`
				Options struct {
					Tenant      any `json:"tenant"`
					Environment any `json:"environment"`
					Version     any `json:"version"`
				} `json:"options"`
				Steps struct {
					Step json.RawMessage `json:"step"`
				} `json:"steps"`
			}
			if json.Unmarshal(raw, &fl) != nil || scalar(fl.ID) != id {
				continue
			}
			// As the builder does: a flow's tenant and environment default
			// to those of its integration.
			d := flowDocument{version: scalar(fl.Options.Version), tenant: scalar(fl.Options.Tenant), environment: scalar(fl.Options.Environment)}
			if d.tenant == "" {
				d.tenant = scalar(in.Tenant)
			}
			if d.environment == "" {
				d.environment = scalar(in.Environment)
			}
			for _, raw := range oneOrMany(fl.Steps.Step) {
				var st struct {
					ID   any `json:"id"`
					Type any `json:"type"`
					URI  any `json:"uri"`
				}
				if json.Unmarshal(raw, &st) == nil && scalar(st.ID) != "" {
					d.steps = append(d.steps, documentStep{scalar(st.ID), scalar(st.Type), scalar(st.URI)})
				}
			}
			found = append(found, d)
		}
	}
	if len(found) != 1 {
		return flowDocument{}
	}
	return found[0]
}

// oneOrMany returns the elements of a JSON array, or a JSON value other than
// null as the one element.
func oneOrMany(raw json.RawMessage) []json.RawMessage {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	if raw[0] != '[' {
		return []json.RawMessage{raw}
	}
	var list []json.RawMessage
	json.Unmarshal(raw, &list)
	return list
}

// scalar returns a JSON string, number or boolean as text; "" for anything
// else.
func scalar(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	}
	return ""
}
