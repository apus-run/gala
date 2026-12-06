// Package otelmetric 用 OpenTelemetry Go 实现 metrics 接口（MeterProvider）。
//
// 只依赖 OTel 的 metric API；SDK、Reader、exporter 由 main 创建后传进来。
// OTel SDK 的高级功能都在 main 里配置，组件代码不用改：
//
//   - View：改名、改分桶、丢弃 label、换成指数直方图
//     sdkmetric.WithView(sdkmetric.NewView(
//     sdkmetric.Instrument{Name: "http.server.request.duration"},
//     sdkmetric.Stream{Aggregation: sdkmetric.AggregationBase2ExponentialHistogram{MaxSize: 160, MaxScale: 20}}))
//   - Exemplar：SDK 自动从 ctx 读取当前 span（oteltrace 创建的 span 在 OTel ctx 里）
//   - Temporality（delta/cumulative）、多 Reader、Resource：在 Reader / Exporter 上配置
//
// 不依赖 tracing 接口。
package otelmetric

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/apus-run/gala/components/observe/metrics"
)

// MeterProvider 适配 OTel 的 metric.MeterProvider。
type MeterProvider struct{ mp metric.MeterProvider }

var _ metrics.MeterProvider = (*MeterProvider)(nil)

// New 的参数为 nil 时使用 otel 全局 MeterProvider。
func New(mp metric.MeterProvider) *MeterProvider {
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	return &MeterProvider{mp: mp}
}

func (p *MeterProvider) Meter(scope string) metrics.Meter { return meter{p.mp.Meter(scope)} }

type meter struct{ m metric.Meter }

var noop = metrics.NoopMeterProvider().Meter("")

func (m meter) Counter(name string, opts ...metrics.Option) metrics.Counter {
	cfg := metrics.NewConfig(opts...)
	c, err := m.m.Float64Counter(name, metric.WithDescription(cfg.Description), metric.WithUnit(cfg.Unit))
	if err != nil {
		metrics.HandleError(err)
		return noop.Counter(name)
	}
	return counter{inst: inst[metric.Float64Counter]{c, cfg, nil}}
}

func (m meter) UpDownCounter(name string, opts ...metrics.Option) metrics.UpDownCounter {
	cfg := metrics.NewConfig(opts...)
	c, err := m.m.Float64UpDownCounter(name, metric.WithDescription(cfg.Description), metric.WithUnit(cfg.Unit))
	if err != nil {
		metrics.HandleError(err)
		return noop.UpDownCounter(name)
	}
	return upDown{inst: inst[metric.Float64UpDownCounter]{c, cfg, nil}}
}

func (m meter) Histogram(name string, opts ...metrics.Option) metrics.Histogram {
	cfg := metrics.NewConfig(opts...)
	hopts := []metric.Float64HistogramOption{metric.WithDescription(cfg.Description), metric.WithUnit(cfg.Unit)}
	if b := buckets(cfg); len(b) > 0 { // 只是建议值：main 里的 View 可以覆盖
		hopts = append(hopts, metric.WithExplicitBucketBoundaries(b...))
	}
	h, err := m.m.Float64Histogram(name, hopts...)
	if err != nil {
		metrics.HandleError(err)
		return noop.Histogram(name)
	}
	return histogram{inst: inst[metric.Float64Histogram]{h, cfg, nil}}
}

func (m meter) Gauge(name string, opts ...metrics.Option) metrics.Gauge {
	cfg := metrics.NewConfig(opts...)
	g, err := m.m.Float64Gauge(name, metric.WithDescription(cfg.Description), metric.WithUnit(cfg.Unit))
	if err != nil {
		metrics.HandleError(err)
		return noop.Gauge(name)
	}
	return gauge{inst: inst[metric.Float64Gauge]{g, cfg, nil}}
}

func (m meter) ObservableGauge(name string, cb metrics.Callback, opts ...metrics.Option) metrics.Registration {
	if cb == nil {
		metrics.HandleError(fmt.Errorf("otelmetric: %s: nil callback", name))
		return metrics.NoopRegistration
	}
	cfg := metrics.NewConfig(opts...)
	g, err := m.m.Float64ObservableGauge(name, metric.WithDescription(cfg.Description), metric.WithUnit(cfg.Unit))
	if err != nil {
		metrics.HandleError(err)
		return metrics.NoopRegistration
	}
	return m.register(name, g, cfg, cb)
}

func (m meter) ObservableCounter(name string, cb metrics.Callback, opts ...metrics.Option) metrics.Registration {
	if cb == nil {
		metrics.HandleError(fmt.Errorf("otelmetric: %s: nil callback", name))
		return metrics.NoopRegistration
	}
	cfg := metrics.NewConfig(opts...)
	c, err := m.m.Float64ObservableCounter(name, metric.WithDescription(cfg.Description), metric.WithUnit(cfg.Unit))
	if err != nil {
		metrics.HandleError(err)
		return metrics.NoopRegistration
	}
	return m.register(name, c, cfg, cb)
}

func (m meter) register(name string, o metric.Float64Observable, cfg metrics.Config, cb metrics.Callback) metrics.Registration {
	var stopped atomic.Bool
	reg, err := m.m.RegisterCallback(func(ctx context.Context, ob metric.Observer) error {
		if stopped.Load() {
			return nil
		}
		if err := cb.RunDuringCollection(ctx, observer{ob, o, cfg}); err != nil {
			err = fmt.Errorf("otelmetric: callback %s: %w", name, err)
			// SDK 在采集锁内执行回调，应用的错误处理器可能注册其他指标。
			go metrics.HandleError(err)
			return err
		}
		return nil
	}, o)
	if err != nil {
		metrics.HandleError(err)
		return metrics.NoopRegistration
	}
	return metrics.NewRegistration(func() {
		stopped.Store(true)
		// 即使从回调内部注销，也能立即停用；SDK 的注销需要获取采集锁。
		go func() { metrics.HandleError(reg.Unregister()) }()
	})
}

type observer struct {
	ob  metric.Observer
	o   metric.Float64Observable
	cfg metrics.Config
}

func (o observer) Observe(v float64, a ...slog.Attr) {
	o.ob.ObserveFloat64(o.o, v, metric.WithAttributes(toKV(o.cfg.Allowed(a))...))
}

// ---- 同步指标 ----

// inst 持有 OTel 指标、声明信息和（Bind 之后）预先计算好的属性集。
type inst[T any] struct {
	i     T
	cfg   metrics.Config
	bound []slog.Attr // nil 表示未绑定
}

// opt 返回本次记录的属性选项。只绑定、调用时没有额外属性时，直接复用预计算的属性集。
func (in inst[T]) opt(set *metric.MeasurementOption, a []slog.Attr) metric.MeasurementOption {
	if set != nil && len(a) == 0 {
		return *set
	}
	all := a
	if in.bound != nil {
		all = append(in.bound[:len(in.bound):len(in.bound)], a...)
	}
	// 只保留声明过的 label，保证和 Prometheus 后端的维度一致
	return metric.WithAttributes(toKV(in.cfg.Allowed(all))...)
}

func (in inst[T]) bind(a []slog.Attr) (inst[T], *metric.MeasurementOption) {
	in.bound = append(in.bound[:len(in.bound):len(in.bound)], a...)
	set := metric.WithAttributeSet(attribute.NewSet(toKV(in.cfg.Allowed(in.bound))...))
	return in, &set
}

type counter struct {
	inst[metric.Float64Counter]
	set *metric.MeasurementOption
}
type upDown struct {
	inst[metric.Float64UpDownCounter]
	set *metric.MeasurementOption
}
type histogram struct {
	inst[metric.Float64Histogram]
	set *metric.MeasurementOption
}
type gauge struct {
	inst[metric.Float64Gauge]
	set *metric.MeasurementOption
}

func (c counter) Add(ctx context.Context, v float64, a ...slog.Attr) {
	if v < 0 {
		metrics.HandleError(fmt.Errorf("otelmetric: negative counter increment %v", v))
		return
	}
	c.i.Add(ctx, v, c.opt(c.set, a))
}
func (c upDown) Add(ctx context.Context, v float64, a ...slog.Attr) { c.i.Add(ctx, v, c.opt(c.set, a)) }
func (h histogram) Record(ctx context.Context, v float64, a ...slog.Attr) {
	h.i.Record(ctx, v, h.opt(h.set, a))
}
func (g gauge) Set(ctx context.Context, v float64, a ...slog.Attr) {
	g.i.Record(ctx, v, g.opt(g.set, a))
}

// Bind 预先计算 attribute.Set，热路径上不再转换和排序属性。
func (c counter) Bind(a ...slog.Attr) metrics.Counter {
	in, set := c.bind(a)
	return counter{in, set}
}
func (c upDown) Bind(a ...slog.Attr) metrics.UpDownCounter {
	in, set := c.bind(a)
	return upDown{in, set}
}
func (h histogram) Bind(a ...slog.Attr) metrics.Histogram {
	in, set := h.bind(a)
	return histogram{in, set}
}
func (g gauge) Bind(a ...slog.Attr) metrics.Gauge {
	in, set := g.bind(a)
	return gauge{in, set}
}

// toKV 把 slog.Attr 转成 OTel 属性。oteltrace 里有一份更完整的版本：
// 指标 label 只是简单值，少量复制好过为它引入一个共享依赖。
func toKV(attrs []slog.Attr) []attribute.KeyValue {
	if len(attrs) == 0 {
		return nil
	}
	kv := make([]attribute.KeyValue, len(attrs))
	for i, a := range attrs {
		v := a.Value.Resolve() // 展开 slog.LogValuer
		switch v.Kind() {
		case slog.KindInt64:
			kv[i] = attribute.Int64(a.Key, v.Int64())
		case slog.KindFloat64:
			kv[i] = attribute.Float64(a.Key, v.Float64())
		case slog.KindBool:
			kv[i] = attribute.Bool(a.Key, v.Bool())
		default: // String、Uint64、Duration、Time、Any 等统一转成字符串
			kv[i] = attribute.String(a.Key, v.String())
		}
	}
	return kv
}

// secondsBuckets 是 OTel 语义约定为耗时直方图建议的分桶（秒）。
var secondsBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10}

// buckets 返回直方图分桶。OTel SDK 的默认分桶（0, 5, 10, 25 … 10000）是按毫秒设计的，
// 记录秒的数据几乎全落进第一个桶；所以单位为 "s" 且没有指定分桶时，改用语义约定的秒级分桶。
// Prometheus 的默认分桶本来就是秒级，两个后端因此行为一致。
func buckets(cfg metrics.Config) []float64 {
	if len(cfg.Buckets) == 0 && cfg.Unit == "s" {
		return secondsBuckets
	}
	return cfg.Buckets
}
