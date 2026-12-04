package engine

import (
	"context"
	"fmt"
	"testing"
	"time"

	"dif/message"
	stepdef "dif/steps/definition"
)

// sleeper is an action that sleeps for the duration its body names, such as "20ms".
func sleeper() actionFn {
	return func(ctx context.Context, m message.Message) (message.Message, error) {
		d, err := time.ParseDuration(m[message.Body].(string))
		if err != nil {
			return nil, err
		}
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return m, nil
	}
}

// settled waits until r has finished n messages and has none in flight, so
// every counter of the last message is updated.
func settled(t *testing.T, r *Runner, n int64) FlowStatus {
	t.Helper()
	eventually(t, func() bool { s := r.Status(); return s.Completed+s.Failed == n && s.InFlight == 0 })
	return r.Status()
}

// recent reports whether tm lies between before and now.
func recent(tm, before time.Time) bool {
	return !tm.IsZero() && !tm.Before(before) && !tm.After(time.Now())
}

func TestStatsOfCompletedMessage(t *testing.T) {
	r := started(t, makeConcurrencyFlow("timed", 1, nil, sleeper()), nil)
	before := time.Now()
	must(t, r.Send(message.New("2ms")))
	s := settled(t, r, 1)
	if s.Completed != 1 || s.Failed != 0 || !recent(s.LastCompleted, before) || !s.LastFailed.IsZero() {
		t.Errorf("status = %+v, want 1 completed, a recent LastCompleted and no LastFailed", s)
	}
	if s.LastDurationNanos <= 0 || s.MaxDurationNanos < s.LastDurationNanos || s.DurationNanos != s.LastDurationNanos {
		t.Errorf("durations = total %d, max %d, last %d; want last > 0, max >= last, total = last", s.DurationNanos, s.MaxDurationNanos, s.LastDurationNanos)
	}
}

func TestStatsOfFailedMessage(t *testing.T) {
	r := started(t, flow(nil), nil)
	before := time.Now()
	must(t, r.Send(message.New("fail")))
	s := settled(t, r, 1)
	if s.Failed != 1 || s.Completed != 0 || !recent(s.LastFailed, before) || !s.LastCompleted.IsZero() {
		t.Errorf("status = %+v, want 1 failed, a recent LastFailed and no LastCompleted", s)
	}
	if s.MaxDurationNanos != s.LastDurationNanos || s.DurationNanos != s.LastDurationNanos {
		t.Errorf("durations = total %d, max %d, last %d; want a failed message counted too", s.DurationNanos, s.MaxDurationNanos, s.LastDurationNanos)
	}
}

func TestStatsOfMessageHandledByErrorRoute(t *testing.T) {
	r, _ := exchanges(t, true)
	before := time.Now()
	must(t, r.Send(message.New("fail")))
	s := settled(t, r, 1)
	if s.Completed != 1 || s.Failed != 0 || !recent(s.LastCompleted, before) || !s.LastFailed.IsZero() {
		t.Errorf("status = %+v, want the handled message counted as completed", s)
	}
}

func TestStatsMaxAndLastDuration(t *testing.T) {
	r := started(t, makeConcurrencyFlow("timed", 1, nil, sleeper()), nil)
	rec := newRecorder(stepdef.EventExchangeCompleted)
	r.SetObserver(rec)
	var durations []time.Duration
	for i, body := range []string{"1ms", "40ms", "5ms"} {
		must(t, r.Send(message.New(body)))
		durations = append(durations, rec.next(t).Duration)
		settled(t, r, int64(i+1))
	}
	s := r.Status()
	if s.MaxDurationNanos != durations[1].Nanoseconds() || s.MaxDurationNanos < (40*time.Millisecond).Nanoseconds() {
		t.Errorf("max = %d, want the 40ms message's %d", s.MaxDurationNanos, durations[1].Nanoseconds())
	}
	if s.LastDurationNanos != durations[2].Nanoseconds() {
		t.Errorf("last = %d, want the most recent message's %d", s.LastDurationNanos, durations[2].Nanoseconds())
	}
	if total := durations[0] + durations[1] + durations[2]; s.DurationNanos != total.Nanoseconds() {
		t.Errorf("total = %d, want %d", s.DurationNanos, total.Nanoseconds())
	}
}

func TestResetStats(t *testing.T) {
	r := started(t, makeConcurrencyFlow("timed", 1, nil, sleeper()), nil)
	must(t, r.Send(message.New("2ms")))
	must(t, r.Send(message.New("bad")))
	before := settled(t, r, 2)

	r.ResetStats()
	s := r.Status()
	if s.Completed != 0 || s.Failed != 0 || s.DurationNanos != 0 || s.MaxDurationNanos != 0 || s.LastDurationNanos != 0 ||
		!s.LastCompleted.IsZero() || !s.LastFailed.IsZero() {
		t.Errorf("status after reset = %+v, want every counter and time zero", s)
	}
	if s.State != Started || !s.Since.Equal(before.Since) || s.Since.IsZero() {
		t.Errorf("state = %s since %v, want %s since %v: a reset leaves the lifecycle alone", s.State, s.Since, before.State, before.Since)
	}

	must(t, r.Send(message.New("2ms")))
	s = settled(t, r, 1)
	if s.Completed != 1 || s.LastCompleted.IsZero() || !s.LastFailed.IsZero() || s.LastDurationNanos <= 0 {
		t.Errorf("status = %+v, want the counting to go on after a reset", s)
	}
}

func TestResetStatsWithMessageInFlight(t *testing.T) {
	release := make(chan struct{})
	r := started(t, makeConcurrencyFlow("held", 1, nil, gate{release: release}), nil)
	must(t, r.Send(message.New("x")))
	eventually(t, func() bool { return r.Status().InFlight == 1 })

	r.ResetStats()
	if s := r.Status(); s.InFlight != 1 {
		t.Errorf("in flight after reset = %d, want 1: a reset leaves messages in progress alone", s.InFlight)
	}
	close(release)
	s := settled(t, r, 1)
	if s.InFlight != 0 || s.Completed != 1 || s.LastCompleted.IsZero() {
		t.Errorf("status = %+v, want the message counted once it finished and nothing in flight", s)
	}
}

func TestStatsOfConcurrentMessages(t *testing.T) {
	const workers, n = 4, 40
	r := started(t, makeConcurrencyFlow("pool", workers, nil, sleeper()), nil)
	rec := newRecorder(stepdef.EventExchangeCompleted, stepdef.EventExchangeFailed)
	r.SetObserver(rec)
	for i := range n {
		body := fmt.Sprintf("%dms", i%7)
		if i%5 == 0 {
			body = "bad" // fails: not a duration
		}
		must(t, r.Send(message.New(body)))
	}
	var maxDuration, total time.Duration
	for range n {
		d := rec.next(t).Duration
		maxDuration, total = max(maxDuration, d), total+d
	}
	s := settled(t, r, n)
	if s.Completed != n-n/5 || s.Failed != n/5 || s.InFlight != 0 {
		t.Errorf("status = %+v, want %d completed, %d failed, none in flight", s, n-n/5, n/5)
	}
	if s.MaxDurationNanos != maxDuration.Nanoseconds() || s.DurationNanos != total.Nanoseconds() {
		t.Errorf("max = %d, total = %d; want %d and %d, what the messages took", s.MaxDurationNanos, s.DurationNanos, maxDuration.Nanoseconds(), total.Nanoseconds())
	}
}
