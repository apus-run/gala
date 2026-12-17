// Package mq transports webhook wake-ups over a Gala MQ topic.
// The application starts and stops both the producer and consumer.
package mq

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	broker "github.com/apus-run/gala/components/mq"
	"github.com/apus-run/gala/components/webhooks"
	"github.com/apus-run/gala/pkg/lang/value"
)

// Provider borrows a dedicated consumer and a producer for the same topic.
type Provider struct {
	producer   broker.Producer
	consumer   broker.Consumer
	topic      string
	mu         sync.Mutex
	subscribed bool
}

var _ webhooks.Provider = (*Provider)(nil)

// New does not start consumption. Subscribe before calling consumer.Start.
func New(producer broker.Producer, consumer broker.Consumer, topic string) (*Provider, error) {
	if value.IsNil(producer) || value.IsNil(consumer) || strings.TrimSpace(topic) == "" {
		return nil, errors.New("mq: producer, consumer and topic required")
	}
	return &Provider{producer: producer, consumer: consumer, topic: topic}, nil
}

// Push sends only the ID. Brokers without delay support get an early hint.
func (p *Provider) Push(ctx context.Context, id string, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id == "" {
		return nil
	}
	delay := max(0, time.Until(at))
	_, err := p.producer.Send(ctx, broker.NewDeferMessage(p.topic, delay, []byte(id)))
	if delay > 0 && errors.Is(err, broker.ErrUnsupported) {
		_, err = p.producer.Send(ctx, broker.NewMessage(p.topic, []byte(id)))
	}
	return err
}

// Subscribe registers exactly one consumer handler.
func (p *Provider) Subscribe(h webhooks.Handler) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.subscribed {
		return webhooks.ErrAlreadySubscribed
	}
	if h == nil {
		return errors.New("mq: nil handler")
	}
	p.consumer.RegisterHandler(handler{topic: p.topic, consume: h})
	p.subscribed = true
	return nil
}

type handler struct {
	topic   string
	consume webhooks.Handler
}

// A wake-up is expendable. Acknowledge it even if the callback fails. The
// durable sweep, not broker redelivery, owns recovery.
func (h handler) HandleMessage(ctx context.Context, m *broker.MessageExt) error {
	if m == nil || m.Topic != h.topic || len(m.Body) == 0 || ctx.Err() != nil {
		return nil
	}
	defer func() { _ = recover() }()
	h.consume(ctx, string(m.Body))
	return nil
}
