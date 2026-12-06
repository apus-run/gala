// Package otelmw connects workflows to OpenTelemetry traces and metrics.
package otelmw

import (
	"context"
	"errors"
	"maps"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const scopeName = "github.com/apus-run/gala/components/workflows/contrib/otelmw"

var _ workflows.MetadataPropagator = (*Propagator)(nil)

// ContextBridge 允许业务方复用同一套 Metadata 通道透传自定义跨天字段（如 tenant_id、actor_id）。
type ContextBridge struct {
	Key     string
	Extract func(ctx context.Context) (string, bool)
	Inject  func(ctx context.Context, val string) context.Context
}

// Instrumentation 统一封装 OpenTelemetry 的 Trace、Metrics 与跨天 MetadataPropagator。
type Instrumentation struct {
	tracer               trace.Tracer
	propagator           *Propagator
	linkMode             bool // true: 新根 Span + Span Link（推荐跨天长流程）；false: 直接挂为子 Span
	recordReplays        bool
	recordStepKeyMetrics bool
	advanceDur           metric.Float64Histogram
	stepDur              metric.Float64Histogram
	stepExecutions       metric.Int64Counter
	stepReplays          metric.Int64Counter
	wakeupErrors         metric.Int64Counter
}

type Option func(*config)

type config struct {
	tracerProvider       trace.TracerProvider
	meterProvider        metric.MeterProvider
	textMap              propagation.TextMapPropagator
	linkMode             bool
	recordReplays        bool
	recordStepKeyMetrics bool
	bridges              []ContextBridge
}

func WithTracerProvider(tp trace.TracerProvider) Option {
	return func(c *config) {
		if tp != nil {
			c.tracerProvider = tp
		}
	}
}

func WithMeterProvider(mp metric.MeterProvider) Option {
	return func(c *config) {
		if mp != nil {
			c.meterProvider = mp
		}
	}
}

func WithTextMapPropagator(p propagation.TextMapPropagator) Option {
	return func(c *config) {
		if p != nil {
			c.textMap = p
		}
	}
}

// WithLinkMode 控制 Advance Span 与原始 Start Trace 的关联方式（默认 true 使用 Span Link）。
func WithLinkMode(useLink bool) Option {
	return func(c *config) { c.linkMode = useLink }
}

// WithRecordReplayCounter 开启后将单独上报 workflow.step.replays 计数，用于观察重放命中率，
// 但绝不污染 workflow.step.duration 耗时直方图与 Trace Span。
func WithRecordReplayCounter(enable bool) Option {
	return func(c *config) { c.recordReplays = enable }
}

// WithStepKeyMetrics 控制是否在步骤指标中附带 workflow.step_key 标签（默认关闭，避免动态步骤键引发指标基数爆炸）。
// Trace Span 始终保留 workflow.step_key 属性。
func WithStepKeyMetrics(enable bool) Option {
	return func(c *config) { c.recordStepKeyMetrics = enable }
}

// WithContextBridges 注册附加跨天业务上下文字段（如 tenant_id），与 traceparent 一同持久化透传。
func WithContextBridges(bridges ...ContextBridge) Option {
	return func(c *config) { c.bridges = append(c.bridges, bridges...) }
}

func New(opts ...Option) (*Instrumentation, error) {
	cfg := config{
		tracerProvider: otel.GetTracerProvider(),
		meterProvider:  otel.GetMeterProvider(),
		textMap:        otel.GetTextMapPropagator(),
		linkMode:       true,
		recordReplays:  true,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	// 若全局未配置 TextMapPropagator，兜底启用标准 W3C TraceContext + Baggage
	if cfg.textMap == nil || len(cfg.textMap.Fields()) == 0 {
		cfg.textMap = propagation.NewCompositeTextMapPropagator(
			propagation.TraceContext{},
			propagation.Baggage{},
		)
	}

	meter := cfg.meterProvider.Meter(scopeName)
	advanceDur, err := meter.Float64Histogram(
		"workflow.advance.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Duration of a single workflow Advance execution cycle"),
	)
	if err != nil {
		return nil, err
	}
	stepDur, err := meter.Float64Histogram(
		"workflow.step.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Duration of real (non-replayed) workflow step executions"),
	)
	if err != nil {
		return nil, err
	}
	stepExecutions, err := meter.Int64Counter(
		"workflow.step.executions",
		metric.WithDescription("Count of real (non-replayed) workflow step executions"),
	)
	if err != nil {
		return nil, err
	}
	stepReplays, err := meter.Int64Counter(
		"workflow.step.replays",
		metric.WithDescription("Count of replayed workflow step cache hits"),
	)
	if err != nil {
		return nil, err
	}
	wakeupErrors, err := meter.Int64Counter(
		"workflow.wakeup.errors",
		metric.WithDescription("Count of failed workflow wakeup notifications"),
	)
	if err != nil {
		return nil, err
	}

	return &Instrumentation{
		tracer: cfg.tracerProvider.Tracer(scopeName),
		propagator: &Propagator{
			textMap: cfg.textMap,
			bridges: cfg.bridges,
		},
		linkMode:             cfg.linkMode,
		recordReplays:        cfg.recordReplays,
		recordStepKeyMetrics: cfg.recordStepKeyMetrics,
		advanceDur:           advanceDur,
		stepDur:              stepDur,
		stepExecutions:       stepExecutions,
		stepReplays:          stepReplays,
		wakeupErrors:         wakeupErrors,
	}, nil
}

// Notifier counts delivery failures for the notifier configured on a Client or Worker.
func (inst *Instrumentation) Notifier(inner workflows.Notifier) workflows.Notifier {
	if inner == nil {
		return nil
	}
	return workflows.NotifierFunc(func(ctx context.Context, wakeup workflows.Wakeup) error {
		err := inner.Notify(ctx, wakeup)
		if err != nil {
			inst.wakeupErrors.Add(ctx, 1, metric.WithAttributes(attribute.String("workflow.queue", wakeup.Queue)))
		}
		return err
	})
}

// Propagator 返回实现 workflows.MetadataPropagator 的跨天透传器（供 Client 与 Worker 共用）。
func (inst *Instrumentation) Propagator() *Propagator {
	return inst.propagator
}

// Propagator 负责在 Start 时提取 W3C traceparent/tracestate/baggage 写入 RunRecord.Metadata，
// 并在数小时/数天后的 Worker.Advance 唤醒时还原到执行上下文。
type Propagator struct {
	textMap propagation.TextMapPropagator
	bridges []ContextBridge
}

// Extract 在 Client.Start 时调用：从业务 ctx 提取链路与业务字段存入持久化 map。
// 注意 OTel 命名视角：向载体(carrier)写入字段在 OTel 中对应 textMap.Inject。
func (p *Propagator) Extract(ctx context.Context) map[string]string {
	carrier := propagation.MapCarrier{}
	p.textMap.Inject(ctx, carrier)

	for _, b := range p.bridges {
		if b.Key != "" && b.Extract != nil {
			if val, ok := b.Extract(ctx); ok {
				carrier[b.Key] = val
			}
		}
	}
	if len(carrier) == 0 {
		return nil
	}
	return maps.Clone(carrier)
}

// Inject 在 Worker.Advance 时调用：将持久化 map 还原回执行上下文。
// 注意 OTel 命名视角：从载体(carrier)读取字段到 ctx 在 OTel 中对应 textMap.Extract。
func (p *Propagator) Inject(ctx context.Context, meta map[string]string) context.Context {
	if len(meta) == 0 {
		return ctx
	}
	ctx = p.textMap.Extract(ctx, propagation.MapCarrier(meta))
	for _, b := range p.bridges {
		if b.Key != "" && b.Inject != nil {
			if val, ok := meta[b.Key]; ok {
				ctx = b.Inject(ctx, val)
			}
		}
	}
	return ctx
}

// RunMiddleware 为每轮 Worker.Advance 创建独立追踪 Span 并记录推进耗时与结果状态。
func (inst *Instrumentation) RunMiddleware() workflows.RunMiddleware {
	return func(next workflows.RunFunc) workflows.RunFunc {
		return func(ctx context.Context, rec workflows.RunRecord) ([]byte, error) {
			start := time.Now()
			baseAttrs := []attribute.KeyValue{
				attribute.String("workflow.name", rec.Definition.Name),
				attribute.Int64("workflow.version", int64(rec.Definition.Version)),
				attribute.String("workflow.queue", rec.Queue),
			}

			spanOpts := []trace.SpanStartOption{
				trace.WithSpanKind(trace.SpanKindConsumer),
				trace.WithAttributes(append(baseAttrs, attribute.String("workflow.run_id", string(rec.ID)))...),
			}

			// 跨天长流程最佳实践：以新根 Span 启动本次 Advance，通过 Span Link 关联原始 Start Trace
			if inst.linkMode {
				if remoteSC := trace.SpanContextFromContext(ctx); remoteSC.IsValid() {
					spanOpts = append(spanOpts,
						trace.WithNewRoot(),
						trace.WithLinks(trace.Link{SpanContext: remoteSC}),
					)
				}
			}

			spanCtx, span := inst.tracer.Start(ctx, "workflow.advance "+rec.Definition.Name, spanOpts...)
			defer span.End()

			out, err := next(spanCtx, rec)

			outcome := classifyRunOutcome(spanCtx, err)
			span.SetAttributes(attribute.String("workflow.outcome", outcome))
			if outcome == "error" {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
			}

			inst.advanceDur.Record(spanCtx, time.Since(start).Seconds(), metric.WithAttributes(
				append(baseAttrs, attribute.String("workflow.outcome", outcome))...,
			))
			return out, err
		}
	}
}

// StepMiddleware 严格过滤 Replayed == true 的重放命中噪音：
// 仅对真实执行的步骤创建 Span、统计延迟直方图与执行/失败指标。
func (inst *Instrumentation) StepMiddleware() workflows.StepMiddleware {
	return func(next workflows.StepFunc) workflows.StepFunc {
		return func(ctx context.Context, info workflows.StepInfo) (any, error) {
			// 重放命中：零 Span 分配，绝不计入真实耗时与失败率
			if info.Replayed {
				if inst.recordReplays {
					inst.stepReplays.Add(ctx, 1, metric.WithAttributes(
						attribute.String("workflow.name", info.Definition.Name),
						attribute.Int64("workflow.version", int64(info.Definition.Version)),
					))
				}
				return next(ctx, info)
			}

			start := time.Now()
			metricAttrs := []attribute.KeyValue{
				attribute.String("workflow.name", info.Definition.Name),
				attribute.Int64("workflow.version", int64(info.Definition.Version)),
			}
			if inst.recordStepKeyMetrics {
				metricAttrs = append(metricAttrs, attribute.String("workflow.step_key", info.StepKey))
			}

			spanCtx, span := inst.tracer.Start(ctx, "workflow.step "+info.StepKey,
				trace.WithSpanKind(trace.SpanKindInternal),
				trace.WithAttributes(
					attribute.String("workflow.name", info.Definition.Name),
					attribute.Int64("workflow.version", int64(info.Definition.Version)),
					attribute.String("workflow.run_id", string(info.RunID)),
					attribute.String("workflow.step_key", info.StepKey),
					attribute.Int("workflow.attempt", info.Attempt),
				),
			)
			defer span.End()

			val, err := next(spanCtx, info)

			outcome := classifyStepOutcome(spanCtx, err)
			span.SetAttributes(attribute.String("workflow.step.outcome", outcome))
			if err != nil && outcome != "lease_lost" {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
			}

			finalMetricAttrs := append(metricAttrs, attribute.String("workflow.outcome", outcome))
			inst.stepDur.Record(spanCtx, time.Since(start).Seconds(), metric.WithAttributes(finalMetricAttrs...))
			inst.stepExecutions.Add(spanCtx, 1, metric.WithAttributes(finalMetricAttrs...))
			return val, err
		}
	}
}

func classifyRunOutcome(ctx context.Context, err error) string {
	switch {
	case err == nil:
		return "completed"
	case workflows.IsSuspended(err):
		return "suspended"
	case errors.Is(err, workflows.ErrLeaseLost) || errors.Is(context.Cause(ctx), workflows.ErrLeaseLost):
		return "lease_lost"
	default:
		return "error"
	}
}

func classifyStepOutcome(ctx context.Context, err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, workflows.ErrLeaseLost) || errors.Is(context.Cause(ctx), workflows.ErrLeaseLost):
		return "lease_lost"
	case workflows.IsFatal(err):
		return "fatal"
	default:
		return "retryable_error"
	}
}
