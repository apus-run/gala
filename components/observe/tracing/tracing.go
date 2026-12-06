// Package tracing 是零第三方依赖的链路追踪接口。本包与 metrics 包互不依赖。
//
// 业务函数用 [Start] 创建 span。把返回的 ctx 传给查询，已埋点的数据库操作就会成为它的子 span。
//
//	func PopularPosts(ctx context.Context, p db.Provider, user models.User) ([]models.Post, error) {
//		ctx, span := tracing.Start(ctx, "PopularPosts", "user.id", user.ID)
//		defer span.End()
//
//		var posts []models.Post
//		err := p.DB(ctx).Where("user_id = ? AND votes > ?", user.ID, 100).
//			Order("votes DESC").Limit(5).Find(&posts).Error
//		span.RecordError(err)
//		return posts, err
//	}
//
// 组件、应用入口和后端分别使用以下接口。
//
//   - 组件作者：GetTracer、Tracer.Start、Span 的方法、Do、LinkFromContext、TraceID。
//     不需要知道后端是谁；未装配时一切都是 noop。
//   - 装配者（main）：SetTracerProvider、SetPropagator，传入 adapters/oteltrace 等后端。
//     采样、导出等高级功能在后端自己的 SDK 里配置。
//   - 后端作者：实现 TracerProvider / Tracer / Span / Propagator 四个接口，
//     用 tracingtest.Run 证明行为符合约定。
//
// 设计取舍：
//   - 影响语义的能力放在必需接口里（例如 Span.IsRecording），包装器不会弄丢它。
//   - 便利功能是包级函数（Start、Do、LinkFromContext、TraceID），后端不用实现。
//   - 唯一的可选接口 ContextBridge 只用于和后端原生库互通；没有它时行为照样正确，
//     只是读不到后端原生库创建的更内层 span。
package tracing

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
)

// Attr 是 span 的属性，通常是 key-value。它是 slog.Attr 的别名，方便后端直接用 slog 作为属性类型。
type Attr = slog.Attr

// SpanKind 对应 OpenTelemetry 的 SpanKind。
type SpanKind uint8

const (
	SpanKindInternal SpanKind = iota
	SpanKindServer
	SpanKindClient
	SpanKindProducer
	SpanKindConsumer
)

// StatusCode 对应 OpenTelemetry 的 span 状态。
type StatusCode uint8

const (
	StatusUnset StatusCode = iota
	StatusOK
	StatusError
)

// SpanContext 是 span 的标识，用于日志关联、exemplar、links。无效时 TraceID 为空。
// TraceID / SpanID 是小写十六进制（W3C 格式）。
type SpanContext struct {
	TraceID       string
	SpanID        string
	Sampled       bool
	RandomTraceID bool // W3C 随机位，沿用同一 TraceID 时随链路传递。
}

func (sc SpanContext) IsValid() bool { return sc.TraceID != "" && sc.SpanID != "" }

// Span 是一次操作的追踪记录。所有方法都必须对并发调用安全，End 可以重复调用。
type Span interface {
	// IsRecording 报告 span 是否会被记录（未采样或已结束时为 false）。
	// 计算昂贵的属性前先检查它，作用同 slog.Handler.Enabled：
	//
	//	if span.IsRecording() { span.SetAttributes(slog.String("sql", render(q))) }
	IsRecording() bool
	End()
	SetName(name string)
	SetAttributes(attrs ...slog.Attr)
	AddEvent(name string, attrs ...slog.Attr)
	// RecordError 记录错误并把状态置为 Error；err 为 nil 时什么都不做。
	RecordError(err error)
	SetStatus(code StatusCode, description string)
	SpanContext() SpanContext
}

// Tracer 创建 span。
//
// 实现约定：Start 返回的 ctx 必须携带新 span（调用 ContextWithSpan），
// 这样 SpanFromContext / TraceID 才能在下游取到它。用 tracingtest.Run 可以验证。
type Tracer interface {
	Start(ctx context.Context, name string, opts ...SpanOption) (context.Context, Span)
}

// TracerProvider 按 instrumentation scope（通常是包路径）提供 Tracer。
type TracerProvider interface {
	Tracer(scope string) Tracer
}

// ---- 可选接口 ----

// ContextBridge 是 TracerProvider 的可选接口：直接从后端自己的 ctx 里读当前 span。
//
// 用途是和后端的原生埋点库混用。例如 oteltrace 实现了它，于是 otelgrpc、otelsql
// 等官方库创建的 span，也能被 tracing.SpanFromContext / TraceID 读到。
// 返回的 Span 可实现 SameSpan(Span) bool 来比较原生绑定，区分标识相同的本地和远端父级。
// 其余实现按 SpanContext 比较。
// 通过 SetTracerProvider 设置全局 Provider 时自动启用。
// 独立使用 Provider 时，ContextWithBridge 将 bridge 绑定到当前 ctx。
// 包装 Provider 时如果想保留这个能力，需要转发 SpanFromContext。
type ContextBridge interface {
	SpanFromContext(ctx context.Context) (Span, bool)
}

// ---- Start 选项 ----

// Link 把一个 span 关联到另一条链路，典型场景：批量消费时一个 span 关联多条消息的上游。
type Link struct {
	SpanContext SpanContext
	Attrs       []slog.Attr
}

// LinkFromContext 用 ctx 里的当前 span 创建 Link；ctx 里没有有效 span 时返回零值 Link
// （WithLinks 会忽略零值 Link）。
func LinkFromContext(ctx context.Context, attrs ...slog.Attr) Link {
	return Link{SpanContext: SpanFromContext(ctx).SpanContext(), Attrs: attrs}
}

// SpanConfig 汇总 [Tracer.Start] 的选项，供后端读取。
type SpanConfig struct {
	Kind  SpanKind
	Attrs []slog.Attr
	Links []Link
	// NewRoot 为 true 时忽略 ctx 里的父 span，开启新链路。
	// 公网入口不信任外部传入的链路时使用，通常配合 Link 保留关联。
	NewRoot bool
}

type SpanOption func(*SpanConfig)

func WithSpanKind(k SpanKind) SpanOption { return func(c *SpanConfig) { c.Kind = k } }

func WithAttrs(attrs ...slog.Attr) SpanOption {
	attrs = slices.Clone(attrs)
	return func(c *SpanConfig) { c.Attrs = append(c.Attrs, attrs...) }
}

// WithLinks 添加 links；无效的 SpanContext 会被忽略。
func WithLinks(links ...Link) SpanOption {
	links = slices.Clone(links)
	for i := range links {
		links[i].Attrs = slices.Clone(links[i].Attrs)
	}
	return func(c *SpanConfig) {
		for _, l := range links {
			if l.SpanContext.IsValid() {
				c.Links = append(c.Links, l)
			}
		}
	}
}

func WithNewRoot() SpanOption { return func(c *SpanConfig) { c.NewRoot = true } }

// NewSpanConfig 供后端把选项展开成配置。
func NewSpanConfig(opts ...SpanOption) SpanConfig {
	var c SpanConfig
	for _, o := range opts {
		o(&c)
	}
	return c
}

// ---- 便捷函数 ----

// Start 使用全局 [TracerProvider] 创建业务 span，埋点来源为本包的导入路径。
// ctx 中已有的 span 是父 span。未配置全局 Provider 时返回原 ctx 和一个可以安全结束的空 span。
// 组件需要指定埋点来源、使用独立 Provider 或传入 [SpanOption] 时，调用 [Tracer.Start]。
//
// args 遵循 [slog.Logger.Log] 的属性规则，支持字符串键值对与 [slog.Attr] 混用。
// 缺少值的键和出现在键位置的其他类型都记在 "!BADKEY" 下。
func Start(ctx context.Context, name string, args ...any) (context.Context, Span) {
	tracer := appTracer.Get()
	if _, disabled := tracer.(noopTracer); disabled || len(args) == 0 {
		return tracer.Start(ctx, name)
	}
	// 后端可以保留选项。启用追踪时才复制参数，闭包持有自己的切片。
	ownedArgs := slices.Clone(args)
	return tracer.Start(ctx, name, func(cfg *SpanConfig) {
		var record slog.Record
		record.Add(ownedArgs...)
		cfg.Attrs = slices.Grow(cfg.Attrs, record.NumAttrs())
		for attr := range record.Attrs {
			cfg.Attrs = append(cfg.Attrs, attr)
		}
	})
}

// Do 在一个 span 里执行 fn，出错时自动 RecordError。
// fn panic 时把 panic 记成错误再继续 panic，span 不会丢失。
// 需要返回值时用闭包捕获即可。
func Do(ctx context.Context, t Tracer, name string, fn func(context.Context) error, opts ...SpanOption) error {
	ctx, span := t.Start(ctx, name, opts...)
	defer endSpan(span)
	err := fn(ctx)
	span.RecordError(err)
	return err
}

func endSpan(span Span) {
	if v := recover(); v != nil {
		span.RecordError(fmt.Errorf("panic: %v", v))
		span.End()
		panic(v)
	}
	span.End()
}
