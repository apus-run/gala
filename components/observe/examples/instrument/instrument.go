// Package instrument 把 tracing 和 metrics 组合成"一次调用拿到 span + RED 指标"的帮助函数，
// 适合数据库、缓存、消息队列、RPC 客户端、后台任务等非 HTTP 场景。
//
// 订单仓储用这个示例组合两个独立的接口。
//
//	var dbOps = instrument.New("github.com/me/repo", "db.client.operation",
//		instrument.WithSpanKind(tracing.SpanKindClient),
//		instrument.WithLabels("db.collection.name"))
//
//	func (r *Repo) Get(ctx context.Context, id string) (u User, err error) {
//		ctx, op := dbOps.Start(ctx, "users.get",
//			slog.String("db.collection.name", "users"), // 声明过：进 span 也进指标
//			slog.String("user.id", id))                 // 未声明：只进 span（高基数也没问题）
//		defer func() { op.End(err) }()
//		...
//	}
//
// 产生的指标（以 Prometheus 为例）：
//
//	db_client_operation_duration_seconds{operation="users.get",error_type="",db_collection_name="users"}
//
// 一个直方图同时给出 Rate（_count）、Errors（error_type!=""）、Duration（_bucket），即 RED。
// 成功时不设置 error.type（OTel 语义约定）；Prometheus 把缺少的 label 显示为空串，查询写法不变。
package instrument

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/apus-run/gala/components/observe/metrics"
	"github.com/apus-run/gala/components/observe/tracing"
)

const (
	LabelOperation = "operation"
	LabelErrorType = "error.type"
)

type config struct {
	tp      tracing.TracerProvider
	mp      metrics.MeterProvider
	kind    tracing.SpanKind
	errType func(error) string
	labels  []string
	buckets []float64
}

type Option func(*config)

func WithTracerProvider(tp tracing.TracerProvider) Option {
	return func(c *config) {
		if tp != nil {
			c.tp = tp
		}
	}
}
func WithMeterProvider(mp metrics.MeterProvider) Option {
	return func(c *config) {
		if mp != nil {
			c.mp = mp
		}
	}
}
func WithSpanKind(k tracing.SpanKind) Option { return func(c *config) { c.kind = k } }

// WithErrorType 自定义错误分类，返回 "" 表示不算错误
// （例如 sql.ErrNoRows、缓存未命中）。默认 metrics.ErrorType。
func WithErrorType(f func(error) string) Option {
	return func(c *config) {
		if f != nil {
			c.errType = f
		}
	}
}

// WithLabels 声明额外的指标维度。Start 传入的属性中，只有这里声明过的会进入指标。
func WithLabels(keys ...string) Option {
	keys = slices.Clone(keys)
	return func(c *config) {
		for _, key := range keys {
			if !slices.Contains(c.labels, key) {
				c.labels = append(c.labels, key)
			}
		}
	}
}

// WithBuckets 设置耗时直方图分桶（秒）。默认使用后端的秒级默认分桶。
func WithBuckets(b ...float64) Option {
	b = slices.Clone(b)
	return func(c *config) { c.buckets = b }
}

// Operation 描述一类被观测的操作。创建一次（通常是包级变量），并发安全。
type Operation struct {
	tracer   tracing.Tracer
	duration metrics.Histogram
	kind     tracing.SpanKind
	errType  func(error) string
}

// New 创建 Operation。metricName 是指标名前缀，生成 "<metricName>.duration" 直方图（单位秒）。
// 不传 Provider 时跟随全局设置。
func New(scope, metricName string, opts ...Option) *Operation {
	c := config{
		tp:      tracing.GlobalTracerProvider(),
		mp:      metrics.GlobalMeterProvider(),
		errType: metrics.ErrorType,
		labels:  []string{LabelOperation, LabelErrorType},
	}
	for _, o := range opts {
		o(&c)
	}
	mopts := []metrics.Option{
		metrics.WithUnit("s"),
		metrics.WithDescription("Duration of " + metricName + "."),
		metrics.WithLabels(c.labels...),
	}
	if len(c.buckets) > 0 {
		mopts = append(mopts, metrics.WithBuckets(c.buckets...))
	}
	return &Operation{
		tracer:   c.tp.Tracer(scope),
		duration: c.mp.Meter(scope).Histogram(metricName+".duration", mopts...),
		kind:     c.kind,
		errType:  c.errType,
	}
}

// Op 是一次进行中的操作。它是值类型，Start 不会为它额外分配内存。
type Op struct {
	o     *Operation
	ctx   context.Context
	span  tracing.Span
	start time.Time
	attrs []slog.Attr
}

// Start 开始一次操作：创建 span，并记下开始时间。attrs 同时用作 span 属性和指标 label
// （指标只保留 WithLabels 声明过的）。必须调用 End。
func (o *Operation) Start(ctx context.Context, name string, attrs ...slog.Attr) (context.Context, Op) {
	// 为 End 保留本次属性。操作名和错误分类由本次调用的实际结果决定。
	labels := make([]slog.Attr, 0, len(attrs)+1)
	labels = append(labels, slog.String(LabelOperation, name))
	for _, a := range attrs {
		if a.Key != LabelOperation && a.Key != LabelErrorType {
			labels = append(labels, a)
		}
	}
	ctx, span := o.tracer.Start(ctx, name, tracing.WithSpanKind(o.kind), tracing.WithAttrs(labels[1:]...))
	return ctx, Op{o: o, ctx: ctx, span: span, start: time.Now(), attrs: labels}
}

// Span 返回本次操作的 span，用于追加事件或属性。
func (op Op) Span() tracing.Span { return op.span }

// End 结束操作：记录错误、结束 span、记录耗时。指标在 span 结束前记录，
// 所以 exemplar 能关联到这个 span。
func (op Op) End(err error) {
	labels := op.attrs
	errType := op.o.errType(err)
	if errType != "" {
		attr := slog.String(LabelErrorType, errType)
		op.span.RecordError(err)
		op.span.SetAttributes(attr)
		labels = append(slices.Clip(labels), attr)
	}
	op.o.duration.Record(op.ctx, time.Since(op.start).Seconds(), labels...)
	op.span.End()
}

// Do 在一次操作里执行 fn。fn panic 时记为错误后继续 panic。需要返回值时用闭包捕获。
func (o *Operation) Do(ctx context.Context, name string, fn func(context.Context) error, attrs ...slog.Attr) (err error) {
	ctx, op := o.Start(ctx, name, attrs...)
	defer func() {
		if v := recover(); v != nil {
			op.End(panicError{v})
			panic(v)
		}
		op.End(err)
	}()
	return fn(ctx)
}

// panicError 让 panic 在指标里归为 error.type="panic"。
type panicError struct{ v any }

func (e panicError) Error() string     { return fmt.Sprintf("panic: %v", e.v) }
func (e panicError) ErrorType() string { return "panic" }
