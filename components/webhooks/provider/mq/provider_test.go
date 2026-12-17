package mq_test

import (
	"context"
	"errors"
	"testing"
	"time"

	broker "github.com/apus-run/gala/components/mq"
	"github.com/apus-run/gala/components/webhooks/provider/mq"
)

type noDelay struct {
	broker.Producer
	sent []*broker.Message
}

func (n *noDelay) Send(ctx context.Context, m *broker.Message) (broker.SendResponse, error) {
	n.sent = append(n.sent, m)
	if m.DeferDuration > 0 {
		return broker.SendResponse{}, broker.ErrUnsupported
	}
	return broker.SendResponse{}, nil
}

type consumer struct {
	broker.Consumer
	h broker.ConsumerHandler
}

func (c *consumer) RegisterHandler(h broker.ConsumerHandler) { c.h = h }

func TestNoDelayedMessageSupport(t *testing.T) {
	p, c := new(noDelay), new(consumer)
	q, err := mq.New(p, c, "hooks")
	if err != nil {
		t.Fatal(err)
	}
	var got string
	if err = q.Subscribe(func(_ context.Context, id string) { got = id }); err != nil {
		t.Fatal(err)
	}
	if err = q.Push(t.Context(), "only-id", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if len(p.sent) != 2 || p.sent[1].DeferDuration != 0 || string(p.sent[1].Body) != "only-id" {
		t.Fatal("missing immediate fallback")
	}
	if err = c.h.HandleMessage(t.Context(), &broker.MessageExt{Message: *p.sent[1]}); err != nil || got != "only-id" {
		t.Fatal(err)
	}
}

func TestIgnoreInvalidHints(t *testing.T) {
	p, c := new(noDelay), new(consumer)
	q, err := mq.New(p, c, "hooks")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Subscribe(func(_ context.Context, id string) {
		t.Errorf("unexpected callback for %q", id)
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := q.Push(ctx, "id", time.Time{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled push: %v", err)
	}
	if err := q.Push(t.Context(), "", time.Time{}); err != nil || len(p.sent) != 0 {
		t.Fatalf("push sent %d invalid hints, err = %v", len(p.sent), err)
	}
	for _, tc := range []struct {
		ctx context.Context
		msg *broker.MessageExt
	}{
		{t.Context(), nil},
		{t.Context(), &broker.MessageExt{Topic: "hooks"}},
		{t.Context(), &broker.MessageExt{Topic: "other", Body: []byte("id")}},
		{ctx, &broker.MessageExt{Topic: "hooks", Body: []byte("id")}},
	} {
		if err := c.h.HandleMessage(tc.ctx, tc.msg); err != nil {
			t.Errorf("unexpected redelivery: %v", err)
		}
	}
}
