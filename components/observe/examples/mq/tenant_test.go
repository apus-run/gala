package mq_test

import (
	"context"
	"log/slog"
	"slices"
	"testing"

	"github.com/apus-run/gala/components/observe/examples/mq"
	"github.com/apus-run/gala/components/observe/tracing"
	"github.com/apus-run/gala/components/observe/tracing/tracingtest"
)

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
	rec := tracingtest.New()
	tp := tenantProvider{next: rec}
	tracingtest.Run(t, tp, nil)

	q := mq.New(1, mq.WithTracerProvider(tp), mq.WithPropagator(rec))
	ctx := context.WithValue(t.Context(), tenantKey{}, "acme")
	if err := q.Publish(ctx, "orders", []byte("A1")); err != nil {
		t.Fatal(err)
	}
	if s, ok := rec.SpanByName("publish orders"); !ok || s.Attrs["tenant.id"] != "acme" {
		t.Fatalf("publish span = %+v", s)
	}
}
