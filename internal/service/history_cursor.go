package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"dif/internal/history"
)

// historyPageDefault is how many transitions a page of /history?after= holds
// when the query does not say; historyMax is the most.
const historyPageDefault = 100

// historyPage is a page of the cursor mode of /history: the transitions
// after the cursor, in log order, and the cursor to continue at. More is true
// when the page was cut by its limit or by the deadline (ask again at once),
// false when the scan reached the end of the log (wait before asking again).
type historyPage struct {
	Transitions []history.Transition `json:"transitions"`
	Next        history.Position     `json:"next"`
	More        bool                 `json:"more"`
}

// historyCursorError is an error of the cursor mode, answered as JSON.
// Oldest is set for an expired cursor: where to continue.
type historyCursorError struct {
	Status int               `json:"-"`
	Code   string            `json:"error"`
	Detail string            `json:"detail"`
	Oldest *history.Position `json:"oldest,omitempty"`
}

func (e *historyCursorError) Error() string { return e.Code + ": " + e.Detail }

func historyInvalid(detail string) error {
	return &historyCursorError{Status: http.StatusBadRequest, Code: "invalid", Detail: detail}
}

// historyFilterOf reads the filters of /history from its query: message,
// correlation, flow, step, status (comma-separated) and since. Both modes use
// it. It never sets Changes, so what a transition changed is never read.
func historyFilterOf(q url.Values, now time.Time) (history.Filter, error) {
	f := history.Filter{MessageID: q.Get("message"), CorrelationID: q.Get("correlation"), Flow: q.Get("flow"), Step: q.Get("step")}
	if v := q.Get("status"); v != "" {
		f.Status = strings.Split(v, ",")
	}
	if v := q.Get("since"); v != "" {
		since, err := history.ParseSince(v, now)
		if err != nil {
			return history.Filter{}, errors.New("since must be a duration such as 15m or an RFC 3339 time")
		}
		f.Since = since
	}
	return f, nil
}

// serveHistoryCursor answers GET /history?after=<cursor>: a page of the
// transitions after the cursor that match the filters, with the cursor to
// continue at. after is a cursor (the next of a page, or the position or
// next of a transition), start (the oldest retained record) or end (only
// what is written from now on); limit is how many, 100 by default and at
// most 1000. Errors are JSON, {"error": code, "detail": text}.
func (s *Service) serveHistoryCursor(w http.ResponseWriter, r *http.Request, reader *history.Reader) {
	if reader == nil {
		writeHistoryCursorError(w, &historyCursorError{Status: http.StatusNotFound, Code: "no-history",
			Detail: "the service keeps no message history (channels.history)"})
		return
	}
	q := r.URL.Query()
	if q.Has("last") {
		writeHistoryCursorError(w, historyInvalid("last and after cannot be combined; use limit"))
		return
	}
	f, err := historyFilterOf(q, time.Now())
	if err != nil {
		writeHistoryCursorError(w, historyInvalid(err.Error()))
		return
	}
	limit := historyPageDefault
	if q.Has("limit") {
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n < 1 || n > historyMax {
			writeHistoryCursorError(w, historyInvalid(fmt.Sprintf("limit must be a number between 1 and %d", historyMax)))
			return
		}
		limit = n
	}
	ctx, cancel := context.WithTimeout(r.Context(), historyDeadline)
	defer cancel()
	page, err := historyPageAfter(ctx, reader, q.Get("after"), f, limit)
	if err != nil {
		writeHistoryCursorError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(page)
}

// historyPageAfter reads a page of at most limit transitions that match f,
// after the cursor after, in log order. Its errors are *historyCursorError.
func historyPageAfter(ctx context.Context, r *history.Reader, after string, f history.Filter, limit int) (historyPage, error) {
	from, err := historyCursor(r, after)
	if err != nil {
		return historyPage{}, err
	}
	return historyPageFrom(ctx, r, r.Scan, from, f, limit)
}

// historyScan is Reader.Scan.
type historyScan func(ctx context.Context, from history.Position, f history.Filter, fn func(history.Transition) bool) (history.Position, error)

// historyPageFrom reads a page with scan from the position from, which is
// checked already.
//
// A filtered Scan can deliver a transition twice: the index of the active
// segment knows records the writer has not written yet, and when it reaches
// one the scan starts that segment again from where it entered it. A
// stopped scan of an index also returns that entry position. So the page
// passes over any transition before the furthest next it delivered, and its
// next is never before that: every transition once, in log order.
func historyPageFrom(ctx context.Context, r *history.Reader, scan historyScan, from history.Position, f history.Filter, limit int) (historyPage, error) {
	f.Changes = false // a page never holds what a transition changed
	page := historyPage{Transitions: []history.Transition{}}
	furthest := from
	next, err := scan(ctx, from, f, func(t history.Transition) bool {
		if t.Position.Before(furthest) {
			return true // delivered already
		}
		page.Transitions = append(page.Transitions, t)
		furthest = t.Next
		return len(page.Transitions) < limit
	})
	if next.Before(furthest) {
		next = furthest
	}
	switch {
	case err == nil:
		page.Next, page.More = next, len(page.Transitions) >= limit
		return page, nil
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
		base := from
		if base.IsZero() {
			if base, err = r.Oldest(); err != nil {
				return historyPage{}, historyReadError()
			}
		}
		if len(page.Transitions) == 0 && !base.Before(next) {
			return historyPage{}, &historyCursorError{Status: http.StatusGatewayTimeout, Code: "timeout",
				Detail: "the history could not be read in time; narrow the search or ask again"}
		}
		page.Next, page.More = next, true
		return page, nil
	case errors.Is(err, history.ErrExpired):
		return historyPage{}, historyExpired(r)
	default:
		return historyPage{}, historyReadError()
	}
}

// historyCursor resolves the after of a query to a position to scan from.
func historyCursor(r *history.Reader, after string) (history.Position, error) {
	switch after {
	case "start":
		return history.Position{}, nil
	case "end":
		p, err := r.End()
		if err != nil {
			return history.Position{}, historyReadError()
		}
		return p, nil
	case "":
		return history.Position{}, historyInvalid("after must be a cursor, start or end")
	}
	p, err := history.ParsePosition(after)
	if err != nil {
		return history.Position{}, historyInvalid("after must be a cursor, start or end")
	}
	switch err := r.CheckPosition(p); {
	case err == nil:
		return p, nil
	case errors.Is(err, history.ErrExpired):
		return history.Position{}, historyExpired(r)
	case errors.Is(err, history.ErrNotFound):
		return history.Position{}, &historyCursorError{Status: http.StatusBadRequest, Code: "unknown-cursor",
			Detail: "the cursor is not a position of this history; start again at start or end"}
	default:
		return history.Position{}, historyReadError()
	}
}

// historyExpired is the answer to a cursor older than the retained history,
// with the position of the oldest retained record to continue at.
func historyExpired(r *history.Reader) error {
	oldest, err := r.Oldest()
	if err != nil {
		return historyReadError()
	}
	return &historyCursorError{Status: http.StatusGone, Code: "expired", Oldest: &oldest,
		Detail: "the cursor is older than the retained history; continue at oldest: the transitions between were dropped"}
}

func historyReadError() error {
	return &historyCursorError{Status: http.StatusInternalServerError, Code: "read", Detail: "the history could not be read"}
}

func writeHistoryCursorError(w http.ResponseWriter, err error) {
	var e *historyCursorError
	if !errors.As(err, &e) {
		e = historyReadError().(*historyCursorError)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(e.Status)
	json.NewEncoder(w).Encode(e)
}
