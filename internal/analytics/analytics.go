// Package analytics projects operational summaries (per-flow, per-step, hourly
// volume, and field mutation leaderboards) from DIF's message history.
//
// It never stores or exposes message bodies or header values: only operational
// counts, latency distributions, error classes, and modified field names.
package analytics

import (
	"context"
	"errors"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"dif/internal/history"
	"dif/message"
)

const (
	maxLatencySamples = 1024
	maxErrorClasses   = 64
	maxTrackedFields  = 1024
	maxHourBuckets    = 24 * 90 // 90 days of hourly rollups
	topErrorsLimit    = 5
)

// Filter narrows an analytics projection. Zero fields match everything.
type Filter struct {
	Flow  string    `json:"flow,omitempty"`
	Since time.Time `json:"since,omitempty"`
	Until time.Time `json:"until,omitempty"`
}

// IsZero reports whether f has no active filter criteria.
func (f Filter) IsZero() bool {
	return f.Flow == "" && f.Since.IsZero() && f.Until.IsZero()
}

// LatencyStats summarizes duration distribution in nanoseconds.
type LatencyStats struct {
	AvgNanos int64 `json:"avgNanos"`
	P50Nanos int64 `json:"p50Nanos"`
	P95Nanos int64 `json:"p95Nanos"`
	P99Nanos int64 `json:"p99Nanos"`
	MaxNanos int64 `json:"maxNanos"`
}

// ErrorCount pairs an error class with its occurrence count.
type ErrorCount struct {
	Class string `json:"class"`
	Count int64  `json:"count"`
}

// FlowStats aggregates execution outcomes and latency for one flow.
type FlowStats struct {
	Flow           string       `json:"flow"`
	Executions     int64        `json:"executions"`
	Completed      int64        `json:"completed"`
	Handled        int64        `json:"handled"`
	Failed         int64        `json:"failed"`
	RolledBack     int64        `json:"rolledBack"`
	RollbackFailed int64        `json:"rollbackFailed,omitempty"`
	ErrorRate      float64      `json:"errorRate"`
	Latency        LatencyStats `json:"latency"`
	TopErrors      []ErrorCount `json:"topErrors,omitempty"`
}

// StepStats aggregates execution volume, errors, and latency for one step.
type StepStats struct {
	Flow               string       `json:"flow"`
	Step               string       `json:"step"`
	Kind               string       `json:"kind,omitempty"`
	Count              int64        `json:"count"`
	Errors             int64        `json:"errors"`
	ErrorRate          float64      `json:"errorRate"`
	TotalDurationNanos int64        `json:"totalDurationNanos"`
	Latency            LatencyStats `json:"latency"`
	TopErrors          []ErrorCount `json:"topErrors,omitempty"`
}

// HourBucket aggregates message volume for one UTC hour.
type HourBucket struct {
	Hour      time.Time `json:"hour"`
	Messages  int64     `json:"messages"`
	Errors    int64     `json:"errors"`
	Rollbacks int64     `json:"rollbacks"`
}

// FieldMutationStats counts how often a field path was modified and which steps
// modified it. Only field names are stored — never values.
type FieldMutationStats struct {
	Field     string   `json:"field"`
	Mutations int64    `json:"mutations"`
	Steps     []string `json:"steps"`
}

// Report is a point-in-time snapshot of operational analytics.
type Report struct {
	GeneratedAt time.Time            `json:"generatedAt"`
	Transitions int64                `json:"transitions"`
	Flows       []FlowStats          `json:"flows"`
	Steps       []StepStats          `json:"steps"`
	Hours       []HourBucket         `json:"hours"`
	Fields      []FieldMutationStats `json:"fields"`
}

// FilterBy returns a copy of r retaining only the requested breakdown section
// ("step", "flow", "hour", or "field"). An empty by returns r unchanged.
func (r Report) FilterBy(by string) Report {
	switch by {
	case "flow":
		return Report{GeneratedAt: r.GeneratedAt, Transitions: r.Transitions, Flows: r.Flows}
	case "step":
		return Report{GeneratedAt: r.GeneratedAt, Transitions: r.Transitions, Steps: r.Steps}
	case "hour":
		return Report{GeneratedAt: r.GeneratedAt, Transitions: r.Transitions, Hours: r.Hours}
	case "field":
		return Report{GeneratedAt: r.GeneratedAt, Transitions: r.Transitions, Fields: r.Fields}
	default:
		return r
	}
}

// Compute projects operational analytics on demand from reader matching f.
func Compute(ctx context.Context, reader *history.Reader, f Filter) (Report, error) {
	if reader == nil {
		return Report{GeneratedAt: time.Now().UTC()}, nil
	}
	agg := newAggregator()
	hf := history.Filter{
		Flow:    f.Flow,
		Since:   f.Since,
		Until:   f.Until,
		Changes: true,
	}
	_, err := reader.Scan(ctx, history.Position{}, hf, func(tr history.Transition) bool {
		agg.observe(tr)
		return true
	})
	if err != nil {
		return Report{}, err
	}
	return agg.snapshot(), nil
}

// Projector incrementally projects transitions from a history.Reader, keeping a
// cursor so repeated Advance calls only process newly recorded transitions.
type Projector struct {
	reader *history.Reader

	advanceMu sync.Mutex // serializes Advance so concurrent callers never double-count
	mu        sync.RWMutex
	cursor    history.Position
	agg       *aggregator
}

// NewProjector creates an incremental operational analytics projector over r.
func NewProjector(r *history.Reader) *Projector {
	return &Projector{
		reader: r,
		agg:    newAggregator(),
	}
}

// Advance scans any new transitions since the last cursor position and folds
// them into the projection. If the cursor expired due to segment retention, it
// advances to the oldest retained segment automatically.
func (p *Projector) Advance(ctx context.Context) error {
	if p.reader == nil {
		return nil
	}
	p.advanceMu.Lock()
	defer p.advanceMu.Unlock()

	p.mu.RLock()
	from := p.cursor
	p.mu.RUnlock()

	var batch []history.Transition
	next, err := p.reader.Scan(ctx, from, history.Filter{Changes: true}, func(tr history.Transition) bool {
		batch = append(batch, tr)
		return true
	})
	if errors.Is(err, history.ErrExpired) {
		oldest, oerr := p.reader.Oldest()
		if oerr != nil {
			return oerr
		}
		batch = batch[:0]
		next, err = p.reader.Scan(ctx, oldest, history.Filter{Changes: true}, func(tr history.Transition) bool {
			batch = append(batch, tr)
			return true
		})
	}
	if err != nil {
		return err
	}
	p.mu.Lock()
	for _, tr := range batch {
		p.agg.observe(tr)
	}
	p.cursor = next
	p.mu.Unlock()
	return nil
}

// Snapshot returns a consistent, sorted copy of the current analytics report.
func (p *Projector) Snapshot() Report {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.agg.snapshot()
}

// Cursor returns the history position up to which p has projected.
func (p *Projector) Cursor() history.Position {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cursor
}

type stepKey struct {
	flow, step string
}

type flowAcc struct {
	executions     int64
	completed      int64
	handled        int64
	failed         int64
	rolledBack     int64
	rollbackFailed int64
	latency        latencySampler
	errors         map[string]int64
}

type stepAcc struct {
	kind    string
	count   int64
	errors  int64
	latency latencySampler
	classes map[string]int64
}

type hourAcc struct {
	messages  int64
	errors    int64
	rollbacks int64
}

type fieldAcc struct {
	mutations int64
	steps     map[string]bool
}

type aggregator struct {
	transitions int64
	flows       map[string]*flowAcc
	steps       map[stepKey]*stepAcc
	hours       map[int64]*hourAcc
	fields      map[string]*fieldAcc
}

func newAggregator() *aggregator {
	return &aggregator{
		flows:  map[string]*flowAcc{},
		steps:  map[stepKey]*stepAcc{},
		hours:  map[int64]*hourAcc{},
		fields: map[string]*fieldAcc{},
	}
}

func (a *aggregator) flow(name string) *flowAcc {
	f := a.flows[name]
	if f == nil {
		f = &flowAcc{latency: newLatencySampler(), errors: map[string]int64{}}
		a.flows[name] = f
	}
	return f
}

func (a *aggregator) step(flow, step, kind string) *stepAcc {
	k := stepKey{flow: flow, step: step}
	s := a.steps[k]
	if s == nil {
		s = &stepAcc{kind: kind, latency: newLatencySampler(), classes: map[string]int64{}}
		a.steps[k] = s
	} else if s.kind == "" && kind != "" {
		s.kind = kind
	}
	return s
}

func (a *aggregator) hour(t time.Time) *hourAcc {
	if t.IsZero() {
		return nil
	}
	bucket := t.UTC().Truncate(time.Hour).Unix()
	h := a.hours[bucket]
	if h == nil {
		if len(a.hours) >= maxHourBuckets {
			// Evict oldest hour bucket to keep memory bounded.
			var oldest int64 = math.MaxInt64
			for k := range a.hours {
				if k < oldest {
					oldest = k
				}
			}
			if oldest != math.MaxInt64 {
				delete(a.hours, oldest)
			}
		}
		h = &hourAcc{}
		a.hours[bucket] = h
	}
	return h
}

func (a *aggregator) recordErrorClass(m map[string]int64, class string) {
	if class == "" {
		class = "error"
	}
	if _, exists := m[class]; exists || len(m) < maxErrorClasses {
		m[class]++
	}
}

func (a *aggregator) observe(tr history.Transition) {
	a.transitions++

	if tr.End() {
		if tr.Flow != "" {
			f := a.flow(tr.Flow)
			f.executions++
			f.latency.add(max(0, int64(tr.Duration)))
			h := a.hour(tr.Time)
			if h != nil {
				h.messages++
			}
			switch tr.Status {
			case history.StatusExchangeCompleted:
				f.completed++
			case history.StatusExchangeHandled:
				f.handled++
			case history.StatusExchangeFailed:
				f.failed++
				a.recordErrorClass(f.errors, tr.ErrorClass)
				if h != nil {
					h.errors++
				}
			case history.StatusExchangeRolledBack:
				f.rolledBack++
				a.recordErrorClass(f.errors, tr.ErrorClass)
				if h != nil {
					h.errors++
					h.rollbacks++
				}
			case history.StatusExchangeRollbackFailed:
				f.rollbackFailed++
				a.recordErrorClass(f.errors, tr.ErrorClass)
				if h != nil {
					h.errors++
					h.rollbacks++
				}
			}
		}
		return
	}

	// Step execution stats.
	if tr.Flow != "" && tr.Step != "" {
		switch tr.Status {
		case history.StatusReceived, history.StatusReleased, history.StatusCompleted:
			s := a.step(tr.Flow, tr.Step, tr.Kind)
			s.count++
			s.latency.add(max(0, int64(tr.Duration)))
		case history.StatusFailed, history.StatusCompensationFailed:
			s := a.step(tr.Flow, tr.Step, tr.Kind)
			s.count++
			s.errors++
			s.latency.add(max(0, int64(tr.Duration)))
			a.recordErrorClass(s.classes, tr.ErrorClass)
		}
	}

	// Field mutation leaderboard (names and counts ONLY; never store values).
	// Skip periodic snapshots that carry a parent (they re-emit unchanged keys).
	if len(tr.Changes) > 0 && !(tr.Snapshot && tr.Parent != "") {
		stepLabel := tr.Step
		if stepLabel == "" {
			stepLabel = tr.Status
		}
		for _, c := range tr.Changes {
			if message.IsMetadata(c.Key) {
				continue
			}
			if c.Op == history.OpPatch && len(c.Patch) > 0 {
				for _, p := range c.Patch {
					a.recordField(c.Key+"."+p.Path, stepLabel)
				}
				continue
			}
			a.recordField(c.Key, stepLabel)
		}
	}
}

func (a *aggregator) recordField(name, step string) {
	if name == "" {
		return
	}
	f := a.fields[name]
	if f == nil {
		if len(a.fields) >= maxTrackedFields {
			return
		}
		f = &fieldAcc{steps: map[string]bool{}}
		a.fields[name] = f
	}
	f.mutations++
	if step != "" && len(f.steps) < 64 {
		f.steps[step] = true
	}
}

func (a *aggregator) snapshot() Report {
	rep := Report{
		GeneratedAt: time.Now().UTC(),
		Transitions: a.transitions,
		Flows:       make([]FlowStats, 0, len(a.flows)),
		Steps:       make([]StepStats, 0, len(a.steps)),
		Hours:       make([]HourBucket, 0, len(a.hours)),
		Fields:      make([]FieldMutationStats, 0, len(a.fields)),
	}

	for name, f := range a.flows {
		errTotal := f.failed + f.rolledBack + f.rollbackFailed
		var errRate float64
		if f.executions > 0 {
			errRate = float64(errTotal) / float64(f.executions)
		}
		rep.Flows = append(rep.Flows, FlowStats{
			Flow:           name,
			Executions:     f.executions,
			Completed:      f.completed,
			Handled:        f.handled,
			Failed:         f.failed,
			RolledBack:     f.rolledBack,
			RollbackFailed: f.rollbackFailed,
			ErrorRate:      errRate,
			Latency:        f.latency.stats(),
			TopErrors:      topErrors(f.errors),
		})
	}
	slices.SortFunc(rep.Flows, func(x, y FlowStats) int { return strings.Compare(x.Flow, y.Flow) })

	for k, s := range a.steps {
		var errRate float64
		if s.count > 0 {
			errRate = float64(s.errors) / float64(s.count)
		}
		rep.Steps = append(rep.Steps, StepStats{
			Flow:               k.flow,
			Step:               k.step,
			Kind:               s.kind,
			Count:              s.count,
			Errors:             s.errors,
			ErrorRate:          errRate,
			TotalDurationNanos: s.latency.sum,
			Latency:            s.latency.stats(),
			TopErrors:          topErrors(s.classes),
		})
	}
	slices.SortFunc(rep.Steps, func(x, y StepStats) int {
		if c := strings.Compare(x.Flow, y.Flow); c != 0 {
			return c
		}
		return strings.Compare(x.Step, y.Step)
	})

	for ts, h := range a.hours {
		rep.Hours = append(rep.Hours, HourBucket{
			Hour:      time.Unix(ts, 0).UTC(),
			Messages:  h.messages,
			Errors:    h.errors,
			Rollbacks: h.rollbacks,
		})
	}
	slices.SortFunc(rep.Hours, func(x, y HourBucket) int {
		if x.Hour.Before(y.Hour) {
			return -1
		}
		if x.Hour.After(y.Hour) {
			return 1
		}
		return 0
	})

	for name, f := range a.fields {
		steps := make([]string, 0, len(f.steps))
		for s := range f.steps {
			steps = append(steps, s)
		}
		sort.Strings(steps)
		rep.Fields = append(rep.Fields, FieldMutationStats{
			Field:     name,
			Mutations: f.mutations,
			Steps:     steps,
		})
	}
	slices.SortFunc(rep.Fields, func(x, y FieldMutationStats) int {
		if x.Mutations != y.Mutations {
			if x.Mutations > y.Mutations {
				return -1
			}
			return 1
		}
		return strings.Compare(x.Field, y.Field)
	})

	return rep
}

func topErrors(counts map[string]int64) []ErrorCount {
	if len(counts) == 0 {
		return nil
	}
	out := make([]ErrorCount, 0, len(counts))
	for class, n := range counts {
		out = append(out, ErrorCount{Class: class, Count: n})
	}
	slices.SortFunc(out, func(a, b ErrorCount) int {
		if a.Count != b.Count {
			if a.Count > b.Count {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Class, b.Class)
	})
	if len(out) > topErrorsLimit {
		out = out[:topErrorsLimit]
	}
	return out
}

// latencySampler tracks exact count, sum, max, and a bounded reservoir sample
// for accurate percentile estimation without unbounded memory growth.
type latencySampler struct {
	count   int64
	sum     int64
	maxVal  int64
	samples []int64
	rng     uint64
}

func newLatencySampler() latencySampler {
	return latencySampler{rng: 0x9e3779b97f4a7c15}
}

func (l *latencySampler) add(nanos int64) {
	if nanos < 0 {
		nanos = 0
	}
	l.count++
	l.sum += nanos
	if nanos > l.maxVal {
		l.maxVal = nanos
	}
	if len(l.samples) < maxLatencySamples {
		l.samples = append(l.samples, nanos)
		return
	}
	// Algorithm R reservoir sampling using xorshift64*.
	l.rng ^= l.rng >> 12
	l.rng ^= l.rng << 25
	l.rng ^= l.rng >> 27
	idx := (l.rng * 2685821657736338717) % uint64(l.count)
	if idx < uint64(maxLatencySamples) {
		l.samples[idx] = nanos
	}
}

func (l *latencySampler) stats() LatencyStats {
	if l.count == 0 {
		return LatencyStats{}
	}
	st := LatencyStats{
		AvgNanos: l.sum / l.count,
		MaxNanos: l.maxVal,
	}
	if len(l.samples) == 0 {
		return st
	}
	sorted := make([]int64, len(l.samples))
	copy(sorted, l.samples)
	slices.Sort(sorted)
	st.P50Nanos = percentile(sorted, 0.50)
	st.P95Nanos = percentile(sorted, 0.95)
	st.P99Nanos = percentile(sorted, 0.99)
	return st
}

func percentile(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}
