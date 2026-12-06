package main

import (
	"context"
	"errors"
	"log/slog"

	"github.com/apus-run/gala/components/observe/examples/http/order"
	"github.com/apus-run/gala/components/observe/examples/instrument"
	"github.com/apus-run/gala/components/observe/metrics"
	"github.com/apus-run/gala/components/observe/tracing"
)

type observedRepo struct {
	next order.Repo
	ops  *instrument.Operation
}

func observeRepo(next order.Repo, tp tracing.TracerProvider, mp metrics.MeterProvider) order.Repo {
	ops := instrument.New("github.com/apus-run/gala/components/observe/examples/http/order", "order.repo.operation",
		instrument.WithTracerProvider(tp),
		instrument.WithMeterProvider(mp),
		instrument.WithErrorType(classify),
	)
	return &observedRepo{next: next, ops: ops}
}

// classify 把业务错误映射成低基数、可读的 error.type。
func classify(err error) string {
	if errors.Is(err, order.ErrNotFound) {
		return "not_found"
	}
	return metrics.ErrorType(err)
}

func (r *observedRepo) Get(ctx context.Context, id string) (o order.Order, err error) {
	// 高基数的 id 只进 span：没有用 WithLabels 声明，指标会自动丢弃它
	ctx, op := r.ops.Start(ctx, "OrderRepo.Get", slog.String("order.id", id))
	defer func() { op.End(err) }()
	return r.next.Get(ctx, id)
}

func (r *observedRepo) Save(ctx context.Context, o order.Order) (err error) {
	ctx, op := r.ops.Start(ctx, "OrderRepo.Save", slog.String("order.id", o.ID))
	defer func() { op.End(err) }()
	if op.Span().IsRecording() {
		op.Span().SetAttributes(slog.Float64("order.amount", o.Amount))
	}
	return r.next.Save(ctx, o)
}
