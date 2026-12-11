package mq_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apus-run/gala/components/mq"
	galamq "github.com/apus-run/gala/plugins/transport/mq"
	"github.com/apus-run/gala/server"
	"github.com/apus-run/gala/server/middleware"
)

type orderEvent struct {
	OrderID string `json:"order_id"`
	Amount  int64  `json:"amount"`
}

type stubCodec struct {
	name string
	val  string
}

func (c stubCodec) Marshal(any) ([]byte, error) { return []byte(c.val), nil }
func (c stubCodec) Unmarshal(_ []byte, v any) error {
	if ptr, ok := v.(*orderEvent); ok {
		ptr.OrderID = c.val
		return nil
	}
	return errors.New("unsupported type")
}
func (c stubCodec) Name() string { return c.name }

func TestRegisterSubscriberTypedJSONAndValidation(t *testing.T) {
	if err := galamq.RegisterSubscriber[orderEvent](nil, mq.ConsumerConfig{Topic: "t"}, func(context.Context, *mq.MessageExt, *orderEvent) error { return nil }); !errors.Is(err, galamq.ErrNilServer) {
		t.Fatalf("nil server err = %v, want ErrNilServer", err)
	}

	factory := newFakeFactory()
	srv := galamq.NewServer(galamq.WithFactory(factory))

	if err := galamq.RegisterSubscriber[orderEvent](srv, mq.ConsumerConfig{Topic: "t"}, nil); !errors.Is(err, galamq.ErrNilHandler) {
		t.Fatalf("nil handler err = %v, want ErrNilHandler", err)
	}

	srvBadCodec := galamq.NewServer(galamq.WithFactory(factory), galamq.WithCodecName("nonexistent"))
	if err := galamq.RegisterSubscriber[orderEvent](srvBadCodec, mq.ConsumerConfig{Topic: "t"}, func(context.Context, *mq.MessageExt, *orderEvent) error { return nil }); !errors.Is(err, galamq.ErrNilCodec) {
		t.Fatalf("unknown codec err = %v, want ErrNilCodec", err)
	}

	srvNoFactory := galamq.NewServer()
	if err := galamq.RegisterSubscriber[orderEvent](srvNoFactory, mq.ConsumerConfig{Topic: "t"}, func(context.Context, *mq.MessageExt, *orderEvent) error { return nil }); !errors.Is(err, galamq.ErrMissingFactory) {
		t.Fatalf("missing factory err = %v, want ErrMissingFactory", err)
	}

	if err := galamq.RegisterSubscriber[orderEvent](srv, mq.ConsumerConfig{}, func(context.Context, *mq.MessageExt, *orderEvent) error { return nil }); !errors.Is(err, galamq.ErrEmptySubscription) {
		t.Fatalf("empty topic err = %v, want ErrEmptySubscription", err)
	}

	var gotEvent *orderEvent
	var gotMsgID string
	err := galamq.RegisterSubscriber[orderEvent](
		srv,
		mq.ConsumerConfig{Topic: "orders.created", ConsumerGroup: "billing"},
		func(_ context.Context, msg *mq.MessageExt, evt *orderEvent) error {
			gotEvent = evt
			gotMsgID = msg.MsgID
			return nil
		},
	)
	if err != nil {
		t.Fatalf("RegisterSubscriber error = %v", err)
	}

	stop := startServerAsync(t, srv)
	defer stop()

	c := factory.lastConsumer()
	if err := c.deliver(context.Background(), nil); !errors.Is(err, galamq.ErrNilMessage) {
		t.Fatalf("nil msg err = %v, want ErrNilMessage", err)
	}
	if err := c.deliver(context.Background(), &mq.MessageExt{Message: mq.Message{Topic: "orders.created", Body: []byte("{bad-json")}}); err == nil || !strings.Contains(err.Error(), "unmarshal") {
		t.Fatalf("invalid json err = %v, want unmarshal error", err)
	}

	msg := &mq.MessageExt{
		Message: mq.Message{
			Topic: "orders.created",
			Body:  []byte(`{"order_id":"ord-1","amount":99}`),
		},
		MsgID: "m-1",
	}
	if err := c.deliver(context.Background(), msg); err != nil {
		t.Fatalf("deliver error = %v", err)
	}
	if gotEvent == nil || gotEvent.OrderID != "ord-1" || gotEvent.Amount != 99 || gotMsgID != "m-1" {
		t.Fatalf("unexpected decoded event: %+v msgID=%q", gotEvent, gotMsgID)
	}
}

func TestCodecOverrides(t *testing.T) {
	factory := newFakeFactory()
	srv := galamq.NewServer(
		nil,
		galamq.WithFactory(factory),
		galamq.WithCodec(nil),
		galamq.WithCodec(stubCodec{name: "global", val: "from-global"}),
	)

	var globalGot, subGot string
	if err := galamq.RegisterSubscriber[orderEvent](
		srv,
		mq.ConsumerConfig{Topic: "t1"},
		func(_ context.Context, _ *mq.MessageExt, evt *orderEvent) error {
			globalGot = evt.OrderID
			return nil
		},
		nil,
		galamq.WithSubCodec(nil),
	); err != nil {
		t.Fatalf("register t1: %v", err)
	}

	if err := galamq.RegisterSubscriber[orderEvent](
		srv,
		mq.ConsumerConfig{Topic: "t2"},
		func(_ context.Context, _ *mq.MessageExt, evt *orderEvent) error {
			subGot = evt.OrderID
			return nil
		},
		galamq.WithSubCodec(stubCodec{name: "sub", val: "from-sub"}),
	); err != nil {
		t.Fatalf("register t2: %v", err)
	}

	stop := startServerAsync(t, srv)
	defer stop()

	if err := factory.byTopic("t1").deliver(context.Background(), &mq.MessageExt{Message: mq.Message{Topic: "t1"}}); err != nil {
		t.Fatalf("deliver t1: %v", err)
	}
	if err := factory.byTopic("t2").deliver(context.Background(), &mq.MessageExt{Message: mq.Message{Topic: "t2"}}); err != nil {
		t.Fatalf("deliver t2: %v", err)
	}
	if globalGot != "from-global" || subGot != "from-sub" {
		t.Fatalf("got global=%q sub=%q, want from-global/from-sub", globalGot, subGot)
	}
}

func TestWithScopeDefaultAndDisabled(t *testing.T) {
	t.Run("enabled by default creates fresh scope per delivery", func(t *testing.T) {
		factory := newFakeFactory()
		srv := galamq.NewServer(
			galamq.WithFactory(factory),
			galamq.WithMetadataHeaders(),
		)

		var seen []context.Context
		if err := galamq.RegisterSubscriber[orderEvent](
			srv,
			mq.ConsumerConfig{Topic: "scoped"},
			func(ctx context.Context, _ *mq.MessageExt, _ *orderEvent) error {
				seen = append(seen, ctx)
				return nil
			},
		); err != nil {
			t.Fatal(err)
		}

		stop := startServerAsync(t, srv)
		defer stop()

		base := context.Background()
		c := factory.lastConsumer()
		msg := &mq.MessageExt{Message: mq.Message{Topic: "scoped", Body: []byte(`{"order_id":"1"}`)}}
		if err := c.deliver(base, msg); err != nil {
			t.Fatal(err)
		}
		if err := c.deliver(base, msg); err != nil {
			t.Fatal(err)
		}
		if len(seen) != 2 || seen[0] == base || seen[1] == base || seen[0] == seen[1] {
			t.Fatalf("expected distinct scoped contexts per delivery")
		}
	})

	t.Run("disabled via WithDisableScope passes parent context directly", func(t *testing.T) {
		factory := newFakeFactory()
		srv := galamq.NewServer(
			galamq.WithFactory(factory),
			galamq.WithMetadataHeaders(),
			galamq.WithDisableScope(true),
		)

		var got context.Context
		if err := galamq.RegisterSubscriber[orderEvent](
			srv,
			mq.ConsumerConfig{Topic: "unscoped"},
			func(ctx context.Context, _ *mq.MessageExt, _ *orderEvent) error {
				got = ctx
				return nil
			},
		); err != nil {
			t.Fatal(err)
		}

		stop := startServerAsync(t, srv)
		defer stop()

		base := context.Background()
		msg := &mq.MessageExt{Message: mq.Message{Topic: "unscoped", Body: []byte(`{"order_id":"1"}`)}}
		if err := factory.lastConsumer().deliver(base, msg); err != nil {
			t.Fatal(err)
		}
		if got != base {
			t.Fatal("expected original context when WithDisableScope(true) and metadata disabled")
		}
	})
}

func TestMetadataHeadersExtraction(t *testing.T) {
	t.Run("default headers case-insensitive extraction", func(t *testing.T) {
		factory := newFakeFactory()
		srv := galamq.NewServer(galamq.WithFactory(factory))

		var traceID, userID string
		if err := galamq.RegisterSubscriber[orderEvent](
			srv,
			mq.ConsumerConfig{Topic: "meta"},
			func(ctx context.Context, _ *mq.MessageExt, _ *orderEvent) error {
				traceID = server.GetTraceID(ctx)
				userID = server.GetUserID(ctx)
				return nil
			},
		); err != nil {
			t.Fatal(err)
		}

		stop := startServerAsync(t, srv)
		defer stop()

		msg := &mq.MessageExt{
			Message: mq.Message{
				Topic: "meta",
				Body:  []byte(`{"order_id":"1"}`),
				Properties: map[string]string{
					"X-App-Trace-Id": "trace-abc",
					"x-app-user-id":  "user-7",
				},
			},
		}
		if err := factory.lastConsumer().deliver(context.Background(), msg); err != nil {
			t.Fatal(err)
		}
		if traceID != "trace-abc" || userID != "user-7" {
			t.Fatalf("metadata = (trace=%q user=%q), want trace-abc/user-7", traceID, userID)
		}
	})

	t.Run("disabled with empty WithMetadataHeaders", func(t *testing.T) {
		factory := newFakeFactory()
		srv := galamq.NewServer(galamq.WithFactory(factory), galamq.WithMetadataHeaders())

		var traceID string
		if err := galamq.RegisterSubscriber[orderEvent](
			srv,
			mq.ConsumerConfig{Topic: "meta-off"},
			func(ctx context.Context, _ *mq.MessageExt, _ *orderEvent) error {
				traceID = server.GetTraceID(ctx)
				return nil
			},
		); err != nil {
			t.Fatal(err)
		}

		stop := startServerAsync(t, srv)
		defer stop()

		msg := &mq.MessageExt{
			Message: mq.Message{
				Topic:      "meta-off",
				Body:       []byte(`{"order_id":"1"}`),
				Properties: map[string]string{"x-app-trace-id": "trace-abc"},
			},
		}
		if err := factory.lastConsumer().deliver(context.Background(), msg); err != nil {
			t.Fatal(err)
		}
		if traceID != "" {
			t.Fatalf("traceID = %q, want empty", traceID)
		}
	})
}

func TestMiddlewaresOrderContextAndShortCircuit(t *testing.T) {
	factory := newFakeFactory()
	var order []string
	var handlerUser string
	errBlocked := errors.New("blocked")
	block := false

	s1 := func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			order = append(order, "s1-before")
			ctx = server.WithUserID(ctx, "mw-user")
			resp, err := next(ctx, req)
			order = append(order, "s1-after")
			return resp, err
		}
	}
	sub1 := func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			order = append(order, "sub1-before")
			if block {
				return nil, errBlocked
			}
			resp, err := next(ctx, req)
			order = append(order, "sub1-after")
			return resp, err
		}
	}

	srv := galamq.NewServer(
		galamq.WithFactory(factory),
		galamq.WithMiddlewares(nil, s1),
	)
	if err := galamq.RegisterSubscriber[orderEvent](
		srv,
		mq.ConsumerConfig{Topic: "mw"},
		func(ctx context.Context, _ *mq.MessageExt, _ *orderEvent) error {
			order = append(order, "handler")
			handlerUser = server.GetUserID(ctx)
			return nil
		},
		galamq.WithSubMiddlewares(nil, sub1),
	); err != nil {
		t.Fatal(err)
	}

	stop := startServerAsync(t, srv)
	defer stop()

	msg := &mq.MessageExt{Message: mq.Message{Topic: "mw", Body: []byte(`{"order_id":"1"}`)}}
	if err := factory.lastConsumer().deliver(context.Background(), msg); err != nil {
		t.Fatalf("deliver error = %v", err)
	}
	want := []string{"s1-before", "sub1-before", "handler", "sub1-after", "s1-after"}
	if !slices.Equal(order, want) || handlerUser != "mw-user" {
		t.Fatalf("order=%v user=%q, want %v / mw-user", order, handlerUser, want)
	}

	order = order[:0]
	block = true
	if err := factory.lastConsumer().deliver(context.Background(), msg); !errors.Is(err, errBlocked) {
		t.Fatalf("short-circuit err = %v, want errBlocked", err)
	}
	if slices.Contains(order, "handler") {
		t.Fatalf("handler ran despite middleware short-circuit: %v", order)
	}
}

func TestRegisterHandlerAndDefaultConfigMerge(t *testing.T) {
	factory := newFakeFactory()
	srv := galamq.NewServer(
		galamq.WithFactory(factory),
		galamq.WithDefaultConfig(mq.ConsumerConfig{
			Addr:                 []string{"127.0.0.1:9092"},
			Topic:                "default-topic",
			ConsumerGroup:        "default-group",
			Orderly:              true,
			TagExpression:        "tagA",
			ConsumeGoroutineNums: 4,
			ConsumeTimeout:       5 * time.Second,
		}),
	)

	var gotOpID string
	opHandler := mq.OperationHandler{
		Handle: func(_ context.Context, _ *mq.MessageExt, op mq.Operation) error {
			gotOpID = op.ID
			return nil
		},
	}

	if err := srv.RegisterHandler(mq.ConsumerConfig{}, opHandler); err != nil {
		t.Fatalf("RegisterHandler error = %v", err)
	}

	stop := startServerAsync(t, srv)
	defer stop()

	c := factory.lastConsumer()
	if !slices.Equal(c.cfg.Addr, []string{"127.0.0.1:9092"}) ||
		c.cfg.Topic != "default-topic" ||
		c.cfg.ConsumerGroup != "default-group" ||
		!c.cfg.Orderly ||
		c.cfg.TagExpression != "tagA" ||
		c.cfg.ConsumeGoroutineNums != 4 ||
		c.cfg.ConsumeTimeout != 5*time.Second {
		t.Fatalf("merged config mismatch: %+v", c.cfg)
	}

	msg := &mq.MessageExt{
		Message: mq.Message{
			Topic:      "default-topic",
			Properties: map[string]string{mq.OperationIDProperty: "op-99"},
		},
	}
	if err := c.deliver(context.Background(), msg); err != nil {
		t.Fatalf("deliver error = %v", err)
	}
	if gotOpID != "op-99" {
		t.Fatalf("gotOpID = %q, want op-99", gotOpID)
	}
}

func TestRegisterConsumerSubscriberAndSubCodecName(t *testing.T) {
	if err := galamq.RegisterConsumerSubscriber[orderEvent](nil, "k", &fakeConsumer{}, func(context.Context, *mq.MessageExt, *orderEvent) error { return nil }); !errors.Is(err, galamq.ErrNilServer) {
		t.Fatalf("nil server err = %v, want ErrNilServer", err)
	}

	srv := galamq.NewServer(galamq.WithCodec(stubCodec{name: "global", val: "from-global"}))
	c1 := &fakeConsumer{name: "direct-json", cfg: mq.ConsumerConfig{Topic: "direct-json"}}
	c2 := &fakeConsumer{name: "direct-sub-codec", cfg: mq.ConsumerConfig{Topic: "direct-sub-codec"}}

	if err := galamq.RegisterConsumerSubscriber[orderEvent](srv, "bad-codec", c1, func(context.Context, *mq.MessageExt, *orderEvent) error { return nil }, galamq.WithSubCodecName("nonexistent")); !errors.Is(err, galamq.ErrNilCodec) {
		t.Fatalf("unknown sub codec name err = %v, want ErrNilCodec", err)
	}

	var got1, got2 string
	if err := galamq.RegisterConsumerSubscriber[orderEvent](
		srv,
		"c1",
		c1,
		func(_ context.Context, _ *mq.MessageExt, evt *orderEvent) error {
			got1 = evt.OrderID
			return nil
		},
		galamq.WithSubCodecName(" JSON "),
	); err != nil {
		t.Fatalf("RegisterConsumerSubscriber c1: %v", err)
	}

	if err := galamq.RegisterConsumerSubscriber[orderEvent](
		srv,
		"c2",
		c2,
		func(_ context.Context, _ *mq.MessageExt, evt *orderEvent) error {
			got2 = evt.OrderID
			return nil
		},
		galamq.WithSubCodecName("json"),
		galamq.WithSubCodec(stubCodec{name: "override", val: "from-override"}),
	); err != nil {
		t.Fatalf("RegisterConsumerSubscriber c2: %v", err)
	}

	stop := startServerAsync(t, srv)
	defer stop()

	if err := c1.deliver(context.Background(), &mq.MessageExt{Message: mq.Message{Topic: "direct-json", Body: []byte(`{"order_id":"ord-json"}`)}}); err != nil {
		t.Fatalf("deliver c1: %v", err)
	}
	if err := c2.deliver(context.Background(), &mq.MessageExt{Message: mq.Message{Topic: "direct-sub-codec", Body: []byte(`ignored`)}}); err != nil {
		t.Fatalf("deliver c2: %v", err)
	}
	if got1 != "ord-json" || got2 != "from-override" {
		t.Fatalf("got1=%q got2=%q, want ord-json/from-override", got1, got2)
	}
}
