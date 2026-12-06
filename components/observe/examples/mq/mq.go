// Package mq 是一个只需要 tracing 的插件示例：只 import tracing，不知道 metrics 的存在。
//
// 演示非 HTTP 场景下的链路传播：
//   - 单条消费：从消息头恢复上游链路，消费 span 是发布 span 的子 span。
//   - 批量消费：一个 span 处理多条消息，用 Link 关联每条消息的上游（OTel 消息语义约定的做法）。
package mq

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/apus-run/gala/components/observe/tracing"
)

const scope = "github.com/apus-run/gala/components/observe/examples/mq"

type Message struct {
	Topic   string
	Headers map[string]string
	Body    []byte
}

type Queue struct {
	ch     chan Message
	tracer tracing.Tracer
	prop   tracing.Propagator
}

type Option func(*Queue)

func WithTracerProvider(tp tracing.TracerProvider) Option {
	return func(q *Queue) {
		if tp != nil {
			q.tracer = tp.Tracer(scope)
		}
	}
}
func WithPropagator(p tracing.Propagator) Option {
	return func(q *Queue) {
		if p != nil {
			q.prop = p
		}
	}
}

func New(size int, opts ...Option) *Queue {
	q := &Queue{
		ch:     make(chan Message, size),
		tracer: tracing.GetTracer(scope),
		prop:   tracing.GlobalPropagator(),
	}
	for _, o := range opts {
		o(q)
	}
	return q
}

func (q *Queue) Publish(ctx context.Context, topic string, body []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, span := q.tracer.Start(ctx, "publish "+topic,
		tracing.WithSpanKind(tracing.SpanKindProducer),
		tracing.WithAttrs(slog.String("messaging.destination.name", topic)))
	defer span.End()

	h := tracing.MapCarrier{}
	q.prop.Inject(ctx, h)
	select {
	case q.ch <- Message{Topic: topic, Headers: h, Body: body}:
		return nil
	case <-ctx.Done():
		span.RecordError(ctx.Err())
		return ctx.Err()
	}
}

func (q *Queue) receive(ctx context.Context) (Message, error) {
	if err := ctx.Err(); err != nil {
		return Message{}, err
	}
	select {
	case msg := <-q.ch:
		return msg, nil
	case <-ctx.Done():
		return Message{}, ctx.Err()
	}
}

// Consume 取出一条消息，在恢复出的链路下执行 fn。
func (q *Queue) Consume(ctx context.Context, fn func(context.Context, Message) error) error {
	msg, err := q.receive(ctx)
	if err != nil {
		return err
	}
	ctx = q.prop.Extract(ctx, tracing.MapCarrier(msg.Headers))
	return tracing.Do(ctx, q.tracer, "process "+msg.Topic, func(ctx context.Context) error {
		return fn(ctx, msg)
	}, tracing.WithSpanKind(tracing.SpanKindConsumer))
}

// PartialBatchError 在等待完整批次被取消时把已取出的消息交还给调用方。
type PartialBatchError struct {
	Messages []Message
	Err      error
}

func (e *PartialBatchError) Error() string {
	return fmt.Sprintf("batch interrupted after %d messages: %v", len(e.Messages), e.Err)
}

func (e *PartialBatchError) Unwrap() error { return e.Err }

// ConsumeBatch 取出 n 条消息一起处理。批量 span 是新的根，并 Link 到每条消息的上游。
// 等待期间取消时不调用 fn，调用方可以通过 PartialBatchError 取回尚未处理的消息。
func (q *Queue) ConsumeBatch(ctx context.Context, n int, fn func(context.Context, []Message) error) error {
	if n <= 0 {
		return errors.New("batch size must be positive")
	}
	msgs := make([]Message, 0, n)
	links := make([]tracing.Link, 0, n)
	for range n {
		msg, err := q.receive(ctx)
		if err != nil {
			if len(msgs) > 0 {
				return &PartialBatchError{Messages: msgs, Err: err}
			}
			return err
		}
		msgs = append(msgs, msg)
		upstream := q.prop.Extract(context.Background(), tracing.MapCarrier(msg.Headers))
		links = append(links, tracing.LinkFromContext(upstream, slog.String("messaging.destination.name", msg.Topic)))
	}
	return tracing.Do(ctx, q.tracer, "process batch", func(ctx context.Context) error {
		return fn(ctx, msgs)
	},
		tracing.WithSpanKind(tracing.SpanKindConsumer),
		tracing.WithNewRoot(),
		tracing.WithLinks(links...),
		tracing.WithAttrs(slog.Int("messaging.batch.message_count", n)),
	)
}
