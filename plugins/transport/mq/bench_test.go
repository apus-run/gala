package mq_test

import (
	"context"
	"testing"

	"github.com/apus-run/gala/components/mq"
	galamq "github.com/apus-run/gala/plugins/transport/mq"
	"github.com/apus-run/gala/server/middleware"
)

func BenchmarkTypedDispatch_Plain(b *testing.B) {
	factory := newFakeFactory()
	srv := galamq.NewServer(
		galamq.WithFactory(factory),
		galamq.WithMetadataHeaders(),
	)
	_ = galamq.RegisterSubscriber[orderEvent](
		srv,
		mq.ConsumerConfig{Topic: "orders"},
		func(context.Context, *mq.MessageExt, *orderEvent) error { return nil },
	)

	go func() { _ = srv.Start(context.Background()) }()
	<-srv.Ready()
	defer func() { _ = srv.Close() }()

	c := factory.lastConsumer()
	ctx := context.Background()
	msg := &mq.MessageExt{
		Message: mq.Message{
			Topic: "orders",
			Body:  []byte(`{"order_id":"ord-1","amount":42}`),
		},
	}

	b.ReportAllocs()
	for b.Loop() {
		_ = c.deliver(ctx, msg)
	}
}

func BenchmarkTypedDispatch_WithMiddlewareAndMetadata(b *testing.B) {
	noopMW := func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			return next(ctx, req)
		}
	}
	factory := newFakeFactory()
	srv := galamq.NewServer(
		galamq.WithFactory(factory),
		galamq.WithMiddlewares(noopMW, noopMW),
	)
	_ = galamq.RegisterSubscriber[orderEvent](
		srv,
		mq.ConsumerConfig{Topic: "orders"},
		func(context.Context, *mq.MessageExt, *orderEvent) error { return nil },
	)

	go func() { _ = srv.Start(context.Background()) }()
	<-srv.Ready()
	defer func() { _ = srv.Close() }()

	c := factory.lastConsumer()
	ctx := context.Background()
	msg := &mq.MessageExt{
		Message: mq.Message{
			Topic: "orders",
			Body:  []byte(`{"order_id":"ord-1","amount":42}`),
			Properties: map[string]string{
				"x-app-trace-id":  "trace-123",
				"x-app-user-id":   "user-456",
				"x-app-color-tag": "canary",
			},
		},
	}

	b.ReportAllocs()
	for b.Loop() {
		_ = c.deliver(ctx, msg)
	}
}
