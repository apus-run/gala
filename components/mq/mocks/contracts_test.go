package mocks_test

import (
	"context"
	"errors"
	"testing"

	"go.uber.org/mock/gomock"

	"github.com/apus-run/gala/components/mq"
	"github.com/apus-run/gala/components/mq/mocks"
	"github.com/apus-run/gala/components/mq/registry"
)

func TestWorkerDispatchAndShutdown(t *testing.T) {
	ctrl := gomock.NewController(t)
	factory := mocks.NewMockFactory(ctrl)
	c := mocks.NewMockConsumer(ctrl)
	w := mocks.NewMockConsumerWorker(ctrl)
	cfg := mq.ConsumerConfig{Topic: "orders", ConsumerGroup: "billing"}
	msg := &mq.MessageExt{MsgID: "event-7"}
	retry := errors.New("retry")
	ctx := t.Context()
	var handler mq.ConsumerHandler
	gomock.InOrder(
		w.EXPECT().ConsumerCfg(ctx).Return(&cfg, nil),
		factory.EXPECT().NewConsumer(cfg).Return(c, nil),
		c.EXPECT().RegisterHandler(gomock.Any()).Do(func(h mq.ConsumerHandler) { handler = h }),
		c.EXPECT().Start().Return(nil),
		w.EXPECT().HandleMessage(ctx, msg).Return(retry),
		c.EXPECT().Close().Return(nil),
	)
	r := registry.NewConsumerRegistry(factory).Register([]mq.ConsumerWorker{w})
	if err := r.StartAll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := handler.HandleMessage(ctx, msg); !errors.Is(err, retry) {
		t.Fatalf("lost handler error: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryContract(t *testing.T) {
	ctrl := gomock.NewController(t)
	r := mocks.NewMockConsumerRegistry(ctrl)
	workers := []mq.ConsumerWorker{mocks.NewMockConsumerWorker(ctrl)}
	ctx := t.Context()
	gomock.InOrder(
		r.EXPECT().Register(workers).Return(r),
		r.EXPECT().StartAll(ctx).Return(context.Canceled),
		r.EXPECT().Close().Return(nil),
	)
	var service mq.ConsumerRegistry = r
	if err := service.Register(workers).StartAll(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("start: %v", err)
	}
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPublisherContract(t *testing.T) {
	ctrl := gomock.NewController(t)
	f := mocks.NewMockFactory(ctrl)
	p := mocks.NewMockProducer(ctrl)
	ctx := t.Context()
	cfg := mq.ProducerConfig{Addr: []string{"localhost:4150"}}
	msg := mq.NewMessage("orders", []byte("paid"))
	batch := []*mq.Message{msg, msg}
	receipt := mq.SendResponse{MessageID: "id-7", Offset: 42}
	failure := errors.New("broker unavailable")
	gomock.InOrder(
		f.EXPECT().NewProducer(cfg).Return(p, nil),
		p.EXPECT().Start().Return(nil),
		p.EXPECT().Send(ctx, msg).Return(receipt, nil),
		p.EXPECT().SendBatch(ctx, batch).Return(mq.SendResponse{}, failure),
		p.EXPECT().SendAsync(ctx, gomock.Any(), msg).DoAndReturn(func(c context.Context, cb mq.AsyncSendCallback, _ *mq.Message) error { cb(c, receipt, nil); return nil }),
		p.EXPECT().Close().Return(nil),
	)
	pub, err := f.NewProducer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := pub.Start(); err != nil {
		t.Fatal(err)
	}
	if got, err := pub.Send(ctx, msg); err != nil || got != receipt {
		t.Fatalf("send: %+v, %v", got, err)
	}
	if _, err := pub.SendBatch(ctx, batch); !errors.Is(err, failure) {
		t.Fatalf("batch: %v", err)
	}
	var delivered bool
	err = pub.SendAsync(ctx, func(c context.Context, got mq.SendResponse, err error) {
		delivered = c == ctx && got == receipt && err == nil
	}, msg)
	if err != nil || !delivered {
		t.Fatalf("callback: delivered=%t, err=%v", delivered, err)
	}
	if err := pub.Close(); err != nil {
		t.Fatal(err)
	}
}
