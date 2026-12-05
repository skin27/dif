package channels

import (
	"errors"
	"testing"

	"dif/message"
)

// queueStatus returns the status of queue name in r.
func queueStatus(t *testing.T, r *Runtime, name string) QueueStatus {
	t.Helper()
	for _, s := range r.Snapshot().Queues {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no queue %s", name)
	return QueueStatus{}
}

func TestPermanentFailureIsNotRedelivered(t *testing.T) {
	tests := []struct {
		name       string
		deadLetter string // "" for the default jobs.DLQ
		permanent  bool
		deliveries int    // deliveries before the message leaves jobs
		parked     bool   // it is parked in jobs rather than moved
		dlq        string // where it ends when moved
	}{
		{"permanent goes to the dead-letter queue at once", "", true, 1, false, "jobs.DLQ"},
		{"permanent is parked at once in its own dead-letter queue", "jobs", true, 1, true, ""},
		{"transient is redelivered up to maxDeliveries", "", false, 3, false, "jobs.DLQ"},
		{"transient is parked after maxDeliveries", "jobs", false, 3, true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := diskConfig(t.TempDir())
			c.Queues["jobs"] = QueueConfig{Durable: true, Capacity: 2, MaxDeliveries: 3, RetryDelayMS: 1, DeadLetter: tt.deadLetter}
			r := openTest(t, c)
			q := r.Queue("jobs")
			enqueue(t, q, "original")
			cause := errors.New("body is not JSON")
			for n := 1; n <= tt.deliveries; n++ {
				e := take(t, q)
				if e.Attempts != n {
					t.Fatalf("delivery %d: attempts = %d", n, e.Attempts)
				}
				var err error
				if tt.permanent {
					err = q.CompletePermanent(e.ID, cause)
				} else {
					err = q.Complete(e.ID, cause)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if s := queueStatus(t, r, "jobs"); s.Waiting != 0 || s.InFlight != 0 || s.Redeliveries != uint64(tt.deliveries-1) {
				t.Fatalf("jobs after %d deliveries: %+v, want nothing to deliver", tt.deliveries, s)
			}

			// The journal says the same after a restart.
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			r = openTest(t, c)
			if s := queueStatus(t, r, "jobs"); s.Waiting != 0 || s.InFlight != 0 || s.Parked != map[bool]int{true: 1}[tt.parked] {
				t.Fatalf("jobs after a restart: %+v", s)
			}
			if tt.parked {
				return
			}
			e := take(t, r.Queue(tt.dlq))
			if e.Message[message.Body] != "original" || e.Message["error.message"] != "body is not JSON" || e.Message["error.queue"] != "jobs" {
				t.Fatalf("dead letter = %v", e.Message)
			}
		})
	}
}

func TestPermanentFailureWithAFullDeadLetterQueueRetainsOriginal(t *testing.T) {
	c := diskConfig(t.TempDir())
	c.Queues["jobs"] = QueueConfig{Durable: true, Capacity: 2, MaxDeliveries: 5, DeadLetter: "dead"}
	c.Queues["dead"] = QueueConfig{Durable: true, Capacity: 1, DeadLetter: "dead"}
	r := openTest(t, c)
	enqueue(t, r.Queue("dead"), "existing")
	enqueue(t, r.Queue("jobs"), "kept")
	e := take(t, r.Queue("jobs"))
	if err := r.Queue("jobs").CompletePermanent(e.ID, errors.New("bad")); err == nil {
		t.Fatal("full DLQ accepted")
	}
	r.Close()
	r = openTest(t, c)
	if e := take(t, r.Queue("jobs")); e.Message[message.Body] != "kept" {
		t.Fatal(e)
	}
}

func TestCompletePermanentWithoutErrorAcknowledges(t *testing.T) {
	r := openTest(t, diskConfig(t.TempDir()))
	q := r.Queue("jobs")
	enqueue(t, q, "done")
	if err := q.CompletePermanent(take(t, q).ID, nil); err != nil {
		t.Fatal(err)
	}
	if q.Depth() != 0 || r.Queue("jobs.DLQ").Depth() != 0 {
		t.Fatal("a delivery that did not fail was kept")
	}
}
