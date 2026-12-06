package mq_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/apus-run/gala/components/mq"
	"github.com/apus-run/gala/pkg/scope"
)

type handlerFunc func(context.Context, *mq.MessageExt) error

func (fn handlerFunc) HandleMessage(ctx context.Context, msg *mq.MessageExt) error {
	return fn(ctx, msg)
}

func TestWithScopeStartsFreshUnitForRedelivery(t *testing.T) {
	type valueKey struct{}
	parent, cancel := context.WithTimeout(scope.New(t.Context()), time.Hour)
	defer cancel()
	scope.Store(parent, valueKey{}, "parent")
	msg := new(mq.MessageExt)
	retry := errors.New("retry")
	var deliveries []context.Context
	handler := mq.WithScope(handlerFunc(func(ctx context.Context, got *mq.MessageExt) error {
		if got != msg {
			t.Fatal("handler received a different message")
		}
		if _, ok := scope.Load[string](ctx, valueKey{}); ok {
			t.Fatal("delivery inherited a cached value")
		}
		deadline, ok := ctx.Deadline()
		want, _ := parent.Deadline()
		if !ok || !deadline.Equal(want) {
			t.Fatal("delivery lost its parent deadline")
		}
		deliveries = append(deliveries, ctx)
		if len(deliveries) == 1 {
			scope.Store(ctx, valueKey{}, "first")
			return retry
		}
		scope.Store(ctx, valueKey{}, "second")
		return nil
	}))
	if err := handler.HandleMessage(parent, msg); err != retry {
		t.Fatalf("first delivery returned %v, want retry", err)
	}
	if err := handler.HandleMessage(parent, msg); err != nil {
		t.Fatalf("redelivery returned %v", err)
	}
	if len(deliveries) != 2 {
		t.Fatalf("handler called %d times, want 2", len(deliveries))
	}
	cancel()
	units := []context.Context{parent, deliveries[0], deliveries[1]}
	for i, want := range []string{"parent", "first", "second"} {
		ctx := units[i]
		if got, ok := scope.Load[string](ctx, valueKey{}); !ok || got != want || ctx.Err() != context.Canceled {
			t.Fatalf("unit %d: value %q, present %t, error %v", i, got, ok, ctx.Err())
		}
	}
}

func TestWithScopePreservesNilHandler(t *testing.T) {
	if mq.WithScope(nil) != nil {
		t.Fatal("nil handler was wrapped")
	}
}
