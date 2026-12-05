package impl

import (
	"context"
	"errors"
	"testing"
	"time"

	"dif/engine"
	flowdef "dif/flows/definition"
	"dif/internal/channels"
	"dif/message"
	stepdef "dif/steps/definition"
)

// failingStep fails every message with err and counts the deliveries.
type failingStep struct {
	err        error
	deliveries chan struct{} // gets a signal for every delivery
}

func (s failingStep) Process(context.Context, message.Message) (message.Message, error) {
	s.deliveries <- struct{}{}
	return nil, s.err
}

func TestDurableQueueSourceDoesNotRedeliverAPermanentFailure(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		deliveries int // before the message reaches the dead-letter queue
	}{
		{"permanent", stepdef.Permanent(errors.New("body is not JSON")), 1},
		{"transient", errors.New("connection refused"), 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := asyncChannels(t, channels.Config{Directory: t.TempDir(), Queues: map[string]channels.QueueConfig{
				"jobs": {Durable: true, MaxDeliveries: 3, RetryDelayMS: 1},
			}})
			src := asyncProcessor(t, r, stepdef.Source, "queue:jobs", nil)
			step := failingStep{err: tt.err, deliveries: make(chan struct{}, 10)}
			results := make(chan error, 10)
			f := &flowdef.Flow{ID: "consumer", Source: &flowdef.Node{ID: "source", Kind: flowdef.Source, Processor: src,
				Next: []*flowdef.Node{{ID: "fail", Kind: flowdef.Action, Processor: step}}}}
			runner := engine.NewRunner(f, func(_ *engine.Result, err error) { results <- err })
			if err := runner.StartContext(context.Background()); err != nil {
				t.Fatal(err)
			}
			defer runner.Stop()

			if err := r.queue("jobs").core.Enqueue(context.Background(), channels.Entry{Message: message.New("work")}, channels.Policy{}); err != nil {
				t.Fatal(err)
			}
			for n := 1; n <= tt.deliveries; n++ {
				select {
				case <-step.deliveries:
				case <-time.After(5 * time.Second):
					t.Fatalf("delivery %d did not arrive", n)
				}
				if err := <-results; !errors.Is(err, tt.err) { // after the queue settled the delivery
					t.Fatalf("delivery %d: flow error = %v", n, err)
				}
			}
			// Settled into the dead-letter queue: nothing is left to deliver.
			if got := r.queue("jobs").core.Depth(); got != 0 {
				t.Errorf("jobs holds %d messages after %d deliveries, want 0", got, tt.deliveries)
			}
			if got := r.queue("jobs.DLQ").core.Depth(); got != 1 {
				t.Errorf("jobs.DLQ holds %d messages, want 1", got)
			}
			select {
			case <-step.deliveries:
				t.Errorf("delivered again after %d deliveries", tt.deliveries)
			default:
			}
		})
	}
}
