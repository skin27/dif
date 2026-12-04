package api

import (
	"context"
	"errors"
	"fmt"
	"strings"

	flowimpl "dif/flows/impl"
	"dif/internal/channels"
	"dif/internal/program"
	names "dif/internal/suggest"
	"dif/internal/views"
	"dif/message"
	stepdef "dif/steps/definition"
	stepimpl "dif/steps/impl"
)

// Exported materialized view types.
type (
	ViewInfo      = flowimpl.ViewInfo
	ViewFieldInfo = flowimpl.ViewFieldInfo
	ViewSpec      = flowimpl.ViewSpec
	ViewFieldSpec = flowimpl.ViewFieldSpec
	ViewStatus    = views.Status
	ViewQuery     = stepdef.ViewQuery
)

// ErrViewNotFound is returned when querying a view that is not registered.
var ErrViewNotFound = views.ErrViewNotFound

// Codes of the diagnostics of the materialized views of a program.
const (
	CodeViewInvalid     = "view-invalid"      // invalid view declaration or expression
	CodeViewUnknownFlow = "view-unknown-flow" // target flow is not in this program
	CodeViewUnknownStep = "view-unknown-step" // target flow has no such step
	CodeViewNoHistory   = "view-no-history"   // durable or start:"beginning" view needs history
)

// simpleViewCompiler bridges steps/impl's Simple language compiler into
// internal/views without coupling internal/views to steps/impl.
type simpleViewCompiler struct{}

func (simpleViewCompiler) CompileValue(expr string) (func(context.Context, message.Message) (any, error), error) {
	return stepimpl.CompileSimpleValue(expr)
}

func (simpleViewCompiler) CompileBool(expr string) (func(context.Context, message.Message) (bool, error), error) {
	return stepimpl.CompileSimpleBool(expr)
}

// DefaultViews returns operational metadata for views registered on the
// default runtime, that of the programs loaded without one (used by the
// interactive shell). The functions of the default views read the default
// runtime but do not make it: before anything was loaded without a runtime
// there are no views.
func DefaultViews() []ViewStatus { return defaults.built().Views() }

// GetDefaultView returns one row by key from a view in the default runtime.
func GetDefaultView(name, key string) (map[string]any, bool, error) {
	return defaults.built().GetView(name, key)
}

// QueryDefaultView filters, sorts and bounds rows of a view in the default runtime.
func QueryDefaultView(name string, q ViewQuery) ([]map[string]any, error) {
	return defaults.built().QueryView(name, q)
}

// StopDefaultViews stops any running view projectors on the default runtime.
func StopDefaultViews() { defaults.built().StopViews() }

// Views returns safe operational metadata for all views registered on the
// runtime, sorted by name (never row data or expressions).
func (r *Runtime) Views() []ViewStatus {
	if r == nil || r.views == nil {
		return nil
	}
	return r.views.Statuses()
}

// GetView returns one materialized row by key from the named view.
func (r *Runtime) GetView(name, key string) (map[string]any, bool, error) {
	if r == nil || r.views == nil {
		return nil, false, ErrViewNotFound
	}
	return r.views.Get(name, key)
}

// ListView returns all rows of the named view sorted by key.
func (r *Runtime) ListView(name string) ([]map[string]any, error) {
	if r == nil || r.views == nil {
		return nil, ErrViewNotFound
	}
	return r.views.List(name)
}

// QueryView filters, sorts and bounds rows of the named view.
func (r *Runtime) QueryView(name string, q ViewQuery) ([]map[string]any, error) {
	if r == nil || r.views == nil {
		return nil, ErrViewNotFound
	}
	return r.views.Query(name, q)
}

// RegisterViews registers view specifications on the runtime without starting
// their projectors yet.
func (r *Runtime) RegisterViews(specs []ViewSpec) error {
	if r == nil || r.views == nil {
		return nil
	}
	for _, sp := range specs {
		if _, err := r.views.Register(sp); err != nil {
			return err
		}
	}
	return nil
}

// StartViews starts projectors for all views registered on the runtime.
func (r *Runtime) StartViews(ctx context.Context) error {
	if r == nil || r.views == nil {
		return nil
	}
	return r.views.StartAll(ctx)
}

// SyncViews reconciles the runtime's active views to match specs: stopping
// removed or changed views and starting new or updated ones.
func (r *Runtime) SyncViews(ctx context.Context, specs []ViewSpec) error {
	if r == nil || r.views == nil {
		return nil
	}
	return r.views.ReplaceViews(ctx, specs)
}

// StopViews stops all running view projectors on the runtime.
func (r *Runtime) StopViews() {
	if r != nil && r.views != nil {
		r.views.Stop()
	}
}

// Views returns the parsed view specifications of the prepared program.
func (p *PreparedProgram) Views() []ViewSpec {
	if p == nil || p.resolved == nil {
		return nil
	}
	out := make([]ViewSpec, len(p.resolved.Views))
	for i, ve := range p.resolved.Views {
		out[i] = ve.View
	}
	return out
}

// StartViews registers and starts the program's views in its runtime (or the
// default runtime when loaded without one).
func (p *Program) StartViews(ctx context.Context) error {
	if p == nil || len(p.Views) == 0 {
		return nil
	}
	rt := p.runtime
	if rt == nil {
		var err error
		if rt, err = defaults.defaultRuntime(); err != nil {
			return err
		}
	}
	mgr := rt.views
	for _, sp := range p.Views {
		if _, err := mgr.Register(sp); err != nil {
			return err
		}
	}
	return mgr.StartAll(ctx)
}

// StopViews stops the views of the program's runtime.
func (p *Program) StopViews() {
	if p == nil {
		return
	}
	if p.runtime != nil {
		p.runtime.StopViews()
		return
	}
	defaults.built().StopViews()
}

// checkViews validates every declared view of the program against its schema,
// Simple expressions, and flows.
func (p *PreparedProgram) checkViews(byFlow map[string]int) []Diagnostic {
	var ds []Diagnostic
	for _, ve := range p.resolved.Views {
		v := ve.View
		add := func(d Diagnostic) {
			d.File = ve.Origin
			if sm := p.resolved.SourceMaps[ve.Origin]; sm != nil {
				if at, ok := sm.Declaration("view", v.Name); ok {
					d.Line, d.Col, d.Length = at.Line, at.Col, at.Len
				}
			}
			ds = append(ds, d)
		}

		if err := v.Validate(); err != nil {
			d := Diagnostic{Severity: SeverityError, Code: CodeViewInvalid, Message: err.Error()}
			var verr *flowimpl.ViewError
			if errors.As(err, &verr) && verr.Field != "" {
				d.Option = verr.Field
			}
			add(d)
			continue
		}

		// Validate Simple expressions statically.
		comp := simpleViewCompiler{}
		if _, err := comp.CompileValue(v.Key); err != nil {
			add(Diagnostic{Severity: SeverityError, Code: CodeViewInvalid, Option: "key",
				Message: fmt.Sprintf("view %q: key expression: %v", v.Name, err)})
			continue
		}
		if v.Where != "" {
			if _, err := comp.CompileBool(v.Where); err != nil {
				add(Diagnostic{Severity: SeverityError, Code: CodeViewInvalid, Option: "where",
					Message: fmt.Sprintf("view %q: where expression: %v", v.Name, err)})
				continue
			}
		}
		badExpr := false
		for _, f := range v.Fields {
			if f.Value == "" {
				continue
			}
			if _, err := comp.CompileValue(f.Value); err != nil {
				add(Diagnostic{Severity: SeverityError, Code: CodeViewInvalid, Option: "fields." + f.Name + ".value",
					Message: fmt.Sprintf("view %q: field %q expression: %v", v.Name, f.Name, err)})
				badExpr = true
				break
			}
		}
		if badExpr {
			continue
		}

		idx, known := byFlow[v.Flow]
		if !known {
			add(Diagnostic{Severity: SeverityWarning, Code: CodeViewUnknownFlow,
				Message: fmt.Sprintf("view %q: flow %s is not in this program: the view gets nothing unless a flow with that id and a step %s is loaded beside it", v.Name, v.Flow, v.Step),
				Hint:    names.Phrase(names.Closest(v.Flow, flowIDs(p.infos), 3))})
			continue
		}
		var ids []string
		found := false
		for _, s := range p.infos[idx].Steps {
			ids = append(ids, s.ID)
			found = found || s.ID == v.Step
		}
		if !found {
			add(Diagnostic{Severity: SeverityError, Code: CodeViewUnknownStep,
				Message: fmt.Sprintf("view %q: flow %s has no step %s: the view would never receive an event", v.Name, v.Flow, v.Step),
				Hint:    names.Phrase(names.Closest(v.Step, ids, 3))})
			continue
		}
	}
	return ds
}

// checkViewHistory checks history requirements for views in info against c.
func (info *ProgramInfo) checkViewHistory(c *HistoryConfig, byID map[string]*ProgramFlowInfo) []Diagnostic {
	var all []Diagnostic
	for _, ve := range info.views {
		v := ve.View
		if v.Validate() != nil || !v.NeedsHistory() {
			continue
		}
		why := ""
		switch target := byID[v.Flow]; {
		case c == nil:
			why = "the service configuration has no channels.history"
		case target == nil:
		case target.Flow.History != nil && !*target.Flow.History:
			why = fmt.Sprintf("flow %s says history: false", v.Flow)
		case c.Record == channels.HistoryRecordMarked && target.Flow.History == nil:
			why = fmt.Sprintf(`the history records only marked flows (record: "marked"), and flow %s does not say history: true`, v.Flow)
		}
		if why == "" {
			continue
		}
		reason := `start: "beginning"`
		if v.Durable {
			reason = "durable: true"
		}
		d := Diagnostic{
			Severity: SeverityError,
			Code:     CodeViewNoHistory,
			Message:  fmt.Sprintf("view %q: a view with %s reads the message history, but %s", v.Name, reason, why),
			Hint:     `record the flow in the message history, or set durable: false and start: "latest" for a live in-memory view`,
			File:     ve.Origin,
		}
		if sm := info.sources[ve.Origin]; sm != nil {
			if at, ok := sm.Declaration("view", v.Name); ok {
				d.Line, d.Col, d.Length = at.Line, at.Col, at.Len
			}
		}
		all = append(all, d)
	}
	return all
}

// viewErrors returns any view diagnostics that prevent loading into runtime.
func (p *PreparedProgram) viewErrors(runtime *Runtime) []Diagnostic {
	info := p.Info()
	var ds []Diagnostic
	for _, d := range p.viewDiags {
		if d.Severity == SeverityError && (d.Code == CodeViewInvalid || d.Code == CodeViewUnknownStep) {
			ds = append(ds, d)
		}
	}
	if runtime != nil {
		var c *HistoryConfig
		if cfg, _, ok := runtime.channels.History(); ok {
			c = &cfg
		}
		for _, d := range info.CheckHistory(c) {
			if d.Code == CodeViewNoHistory {
				ds = append(ds, d)
			}
		}
		for _, ve := range p.resolved.Views {
			if ve.View.Validate() == nil && ve.View.Durable && !runtime.channels.HasJournal() {
				ds = append(ds, Diagnostic{
					Severity: SeverityError,
					Code:     CodeViewInvalid,
					File:     ve.Origin,
					Message:  fmt.Sprintf("view %q is durable: the channel runtime has no storage directory; configure channels.directory", ve.View.Name),
				})
			}
		}
	}
	return ds
}

// MaterializeViewFromDir materializes spec offline directly from the message
// history stored in directory (without opening the channel journal or locking
// the directory).
func MaterializeViewFromDir(ctx context.Context, directory string, spec ViewSpec) ([]map[string]any, ViewStatus, error) {
	if strings.TrimSpace(directory) == "" {
		return nil, ViewStatus{}, errors.New("history directory is required")
	}
	r, err := OpenHistory(directory)
	if err != nil {
		return nil, ViewStatus{}, err
	}
	v, err := views.MaterializeFromHistory(ctx, spec, simpleViewCompiler{}, r)
	if err != nil {
		return nil, ViewStatus{}, err
	}
	return v.List(), v.Status(), nil
}

// LoadViewsFromDir reads persisted durable view rows and statuses directly from
// channels.journal in directory without locking or modifying the directory.
func LoadViewsFromDir(directory string) (map[string][]map[string]any, []ViewStatus, error) {
	return views.LoadFromJournal(directory)
}

// QueryViewRows filters, sorts and bounds rows using the view query engine.
func QueryViewRows(rows []map[string]any, q ViewQuery) ([]map[string]any, error) {
	return views.ExecuteQuery(rows, q)
}

// ensure program.ViewEntry is referenced for ProgramInfo cloning.
func cloneViewEntries(src []program.ViewEntry) []program.ViewEntry {
	return append([]program.ViewEntry(nil), src...)
}
