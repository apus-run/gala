package mq_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/apus-run/gala/components/observe/adapters/oteltrace"
	"github.com/apus-run/gala/components/observe/examples/mq"
	"github.com/apus-run/gala/components/observe/tracing"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestPublishConsumePropagation(t *testing.T) {
	tr := newTraceRecorder()
	q := mq.New(1, mq.WithTracerProvider(tr), mq.WithPropagator(tr))

	ctx, root := tr.Tracer("test").Start(context.Background(), "request")
	if err := q.Publish(ctx, "orders", []byte("hi")); err != nil {
		t.Fatal(err)
	}
	root.End()

	var consumerTraceID string
	if err := q.Consume(context.Background(), func(ctx context.Context, _ mq.Message) error {
		consumerTraceID = tracing.TraceID(ctx)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pub, published := tr.SpanByName("publish orders")
	proc, consumed := tr.SpanByName("process orders")
	if !published || !consumed || proc.Parent().SpanID() != pub.SpanContext().SpanID() || consumerTraceID != pub.SpanContext().TraceID().String() {
		t.Fatalf("propagation broken: pub=%+v proc=%+v", pub, proc)
	}
}

func TestBatchConsumeLinksUpstreams(t *testing.T) {
	tr := newTraceRecorder()
	q := mq.New(3, mq.WithTracerProvider(tr), mq.WithPropagator(tr))
	for i := range 3 {
		ctx, root := tr.Tracer("test").Start(context.Background(), fmt.Sprint("request-", i))
		if err := q.Publish(ctx, "orders", nil); err != nil {
			t.Fatal(err)
		}
		root.End()
	}
	ctx, worker := tr.Tracer("worker").Start(t.Context(), "poll")
	defer worker.End()
	if err := q.ConsumeBatch(ctx, 3, func(context.Context, []mq.Message) error { return nil }); err != nil {
		t.Fatal(err)
	}
	published := make(map[trace.TraceID]trace.SpanID)
	for _, s := range tr.Ended() {
		if s.Name() == "publish orders" {
			published[s.SpanContext().TraceID()] = s.SpanContext().SpanID()
		}
	}
	batch, ok := tr.SpanByName("process batch")
	if !ok || batch.Parent().IsValid() || batch.SpanContext().TraceID().String() == worker.SpanContext().TraceID {
		t.Fatalf("batch should start its own trace: %+v", batch)
	}
	if len(published) != 3 || len(batch.Links()) != 3 {
		t.Fatalf("published spans = %v, links = %+v", published, batch.Links())
	}
	for _, link := range batch.Links() {
		sc := link.SpanContext
		if spanID, ok := published[sc.TraceID()]; !ok || spanID != sc.SpanID() || sc.TraceID() == batch.SpanContext().TraceID() {
			t.Fatalf("unexpected batch link %+v, remaining publishers: %v", sc, published)
		}
		delete(published, sc.TraceID())
	}
}

func TestQueueOperationsHonorCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		full, empty := mq.New(1), mq.New(1)
		stopped, stop := context.WithCancel(ctx)
		stop()
		if err := empty.Publish(stopped, "rejected", nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled publish: %v", err)
		}
		if err := full.Publish(ctx, "first", nil); err != nil {
			t.Fatal(err)
		}
		rejectDelivery := func(_ context.Context, m mq.Message) error {
			t.Errorf("canceled operation delivered message %q", m.Topic)
			return nil
		}
		publish, consume := make(chan error, 1), make(chan error, 1)
		go func() { publish <- full.Publish(ctx, "second", nil) }()
		go func() { consume <- empty.Consume(ctx, rejectDelivery) }()
		synctest.Wait()
		cancel()
		if err := <-publish; !errors.Is(err, context.Canceled) {
			t.Errorf("publish: %v", err)
		}
		if err := <-consume; !errors.Is(err, context.Canceled) {
			t.Errorf("consume: %v", err)
		}
		if err := full.Consume(ctx, rejectDelivery); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled consume took a message: %v", err)
		}
	})
}

func TestCanceledBatchReturnsAcquiredMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := mq.New(1)
		ctx, cancel := context.WithCancel(t.Context())
		handler := func(context.Context, []mq.Message) error {
			t.Error("handler ran for an incomplete or empty batch")
			return nil
		}
		if err := q.ConsumeBatch(ctx, 0, handler); err == nil {
			t.Fatal("accepted a zero-length batch")
		}
		if err := q.Publish(ctx, "orders", []byte("first")); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- q.ConsumeBatch(ctx, 2, handler)
		}()
		synctest.Wait()
		cancel()
		err := <-done
		var partial *mq.PartialBatchError
		if !errors.Is(err, context.Canceled) || !errors.As(err, &partial) ||
			len(partial.Messages) != 1 || string(partial.Messages[0].Body) != "first" {
			t.Fatalf("canceled batch = %#v", err)
		}
		if !strings.Contains(partial.Error(), "1 messages") || !strings.Contains(partial.Error(), context.Canceled.Error()) {
			t.Fatalf("partial batch diagnostic = %q", partial.Error())
		}
		if err := q.ConsumeBatch(ctx, 1, handler); !errors.Is(err, context.Canceled) || errors.As(err, &partial) {
			t.Fatalf("canceled before receiving any messages: %v", err)
		}
	})
}

type queueTracer struct {
	*oteltrace.TracerProvider
	oteltrace.Propagator
	*tracetest.SpanRecorder
}

func newTraceRecorder() queueTracer {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	return queueTracer{oteltrace.New(tp), oteltrace.NewPropagator(propagation.TraceContext{}), rec}
}

func (q queueTracer) SpanByName(name string) (sdktrace.ReadOnlySpan, bool) {
	for _, s := range q.Ended() {
		if s.Name() == name {
			return s, true
		}
	}
	return nil, false
}

type tenantKey struct{}

// 发布端从已认证请求的上下文读取租户，把它加入本次发布的 span。
type tenantProvider struct{ next tracing.TracerProvider }

func (p tenantProvider) Tracer(scope string) tracing.Tracer {
	return tenantTracer{p.next.Tracer(scope)}
}

func (p tenantProvider) SpanFromContext(ctx context.Context) (tracing.Span, bool) {
	if b, ok := p.next.(tracing.ContextBridge); ok {
		return b.SpanFromContext(ctx)
	}
	return nil, false
}

type tenantTracer struct{ next tracing.Tracer }

func (t tenantTracer) Start(ctx context.Context, name string, opts ...tracing.SpanOption) (context.Context, tracing.Span) {
	if id, ok := ctx.Value(tenantKey{}).(string); ok {
		opts = append(slices.Clip(opts), tracing.WithAttrs(slog.String("tenant.id", id)))
	}
	return t.next.Start(ctx, name, opts...)
}

func TestPublishWithTenant(t *testing.T) {
	rec := newTraceRecorder()
	tp := tenantProvider{next: rec}
	q := mq.New(1, mq.WithTracerProvider(tp), mq.WithPropagator(rec))
	ctx := context.WithValue(t.Context(), tenantKey{}, "acme")
	if err := q.Publish(ctx, "orders", []byte("A1")); err != nil {
		t.Fatal(err)
	}
	s, ok := rec.SpanByName("publish orders")
	if !ok {
		t.Fatal("missing publish span")
	}
	for _, a := range s.Attributes() {
		if a.Key == "tenant.id" && a.Value.AsString() == "acme" {
			return
		}
	}
	t.Fatalf("publish attributes = %v", s.Attributes())
}
