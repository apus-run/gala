package registry

import (
	"context"
	"errors"
	"testing"

	"github.com/apus-run/gala/components/mq"
)

func TestIncompleteRegistry(t *testing.T) {
	if err := NewConsumerRegistry(nil).StartAll(t.Context()); err == nil {
		t.Fatal("accepted nil factory")
	}
	r := NewConsumerRegistry(testFactory{}).Register([]mq.ConsumerWorker{nil})
	if err := r.StartAll(t.Context()); err == nil {
		t.Fatal("accepted nil worker")
	}
}

func TestStartupCancellationBoundaries(t *testing.T) {
	for _, stage := range []string{"configure", "create", "between workers"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var created, started, closed int
			worker := testWorker{cfg: func(context.Context) (*mq.ConsumerConfig, error) {
				if stage == "configure" {
					cancel()
				}
				return &mq.ConsumerConfig{Topic: "orders"}, nil
			}}
			f := testFactory{create: func(mq.ConsumerConfig) (mq.Consumer, error) {
				created++
				if stage == "create" {
					cancel()
				}
				return &testConsumer{
					start: func() error { started++; cancel(); return nil },
					close: func() error { closed++; return nil },
				}, nil
			}}
			r := NewConsumerRegistry(f).Register([]mq.ConsumerWorker{worker, worker})
			if err := r.StartAll(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("StartAll: %v", err)
			}
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			wantCreated, wantStarted := 1, 0
			if stage == "configure" {
				wantCreated = 0
			}
			if stage == "between workers" {
				wantStarted = 1
			}
			if created != wantCreated || started != wantStarted || closed != created {
				t.Fatalf("created=%d started=%d closed=%d", created, started, closed)
			}
		})
	}
}
