package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dif/internal/history"
	"dif/message"
)

// payload is a value the executions of these tests carry in their body and
// headers; no page of /history may hold it.
const payload = "payload-value-7f3a"

func openHistoryWriter(t *testing.T, o history.Options) (*history.Writer, *history.Reader) {
	t.Helper()
	return openHistoryWriterIn(t, t.TempDir(), o)
}

func openHistoryWriterIn(t *testing.T, dir string, o history.Options) (*history.Writer, *history.Reader) {
	t.Helper()
	w, err := history.Open(dir, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return w, w.Reader()
}

// appendExecution records one execution of three transitions in flow: a
// message received, a step that sets a header, and its end. It returns the
// ids of the states.
func appendExecution(t *testing.T, w *history.Writer, flow string) []string {
	t.Helper()
	m := message.New(payload + " body")
	exec := w.Append(history.Entry{Flow: flow, Step: "in", Kind: "source", Link: -1, Status: history.StatusReceived, Time: time.Now(), After: m, Full: true})
	m[message.State] = exec
	before := m.Copy()
	m["token"] = payload
	step := w.Append(history.Entry{Exec: exec, Parent: exec, Flow: flow, Step: "enrich", Kind: "action", Link: -1,
		Status: history.StatusCompleted, Time: time.Now(), Duration: time.Millisecond, Before: before, After: m})
	end := w.Append(history.Entry{Exec: exec, Parent: step, Flow: flow, Link: -1, Status: history.StatusExchangeCompleted, Time: time.Now(),
		MessageID: m[message.MessageID].(string), Commit: true})
	if exec == "" || step == "" || end == "" {
		t.Fatal("the history recorded nothing")
	}
	return []string{exec, step, end}
}

// pageAll reads pages of limit from after on until a page says there is no
// more, and returns the ids of the transitions and the last cursor.
func pageAll(t *testing.T, r *history.Reader, after string, f history.Filter, limit int) ([]string, history.Position) {
	t.Helper()
	var ids []string
	for i := 0; ; i++ {
		if i > 10000 {
			t.Fatal("paging does not end")
		}
		page, err := historyPageAfter(context.Background(), r, after, f, limit)
		if err != nil {
			t.Fatalf("page after %s: %v", after, err)
		}
		if len(page.Transitions) > limit {
			t.Fatalf("page of %d transitions, limit %d", len(page.Transitions), limit)
		}
		if body, _ := json.Marshal(page); strings.Contains(string(body), payload) || strings.Contains(string(body), `"changes"`) {
			t.Fatalf("a page holds what a step changed: %s", body)
		}
		for _, tr := range page.Transitions {
			ids = append(ids, tr.ID)
		}
		after = page.Next.String()
		if !page.More {
			return ids, page.Next
		}
	}
}

func scanIDs(t *testing.T, r *history.Reader, f history.Filter) []string {
	t.Helper()
	var ids []string
	if _, err := r.Scan(context.Background(), history.Position{}, f, func(tr history.Transition) bool {
		ids = append(ids, tr.ID)
		return true
	}); err != nil {
		t.Fatal(err)
	}
	return ids
}

func cursorError(t *testing.T, err error) *historyCursorError {
	t.Helper()
	var e *historyCursorError
	if !errors.As(err, &e) {
		t.Fatalf("error = %v, want a *historyCursorError", err)
	}
	return e
}

func TestHistoryCursorPagesTheWholeLogOnce(t *testing.T) {
	w, r := openHistoryWriter(t, history.Options{})
	for i := 0; i < 5; i++ {
		appendExecution(t, w, "orders")
	}
	want := scanIDs(t, r, history.Filter{})
	// Even a filter that asks for changes gets none: a page never holds a value.
	got, next := pageAll(t, r, "start", history.Filter{Changes: true}, 2)
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("pages of 2 from start = %v; want the whole log once, in order: %v", got, want)
	}
	if end, _ := r.End(); next != end {
		t.Errorf("the last cursor = %v, want the end of the log %v", next, end)
	}

	// A page cut by its limit says so; the page after the end says there is no more.
	page, err := historyPageAfter(context.Background(), r, "start", history.Filter{}, 2)
	if err != nil || len(page.Transitions) != 2 || !page.More || page.Next != page.Transitions[1].Next {
		t.Errorf("first page = %+v, %v; want two transitions, more, next after the second", page, err)
	}
	page, err = historyPageAfter(context.Background(), r, next.String(), history.Filter{}, 2)
	if err != nil || len(page.Transitions) != 0 || page.More || page.Next != next {
		t.Errorf("page at the end = %+v, %v; want an empty page at the same cursor", page, err)
	}
	all, _ := json.Marshal(page)
	if !strings.Contains(string(all), `"transitions":[]`) {
		t.Errorf("an empty page = %s, want an empty list", all)
	}
}

func TestHistoryCursorEmptyPageAdvances(t *testing.T) {
	w, r := openHistoryWriter(t, history.Options{})
	appendExecution(t, w, "orders")
	end, _ := r.End()
	page, err := historyPageAfter(context.Background(), r, "start", history.Filter{Flow: "none"}, 10)
	if err != nil || len(page.Transitions) != 0 || page.More || page.Next != end {
		t.Errorf("a page that matched nothing = %+v, %v; want next at the end %v", page, err, end)
	}
	// From there, only what follows matches.
	appendExecution(t, w, "none")
	page, err = historyPageAfter(context.Background(), r, page.Next.String(), history.Filter{Flow: "none"}, 10)
	if err != nil || len(page.Transitions) != 3 || page.Transitions[0].Flow != "none" {
		t.Errorf("page after the empty one = %+v, %v; want the three transitions of the new execution", page, err)
	}
}

func TestHistoryCursorEndSeesOnlyWhatFollows(t *testing.T) {
	w, r := openHistoryWriter(t, history.Options{})
	appendExecution(t, w, "orders")
	page, err := historyPageAfter(context.Background(), r, "end", history.Filter{}, 10)
	if err != nil || len(page.Transitions) != 0 || page.More {
		t.Fatalf("page at end = %+v, %v; want nothing yet", page, err)
	}
	ids := appendExecution(t, w, "orders")
	got, _ := pageAll(t, r, page.Next.String(), history.Filter{}, 10)
	if strings.Join(got, " ") != strings.Join(ids, " ") {
		t.Errorf("after end = %v, want only the new execution %v", got, ids)
	}

	// An empty history: end and start are the zero cursor, and continue at what comes.
	w2, r2 := openHistoryWriter(t, history.Options{})
	empty, err := historyPageAfter(context.Background(), r2, "end", history.Filter{}, 10)
	if err != nil || len(empty.Transitions) != 0 || empty.More {
		t.Fatalf("page at end of an empty history = %+v, %v", empty, err)
	}
	ids = appendExecution(t, w2, "orders")
	if got, _ := pageAll(t, r2, empty.Next.String(), history.Filter{}, 10); strings.Join(got, " ") != strings.Join(ids, " ") {
		t.Errorf("after the end of an empty history = %v, want %v", got, ids)
	}
}

func TestHistoryCursorWithAFilter(t *testing.T) {
	w, r := openHistoryWriter(t, history.Options{})
	for i := 0; i < 4; i++ {
		appendExecution(t, w, "orders")
		appendExecution(t, w, "invoices")
	}
	f := history.Filter{Flow: "invoices", Status: []string{history.StatusCompleted, history.StatusExchangeCompleted}}
	want := scanIDs(t, r, f)
	if len(want) != 8 {
		t.Fatalf("%d matching transitions, want 8", len(want))
	}
	got, _ := pageAll(t, r, "start", f, 3)
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("filtered pages = %v, want %v", got, want)
	}
	// A cursor taken from a transition of another flow works for this filter too.
	orders := scanIDs(t, r, history.Filter{Flow: "orders"})
	tr, err := r.Get(orders[len(orders)-1])
	if err != nil {
		t.Fatal(err)
	}
	got, _ = pageAll(t, r, tr.Next.String(), f, 3)
	if len(got) != 2 {
		t.Errorf("after the last order = %v, want the last invoice's two transitions", got)
	}
}

func TestHistoryCursorExpiry(t *testing.T) {
	w, r := openHistoryWriter(t, history.Options{SegmentBytes: 4 << 10, MaxBytes: 16 << 10})
	appendExecution(t, w, "orders")
	page, err := historyPageAfter(context.Background(), r, "start", history.Filter{}, 1)
	if err != nil || len(page.Transitions) != 1 {
		t.Fatalf("first page = %+v, %v", page, err)
	}
	stale := page.Next.String()
	for i := 0; ; i++ {
		if i > 10000 {
			t.Fatal("the first segment was never dropped")
		}
		if oldest, _ := r.Oldest(); oldest.Segment > page.Next.Segment {
			break
		}
		appendExecution(t, w, "orders")
	}
	_, err = historyPageAfter(context.Background(), r, stale, history.Filter{}, 10)
	e := cursorError(t, err)
	oldest, _ := r.Oldest()
	if e.Status != http.StatusGone || e.Code != "expired" || e.Oldest == nil || *e.Oldest != oldest {
		t.Fatalf("a dropped cursor = %+v, want 410 expired with oldest %v", e, oldest)
	}
	body, _ := json.Marshal(e)
	if !strings.Contains(string(body), `"oldest":"`+oldest.String()+`"`) {
		t.Errorf("the expired answer = %s, want oldest as a cursor", body)
	}
	// oldest is usable: from there the rest of the log, once.
	got, _ := pageAll(t, r, e.Oldest.String(), history.Filter{}, 50)
	if want := scanIDs(t, r, history.Filter{}); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("from oldest = %d transitions, want the %d retained", len(got), len(want))
	}
}

func TestHistoryCursorRefusesWhatIsNotACursor(t *testing.T) {
	w, r := openHistoryWriter(t, history.Options{})
	ids := appendExecution(t, w, "orders")
	tr, err := r.Get(ids[1])
	if err != nil {
		t.Fatal(err)
	}
	inside := history.Position{Segment: tr.Position.Segment, Offset: tr.Position.Offset + 1}
	for _, c := range []struct {
		after, code string
	}{
		{inside.String(), "unknown-cursor"},
		{history.Position{Segment: tr.Position.Segment + 5, Offset: 0}.String(), "unknown-cursor"},
		{history.Position{Segment: tr.Position.Segment, Offset: 1 << 40}.String(), "unknown-cursor"},
		{"", "invalid"},
		{"x", "invalid"},
		{"1.-2", "invalid"},
		{ids[1], "invalid"}, // a state id is not a cursor
	} {
		_, err := historyPageAfter(context.Background(), r, c.after, history.Filter{}, 10)
		if e := cursorError(t, err); e.Status != http.StatusBadRequest || e.Code != c.code {
			t.Errorf("after=%q = %+v, want 400 %s", c.after, e, c.code)
		}
	}
	// The position and the next of a transition are cursors.
	for _, p := range []history.Position{tr.Position, tr.Next} {
		if _, err := historyPageAfter(context.Background(), r, p.String(), history.Filter{}, 10); err != nil {
			t.Errorf("after=%s: %v", p, err)
		}
	}
}

// expiringContext passes its first n checks of Err and then says that the
// deadline passed: a deadline in the middle of a scan, without a clock.
type expiringContext struct {
	context.Context
	checks atomic.Int32
	n      int32
}

func (c *expiringContext) Err() error {
	if c.checks.Add(1) > c.n {
		return context.DeadlineExceeded
	}
	return nil
}

func TestHistoryCursorDeadline(t *testing.T) {
	w, r := openHistoryWriter(t, history.Options{})
	for i := 0; i < 200; i++ {
		appendExecution(t, w, "orders")
		appendExecution(t, w, "invoices")
	}
	for _, c := range []struct {
		name string
		f    history.Filter
	}{
		{"read", history.Filter{}},
		{"indexed", history.Filter{Flow: "orders"}}, // the writer's index of the active segment
	} {
		t.Run(c.name, func(t *testing.T) {
			want := scanIDs(t, r, c.f)
			// The scan checks its context every 256 records: the second check
			// is past the deadline, with 256 records read.
			ctx := &expiringContext{Context: context.Background(), n: 1}
			page, err := historyPageAfter(ctx, r, "start", c.f, 1000)
			if err != nil || !page.More || len(page.Transitions) == 0 || len(page.Transitions) == len(want) {
				t.Fatalf("a page cut by the deadline = %d transitions, more %v, %v; want some, and more", len(page.Transitions), page.More, err)
			}
			last := page.Transitions[len(page.Transitions)-1]
			if page.Next.Before(last.Next) {
				t.Errorf("next = %v, before the next of the last transition %v: it would be delivered again", page.Next, last.Next)
			}
			got := make([]string, 0, len(want))
			for _, tr := range page.Transitions {
				got = append(got, tr.ID)
			}
			rest, _ := pageAll(t, r, page.Next.String(), c.f, 1000)
			got = append(got, rest...)
			if strings.Join(got, " ") != strings.Join(want, " ") {
				t.Errorf("the page cut by the deadline and the rest = %d transitions, want the %d once, in order", len(got), len(want))
			}
		})
	}

	// No progress at all: 504.
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	for _, after := range []string{"start", scanIDsCursor(t, r)} {
		_, err := historyPageAfter(expired, r, after, history.Filter{}, 10)
		if e := cursorError(t, err); e.Status != http.StatusGatewayTimeout || e.Code != "timeout" {
			t.Errorf("after=%s past the deadline = %+v, want 504 timeout", after, e)
		}
	}
}

// scanIDsCursor is the cursor after the first transition of the log.
func scanIDsCursor(t *testing.T, r *history.Reader) string {
	t.Helper()
	var next history.Position
	if _, err := r.Scan(context.Background(), history.Position{}, history.Filter{}, func(tr history.Transition) bool {
		next = tr.Next
		return false
	}); err != nil {
		t.Fatal(err)
	}
	return next.String()
}

func TestHistoryCursorWithoutHistory(t *testing.T) {
	s := New(Options{}, &bytes.Buffer{})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/history?after=start", nil))
	var e historyCursorError
	if err := json.Unmarshal(rec.Body.Bytes(), &e); rec.Code != http.StatusNotFound || err != nil || e.Code != "no-history" ||
		!strings.Contains(e.Detail, "channels.history") || rec.Header().Get("Content-Type") != "application/json" {
		t.Errorf("/history?after=start without a history = %d %s", rec.Code, rec.Body.String())
	}
}

// TestHistoryCursorOverTheMonitor runs testdata/reliable/history-service.json
// and reads its history over the monitor in both modes: the array of the last
// transitions as before, and pages from a cursor, never what a step changed.
func TestHistoryCursorOverTheMonitor(t *testing.T) {
	root := filepath.Join("..", "..")
	o, err := ParseOptions([]string{"--config", filepath.Join(root, "testdata", "reliable", "history-service.json")}, func(string) string { return "" }, false)
	if err != nil {
		t.Fatal(err)
	}
	for i, path := range o.Files {
		o.Files[i] = filepath.Join(root, path)
	}
	o.Channels.Directory = t.TempDir()
	s := New(o, &bytes.Buffer{})
	cancel, done := startService(t, s)
	await(t, func() bool {
		_, _, _, flows := s.snapshot()
		return len(flows) == 1 && flows[0].Completed == 3 && flows[0].Failed == 1
	})
	s.mu.RLock()
	reader := s.runtime.History()
	s.mu.RUnlock()
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	noValues := func(path, body string) {
		t.Helper()
		for _, v := range []string{"order 3 for customer", "validated", `"changes"`} {
			if strings.Contains(body, v) {
				t.Errorf("%s holds %q: %s", path, v, body)
			}
		}
	}

	// Without after: the JSON array of the last transitions, as it always was.
	for _, query := range []string{"", "?flow=history-orders&status=failed", "?last=5", "?status=exchange.completed,exchange.failed&since=1h&last=2", "?limit=1"} {
		rec := get("/history" + query)
		q, _ := url.ParseQuery(strings.TrimPrefix(query, "?"))
		// The filter as serveHistory read it before the cursor mode, not
		// through historyFilterOf, so that a change of that helper shows.
		f := history.Filter{MessageID: q.Get("message"), CorrelationID: q.Get("correlation"), Flow: q.Get("flow"), Step: q.Get("step")}
		if v := q.Get("status"); v != "" {
			f.Status = strings.Split(v, ",")
		}
		if v := q.Get("since"); v != "" {
			since, err := history.ParseSince(v, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			f.Since = since
		}
		last := 100
		if q.Has("last") {
			last, _ = strconv.Atoi(q.Get("last"))
		}
		list, err := reader.Last(context.Background(), f, last)
		if err != nil {
			t.Fatal(err)
		}
		var want bytes.Buffer
		json.NewEncoder(&want).Encode(list)
		if rec.Code != http.StatusOK || rec.Body.String() != want.String() || rec.Header().Get("Content-Type") != "application/json" {
			t.Errorf("/history%s = %d %s; want the array %s", query, rec.Code, rec.Body.String(), want.String())
		}
		noValues("/history"+query, rec.Body.String())
	}
	if rec := get("/history?last=0"); rec.Code != http.StatusBadRequest || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
		t.Errorf("/history?last=0 = %d %s, want a 400 in text as before", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec := get("/history?since=yesterday"); rec.Code != http.StatusBadRequest || rec.Body.String() != "since must be a duration such as 15m or an RFC 3339 time\n" {
		t.Errorf("/history?since=yesterday = %d %q, want the text 400 as before", rec.Code, rec.Body.String())
	}

	// With after: pages of 2 from start hold the whole log once, in order.
	var got []string
	for after, i := "start", 0; ; i++ {
		if i > 100 {
			t.Fatal("paging does not end")
		}
		path := "/history?limit=2&after=" + url.QueryEscape(after)
		rec := get(path)
		var page historyPage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); rec.Code != http.StatusOK || err != nil || len(page.Transitions) > 2 {
			t.Fatalf("%s = %d %s (%v)", path, rec.Code, rec.Body.String(), err)
		}
		noValues(path, rec.Body.String())
		for _, tr := range page.Transitions {
			got = append(got, tr.ID)
		}
		after = page.Next.String()
		if !page.More {
			break
		}
	}
	if want := scanIDs(t, reader, history.Filter{}); len(got) != 27 || strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("pages over the monitor = %d transitions, want the 27 of the log once, in order", len(got))
	}
	// The filters of the legacy mode, with a cursor.
	rec := get("/history?after=start&flow=history-orders&status=failed")
	var page historyPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || len(page.Transitions) != 1 || page.Transitions[0].Step != "charge" || page.More {
		t.Errorf("/history?after=start&status=failed = %d %s", rec.Code, rec.Body.String())
	}

	// Errors are JSON.
	for _, c := range []struct {
		path   string
		status int
		code   string
	}{
		{"/history?after=start&last=5", http.StatusBadRequest, "invalid"},
		{"/history?after=start&limit=0", http.StatusBadRequest, "invalid"},
		{"/history?after=start&limit=1001", http.StatusBadRequest, "invalid"},
		{"/history?after=start&limit=x", http.StatusBadRequest, "invalid"},
		{"/history?after=start&since=yesterday", http.StatusBadRequest, "invalid"},
		{"/history?after=", http.StatusBadRequest, "invalid"},
		{"/history?after=nope", http.StatusBadRequest, "invalid"},
		{"/history?after=1.3", http.StatusBadRequest, "unknown-cursor"},
		{"/history?after=ff.0", http.StatusBadRequest, "unknown-cursor"},
		{"/history?after=0.40", http.StatusBadRequest, "unknown-cursor"}, // there is no segment 0
	} {
		rec := get(c.path)
		var e historyCursorError
		if err := json.Unmarshal(rec.Body.Bytes(), &e); rec.Code != c.status || err != nil || e.Code != c.code || e.Detail == "" ||
			rec.Header().Get("Content-Type") != "application/json" {
			t.Errorf("%s = %d %s, want %d %s as JSON", c.path, rec.Code, rec.Body.String(), c.status, c.code)
		}
	}

	cancel()
	if err := finish(t, done); err != nil {
		t.Fatal(err)
	}
}

// TestHistoryCursorPassesOverRepeats: a Scan that starts a segment again
// (the index of the active segment named a record not yet written) and
// returns the position it entered the segment at. The page holds every
// transition once and continues after the last.
func TestHistoryCursorPassesOverRepeats(t *testing.T) {
	_, r := openHistoryWriter(t, history.Options{})
	tr := func(off int64) history.Transition {
		p := history.Position{Segment: 1, Offset: off}
		return history.Transition{ID: p.String() + ".0", Position: p, Next: history.Position{Segment: 1, Offset: off + 0x40}}
	}
	a, b, c, d := tr(0x40), tr(0x80), tr(0xc0), tr(0x100)
	repeating := func(_ context.Context, from history.Position, _ history.Filter, fn func(history.Transition) bool) (history.Position, error) {
		for _, t := range []history.Transition{a, b, c, a, b, c, d} {
			if !fn(t) {
				return t.Next, nil
			}
		}
		return from, nil // the position the segment was entered at
	}
	ids := func(p historyPage) string {
		var out []string
		for _, t := range p.Transitions {
			out = append(out, t.ID)
		}
		return strings.Join(out, " ")
	}
	all := strings.Join([]string{a.ID, b.ID, c.ID, d.ID}, " ")
	page, err := historyPageFrom(context.Background(), r, repeating, a.Position, history.Filter{Flow: "a"}, 10)
	if err != nil || ids(page) != all || page.Next != d.Next || page.More {
		t.Errorf("page = %s, next %v, more %v, %v; want %s once, next %v", ids(page), page.Next, page.More, err, all, d.Next)
	}
	// Cut by the limit after the repeats: they do not count.
	page, err = historyPageFrom(context.Background(), r, repeating, a.Position, history.Filter{Flow: "a"}, 4)
	if err != nil || ids(page) != all || page.Next != d.Next || !page.More {
		t.Errorf("page of 4 = %s, next %v, more %v, %v; want %s, next %v, more", ids(page), page.Next, page.More, err, all, d.Next)
	}
	// From a cursor after c, a and b and c are passed over.
	page, err = historyPageFrom(context.Background(), r, repeating, c.Next, history.Filter{}, 10)
	if err != nil || ids(page) != d.ID || page.Next != d.Next {
		t.Errorf("page after c = %s, next %v, %v; want %s", ids(page), page.Next, err, d.ID)
	}
}

// TestHistoryCursorExpiresDuringTheScan: the segment of a checked cursor is
// dropped before Scan reads it.
func TestHistoryCursorExpiresDuringTheScan(t *testing.T) {
	w, r := openHistoryWriter(t, history.Options{})
	appendExecution(t, w, "orders")
	expired := func(_ context.Context, from history.Position, _ history.Filter, _ func(history.Transition) bool) (history.Position, error) {
		return from, history.ErrExpired
	}
	_, err := historyPageFrom(context.Background(), r, expired, history.Position{Segment: 1, Offset: 0x40}, history.Filter{}, 10)
	oldest, _ := r.Oldest()
	if e := cursorError(t, err); e.Status != http.StatusGone || e.Code != "expired" || e.Oldest == nil || *e.Oldest != oldest {
		t.Errorf("a cursor dropped during the scan = %+v, want 410 expired with oldest %v", e, oldest)
	}
}

// TestHistoryCursorBesideAWriter pages a filter while a writer appends: the
// index of the active segment then knows records that are not written yet.
// Every matching transition is seen once, in log order.
func TestHistoryCursorBesideAWriter(t *testing.T) {
	w, r := openHistoryWriter(t, history.Options{})
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			flow := "a"
			if i%3 == 2 {
				flow = "b"
			}
			w.Append(history.Entry{Flow: flow, Step: "in", Kind: "source", Link: -1, Status: history.StatusReceived, Time: time.Now()})
			time.Sleep(20 * time.Microsecond) // slow enough for the pages to reach the end of the log
		}
	}()
	f := history.Filter{Flow: "a"}
	var got []history.Transition
	after := "start"
	read := func() bool {
		page, err := historyPageAfter(context.Background(), r, after, f, 1000)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, page.Transitions...)
		after = page.Next.String()
		return page.More
	}
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		read()
	}
	close(stop)
	<-done
	for i := 0; read(); i++ {
		if i > 100000 {
			t.Fatal("paging does not end")
		}
	}
	want := scanIDs(t, r, f)
	ids := make([]string, len(got))
	for i, tr := range got {
		ids[i] = tr.ID
		if i > 0 && tr.Position.Before(got[i-1].Next) {
			t.Errorf("transition %s at %v follows %s, whose next is %v: repeated or out of order", tr.ID, tr.Position, got[i-1].ID, got[i-1].Next)
			break
		}
	}
	if len(want) < 100 || strings.Join(ids, " ") != strings.Join(want, " ") {
		t.Errorf("paged %d transitions beside the writer, want the %d of the log once, in order", len(ids), len(want))
	}
}

// TestHistoryCursorAcrossSealedSegments pages a filter over segments with
// their .dhi indexes, and pages cut by the limit exactly at a segment end.
func TestHistoryCursorAcrossSealedSegments(t *testing.T) {
	dir := t.TempDir()
	w, r := openHistoryWriterIn(t, dir, history.Options{SegmentBytes: 4 << 10, MaxBytes: 1 << 20})
	for i := 0; i < 40; i++ {
		appendExecution(t, w, "orders")
		appendExecution(t, w, "invoices")
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if idx, _ := filepath.Glob(filepath.Join(dir, "*.dhi")); len(idx) < 2 {
		t.Fatalf("%d .dhi indexes, want the sealed segments indexed", len(idx))
	}
	var every []history.Transition
	if _, err := r.Scan(context.Background(), history.Position{}, history.Filter{}, func(tr history.Transition) bool {
		every = append(every, tr)
		return true
	}); err != nil {
		t.Fatal(err)
	}
	// What the filter matches, decided here rather than by an index.
	var invoices []string
	for _, tr := range every {
		if tr.Flow == "invoices" {
			invoices = append(invoices, tr.ID)
		}
	}
	got, _ := pageAll(t, r, "start", history.Filter{Flow: "invoices"}, 3)
	if strings.Join(got, " ") != strings.Join(invoices, " ") {
		t.Errorf("filtered pages over sealed segments = %d transitions, want the %d invoices once, in order", len(got), len(invoices))
	}

	// A page cut by the limit exactly at the end of the first segment.
	first := every[0].Position.Segment
	for _, c := range []struct {
		name string
		f    history.Filter
		in   func(history.Transition) bool
	}{
		{"unfiltered", history.Filter{}, func(history.Transition) bool { return true }},
		{"filtered", history.Filter{Flow: "invoices"}, func(tr history.Transition) bool { return tr.Flow == "invoices" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			var want []string
			n := 0
			for _, tr := range every {
				if c.in(tr) {
					want = append(want, tr.ID)
					if tr.Position.Segment == first {
						n++
					}
				}
			}
			page, err := historyPageAfter(context.Background(), r, "start", c.f, n)
			if err != nil || len(page.Transitions) != n || !page.More || page.Transitions[n-1].Position.Segment != first {
				t.Fatalf("page of the %d of the first segment = %d transitions, more %v, %v", n, len(page.Transitions), page.More, err)
			}
			ids := make([]string, 0, len(want))
			for _, tr := range page.Transitions {
				ids = append(ids, tr.ID)
			}
			rest, err := historyPageAfter(context.Background(), r, page.Next.String(), c.f, 1000)
			if err != nil || len(rest.Transitions) == 0 || rest.Transitions[0].Position.Segment == first {
				t.Fatalf("page after the end of the first segment (%v) = %d transitions, %v; want the next segment", page.Next, len(rest.Transitions), err)
			}
			for _, tr := range rest.Transitions {
				ids = append(ids, tr.ID)
			}
			if strings.Join(ids, " ") != strings.Join(want, " ") {
				t.Errorf("the two pages = %d transitions, want the %d once, in order", len(ids), len(want))
			}
		})
	}
}

// TestHistoryCursorOfAHistoryWithoutRecords: a writer has a segment before
// it has a record, and a page answers a cursor in it, never the zero cursor,
// which would stand for whatever is oldest later. Only a directory without
// any segment answers the zero cursor.
func TestHistoryCursorOfAHistoryWithoutRecords(t *testing.T) {
	w, r := openHistoryWriter(t, history.Options{})
	for _, after := range []string{"start", "end"} {
		page, err := historyPageAfter(context.Background(), r, after, history.Filter{}, 10)
		if err != nil || len(page.Transitions) != 0 || page.More || page.Next.Segment != 1 {
			t.Errorf("after=%s without records = %+v, %v; want a cursor in segment 1", after, page, err)
		}
	}
	page, _ := historyPageAfter(context.Background(), r, "end", history.Filter{}, 10)
	ids := appendExecution(t, w, "orders")
	if got, _ := pageAll(t, r, page.Next.String(), history.Filter{}, 10); strings.Join(got, " ") != strings.Join(ids, " ") {
		t.Errorf("after the cursor of a history without records = %v, want %v", got, ids)
	}

	none, err := history.OpenReader(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, after := range []string{"start", "end"} {
		page, err := historyPageAfter(context.Background(), none, after, history.Filter{}, 10)
		if err != nil || len(page.Transitions) != 0 || page.More || !page.Next.IsZero() {
			t.Errorf("after=%s of a directory without segments = %+v, %v; want the zero cursor", after, page, err)
		}
	}
}
