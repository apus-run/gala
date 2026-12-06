// Package metrics 是零第三方依赖的指标接口。本包与 tracing 包互不依赖。
//
// 三种角色各看各的部分：
//
//   - 组件作者：GetMeter、四种同步指标、两种回调指标、Bind、WithLabels 等选项。
//     不需要知道后端是谁；未装配时一切都是 noop。
//   - 装配者（main）：SetMeterProvider，传入 adapters/prommetric 或 adapters/otelmetric。
//     native histogram、View、exemplar 等高级功能在后端配置，组件代码不变。
//   - 后端作者：实现 MeterProvider / Meter 和各指标接口，用 metricstest.Run 证明行为符合约定。
//     内部错误交给 HandleError，不要 panic。
//
// 设计取舍：
//   - 维度必须用 WithLabels 声明，未声明的属性一律丢弃：各后端维度一致，也挡住了高基数。
//   - 唯一的可选方法 Bind 只是性能优化；后端不实现时 Bind 退化为合并属性，结果相同。
//
// 两类指标：
//   - 同步指标（Counter、UpDownCounter、Histogram、Gauge）：在业务代码里随事件记录。
//     热路径用 Bind 预先绑定 label。
//   - 回调指标（ObservableGauge、ObservableCounter）：采集时才调用回调读取，
//     适合连接池、队列长度、外部库的统计结构体这类"状态"。
package metrics

import (
	"context"
	"log/slog"
	"slices"
)

// Attr 是指标属性，使用标准库的 slog.Attr。
type Attr = slog.Attr

// Counter 只增不减（请求数、错误数）。
type Counter interface {
	Add(ctx context.Context, v float64, attrs ...Attr)
}

// UpDownCounter 可增可减（进行中的请求数、队列长度）。
type UpDownCounter interface {
	Add(ctx context.Context, v float64, attrs ...Attr)
}

// Histogram 记录分布（耗时、大小）。
type Histogram interface {
	Record(ctx context.Context, v float64, attrs ...Attr)
}

// Gauge 记录瞬时值。
type Gauge interface {
	Set(ctx context.Context, v float64, attrs ...Attr)
}

// Observer 在回调里上报一个观测值。
type Observer interface {
	Observe(v float64, attrs ...Attr)
}

// Callback 在采集时被调用（Prometheus 抓取时、OTel Reader 采集时）。
// 在回调外声明指标。回调读取状态并通过 Observer 上报，调用已有埋点时透传 ctx。
// 回调必须快速返回且可并发调用。后端将返回的错误交给 HandleError，处理可以异步完成。
type Callback func(ctx context.Context, o Observer) error

// Registration 用于注销回调指标（例如连接池关闭时）。Unregister 可以重复调用，
// 也可以在自己的回调中调用。已经开始的回调可以执行至返回。
type Registration interface {
	Unregister()
}

// Meter 创建指标。创建方法不返回 error：适配器出错时交给 HandleError，
// 并返回 noop 实例，业务代码不需要处理观测相关的错误。
//
// 同名指标可以重复创建（实现应去重并返回同一个底层指标），
// 多个插件实例可以放心各自创建。
//
// ctx 参数用于 exemplar（把指标点关联到 trace）；不需要时传 context.Background()。
type Meter interface {
	Counter(name string, opts ...Option) Counter
	UpDownCounter(name string, opts ...Option) UpDownCounter
	Histogram(name string, opts ...Option) Histogram
	Gauge(name string, opts ...Option) Gauge

	// ObservableGauge 注册回调式瞬时值（连接数、队列长度、内存占用）。
	ObservableGauge(name string, cb Callback, opts ...Option) Registration
	// ObservableCounter 注册回调式累计值，回调上报的是"到目前为止的总数"
	// （例如 sql.DBStats.WaitCount）。
	ObservableCounter(name string, cb Callback, opts ...Option) Registration
}

// MeterProvider 按 instrumentation scope 提供 Meter。
type MeterProvider interface {
	Meter(scope string) Meter
}

// Config 是指标的声明信息，供适配器读取。
type Config struct {
	Description string
	// Unit 采用 OpenTelemetry/UCUM 写法："s"、"ms"、"By"、"1"、"{request}"。
	Unit string
	// Labels 声明允许的维度。指标只保留这里声明过的属性，未声明的会被丢弃。
	// 这样 Prometheus 能提前知道 label 集合，也从接口层面控制了基数。
	Labels []string
	// Buckets 是直方图的分桶边界；为空时使用后端默认值。
	// 单位为 "s" 时，两个官方适配器的默认值都是秒级分桶（OTel 语义约定 / Prometheus DefBuckets）。
	Buckets []float64
}

type Option func(*Config)

func WithDescription(d string) Option { return func(c *Config) { c.Description = d } }
func WithUnit(u string) Option        { return func(c *Config) { c.Unit = u } }
func WithLabels(keys ...string) Option {
	keys = slices.Clone(keys)
	return func(c *Config) {
		for _, key := range keys {
			if !slices.Contains(c.Labels, key) {
				c.Labels = append(c.Labels, key)
			}
		}
	}
}
func WithBuckets(b ...float64) Option {
	b = slices.Clone(b)
	return func(c *Config) { c.Buckets = slices.Clone(b) }
}

// NewConfig 供适配器把选项展开成配置。
func NewConfig(opts ...Option) Config {
	var c Config
	for _, o := range opts {
		o(&c)
	}
	return c
}

// Allowed 返回只包含已声明 Labels 的属性。所有适配器都应使用它，
// 保证不同后端看到的维度一致。
func (c Config) Allowed(attrs []Attr) []Attr {
	if len(c.Labels) == 0 || len(attrs) == 0 {
		return nil
	}
	all := true
	for _, a := range attrs {
		if !slices.Contains(c.Labels, a.Key) {
			all = false
			break
		}
	}
	if all {
		return attrs
	}
	out := make([]Attr, 0, len(attrs))
	for _, a := range attrs {
		if slices.Contains(c.Labels, a.Key) {
			out = append(out, a)
		}
	}
	return out
}
