// Package oteltrace 用 OpenTelemetry Go 实现 tracing 接口（TracerProvider + Propagator）。
//
// 只依赖 OTel 的 API 包；SDK、采样器、SpanProcessor、exporter 都由 main 配置好再传进来，
// 所以 OTel SDK 的全部高级功能（采样策略、批处理、resource、多 exporter……）直接可用：
//
//	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(...), sdktrace.WithBatcher(exp), ...)
//	tracing.SetTracerProvider(oteltrace.New(tp))
//	tracing.SetPropagator(oteltrace.NewPropagator(propagation.TraceContext{}))
//
// 与 OTel 原生生态双向互通：
//   - 本包创建的 span 同时存在于 OTel 的 ctx 中，otelhttp、otelgrpc、otelsql 等官方埋点库
//     创建的子 span 会正确挂在它下面；在知道后端的代码里也可以直接用 trace.SpanFromContext(ctx)
//     或 Unwrap 拿到原生 span，使用 baggage、TraceState 等 OTel 专有功能。
//   - TracerProvider 实现了 tracing.ContextBridge：官方库创建的 span 也能被
//     tracing.SpanFromContext / TraceID / 日志关联读到。
//
// 不依赖 metrics 接口，也不依赖 OTel 的 metric 包。
package oteltrace

import (
	"context"
	"log/slog"
	"math"
	"reflect"
	"strconv"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/apus-run/gala/components/observe/tracing"
)

// TracerProvider 适配 OTel 的 trace.TracerProvider。
type TracerProvider struct {
	contextBridge
	tp trace.TracerProvider
}

var (
	_ tracing.TracerProvider = (*TracerProvider)(nil)
	_ tracing.ContextBridge  = (*TracerProvider)(nil)
)

// New 的参数为 nil 时使用 otel 全局 TracerProvider。
func New(tp trace.TracerProvider) *TracerProvider {
	if tp == nil {
		tp = otel.GetTracerProvider()
	}
	return &TracerProvider{tp: tp}
}

func (p *TracerProvider) Tracer(scope string) tracing.Tracer { return tracer{p.tp.Tracer(scope)} }

// Provider 和 span 共用同一个 bridge，显式注入的 span 也能同步 OTel 上下文。
type contextBridge struct{}

// localParent 为每次显式绑定的值类型父级创建独立标记。仅提取 baggage 时沿用原指针，
// 原生 Extract 写入新父级后，即使标识、采样位和 tracestate 相同也能识别。
type localParent struct{ trace.Span }

// Provider、span 和传播器都用这个 bridge，可以直接沿用已经同步的原生上下文。
func (contextBridge) otelBridge() {}

func hasOTelBinding(ctx context.Context) bool {
	_, ok := tracing.BoundContextBridge(ctx).(interface{ otelBridge() })
	return ok
}

// SpanFromContext 直接读取 OTel 的 ctx。
func (contextBridge) SpanFromContext(ctx context.Context) (tracing.Span, bool) {
	s := trace.SpanFromContext(ctx)
	if !s.SpanContext().IsValid() {
		return nil, false
	}
	return span{s: s}, true
}

type tracer struct{ t trace.Tracer }

func (t tracer) Start(ctx context.Context, name string, opts ...tracing.SpanOption) (context.Context, tracing.Span) {
	cfg := tracing.NewSpanConfig(opts...)
	ctx = parentFromTracing(ctx)
	sopts := make([]trace.SpanStartOption, 0, 4)
	sopts = append(sopts, trace.WithSpanKind(spanKind(cfg.Kind)))
	if len(cfg.Attrs) > 0 {
		sopts = append(sopts, trace.WithAttributes(toKV(cfg.Attrs)...))
	}
	if links := toLinks(cfg.Links); len(links) > 0 {
		sopts = append(sopts, trace.WithLinks(links...))
	}
	if cfg.NewRoot {
		sopts = append(sopts, trace.WithNewRoot())
	}
	ctx, s := t.t.Start(ctx, name, sopts...)
	sp := span{s: s}
	// OTel 的 ctx 里已有 span（供 OTel 自身和其他 OTel 埋点库使用），
	// 再放一份 tracing.Span，供没有通过 SetTracerProvider 装配（没有 ContextBridge）时使用。
	return tracing.ContextWithSpan(ctx, sp), sp
}

// parentFromTracing 处理父 span 只存在于 tracing 的 ctx 中的情况：例如自定义 Propagator 用
// tracing.ContextWithSpan 放入的远端 span，或者用户把 span 交给后台 goroutine 时
// 写的 tracing.ContextWithSpan(context.Background(), span)。OTel 只看自己的 ctx，需要补上。
func parentFromTracing(ctx context.Context) context.Context {
	b := contextBridge{}
	bound := hasOTelBinding(ctx)
	if bound && trace.SpanContextFromContext(ctx).IsValid() {
		return ctx
	}
	parent := tracing.SpanFromContextWithBridge(ctx, b)
	if bound && !parent.SpanContext().IsValid() {
		return ctx
	}
	return bindParent(ctx, parent)
}

func bindParent(ctx context.Context, parent tracing.Span) context.Context {
	// 原生父级由 bridge 直接读取，业务包装保留自己的方法和绑定标记。
	if native, ok := parent.(span); ok {
		return tracing.ContextWithBridge(trace.ContextWithSpan(ctx, native.s), contextBridge{})
	}
	return tracing.ContextWithSpan(tracing.ContextWithBridge(ctx, contextBridge{}), parent)
}

// ContextWithSpan 同步更新 OTel 的父级，其他实现的 span 通过链路标识接入。
func (contextBridge) ContextWithSpan(ctx context.Context, ts tracing.Span) context.Context {
	current := trace.SpanFromContext(ctx)
	if s, ok := Unwrap(ts); ok {
		if s.SpanContext().IsValid() && reflect.TypeOf(s).Kind() != reflect.Pointer {
			return trace.ContextWithSpan(ctx, &localParent{s})
		}
		if sameNativePointer(s, current) {
			return ctx
		}
		return trace.ContextWithSpan(ctx, s)
	}
	if ids := ts.SpanContext(); ids.IsValid() {
		if sc, ok := toOTel(ids); ok {
			native := trace.SpanFromContext(trace.ContextWithRemoteSpanContext(ctx, sc))
			return trace.ContextWithSpan(ctx, &localParent{native})
		}
	}
	if current.SpanContext().IsValid() {
		return trace.ContextWithSpanContext(ctx, trace.SpanContext{})
	}
	return ctx
}

func sameNativePointer(a, b trace.Span) bool {
	return reflect.TypeOf(a).Kind() == reflect.Pointer && a == b
}

type span struct {
	contextBridge
	s trace.Span
}

func (s span) SameSpan(other tracing.Span) bool {
	native, ok := Unwrap(other)
	return ok && sameNativeSpan(s.s, native)
}

func sameNativeSpan(a, b trace.Span) bool {
	typ := reflect.TypeOf(a)
	if typ != reflect.TypeOf(b) {
		return false
	}
	if typ.Kind() == reflect.Pointer {
		return a == b
	}
	// OTel 远端 span 是包含 tracestate 的值，不能直接用 == 比较。
	return a.SpanContext().Equal(b.SpanContext()) && a.IsRecording() == b.IsRecording()
}

// Unwrap 返回原生 OTel span。
func (s span) Unwrap() trace.Span { return s.s }

// Unwrap 从适配器的 span 或转发 Unwrap 的业务包装中取出原生 OTel span。
func Unwrap(s tracing.Span) (trace.Span, bool) {
	if w, ok := s.(interface{ Unwrap() trace.Span }); ok {
		native := w.Unwrap()
		return native, native != nil
	}
	return nil, false
}

func (s span) End()                              { s.s.End() } // OTel 的 End 可重复调用
func (s span) SetName(n string)                  { s.s.SetName(n) }
func (s span) SetAttributes(a ...slog.Attr)      { s.s.SetAttributes(toKV(a)...) }
func (s span) AddEvent(n string, a ...slog.Attr) { s.s.AddEvent(n, trace.WithAttributes(toKV(a)...)) }
func (s span) IsRecording() bool                 { return s.s.IsRecording() }

func (s span) RecordError(err error) {
	if err == nil {
		return
	}
	s.s.RecordError(err)
	s.s.SetStatus(codes.Error, err.Error())
}

func (s span) SetStatus(c tracing.StatusCode, desc string) {
	switch c {
	case tracing.StatusOK:
		s.s.SetStatus(codes.Ok, "")
	case tracing.StatusError:
		s.s.SetStatus(codes.Error, desc)
	}
}

func (s span) SpanContext() tracing.SpanContext { return fromOTel(s.s.SpanContext()) }

func fromOTel(sc trace.SpanContext) tracing.SpanContext {
	if !sc.IsValid() {
		return tracing.SpanContext{}
	}
	return tracing.SpanContext{
		TraceID:       sc.TraceID().String(),
		SpanID:        sc.SpanID().String(),
		Sampled:       sc.IsSampled(),
		RandomTraceID: sc.TraceFlags().IsRandom(),
	}
}

func toOTel(sc tracing.SpanContext) (trace.SpanContext, bool) {
	tid, err1 := trace.TraceIDFromHex(sc.TraceID)
	sid, err2 := trace.SpanIDFromHex(sc.SpanID)
	if err1 != nil || err2 != nil {
		return trace.SpanContext{}, false
	}
	flags := trace.TraceFlags(0).WithSampled(sc.Sampled).WithRandom(sc.RandomTraceID)
	return trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: flags, Remote: true}), true
}

func toLinks(links []tracing.Link) []trace.Link {
	if len(links) == 0 {
		return nil
	}
	out := make([]trace.Link, 0, len(links))
	for _, l := range links {
		if sc, ok := toOTel(l.SpanContext); ok {
			out = append(out, trace.Link{SpanContext: sc, Attributes: toKV(l.Attrs)})
		}
	}
	return out
}

func spanKind(k tracing.SpanKind) trace.SpanKind {
	switch k {
	case tracing.SpanKindServer:
		return trace.SpanKindServer
	case tracing.SpanKindClient:
		return trace.SpanKindClient
	case tracing.SpanKindProducer:
		return trace.SpanKindProducer
	case tracing.SpanKindConsumer:
		return trace.SpanKindConsumer
	default:
		return trace.SpanKindInternal
	}
}

// toKV 把 slog.Attr 转成 OTel 属性：展开 LogValuer，group 拍平成 "g.k"，
// 常见切片转成 OTel 的数组属性，其余转成字符串。
func toKV(attrs []slog.Attr) []attribute.KeyValue {
	if len(attrs) == 0 {
		return nil
	}
	kv := make([]attribute.KeyValue, 0, len(attrs))
	return appendKV(kv, "", attrs)
}

func appendKV(kv []attribute.KeyValue, prefix string, attrs []slog.Attr) []attribute.KeyValue {
	for _, a := range attrs {
		v := a.Value.Resolve()
		if v.Kind() == slog.KindGroup {
			key := a.Key
			if prefix != "" && key != "" {
				key = prefix + "." + key
			} else if key == "" {
				key = prefix
			}
			kv = appendKV(kv, key, v.Group()) // 空 key 的 group 内联（同 slog 规则）
			continue
		}
		if a.Key == "" {
			continue
		}
		key := a.Key
		if prefix != "" {
			key = prefix + "." + key
		}
		switch v.Kind() {
		case slog.KindString:
			kv = append(kv, attribute.String(key, v.String()))
		case slog.KindInt64:
			kv = append(kv, attribute.Int64(key, v.Int64()))
		case slog.KindUint64:
			if u := v.Uint64(); u <= math.MaxInt64 {
				kv = append(kv, attribute.Int64(key, int64(u)))
			} else {
				kv = append(kv, attribute.String(key, strconv.FormatUint(u, 10)))
			}
		case slog.KindFloat64:
			kv = append(kv, attribute.Float64(key, v.Float64()))
		case slog.KindBool:
			kv = append(kv, attribute.Bool(key, v.Bool()))
		case slog.KindAny:
			switch x := v.Any().(type) {
			case []string:
				kv = append(kv, attribute.StringSlice(key, x))
			case []int64:
				kv = append(kv, attribute.Int64Slice(key, x))
			case []int:
				kv = append(kv, attribute.IntSlice(key, x))
			case []float64:
				kv = append(kv, attribute.Float64Slice(key, x))
			case []bool:
				kv = append(kv, attribute.BoolSlice(key, x))
			default:
				kv = append(kv, attribute.String(key, v.String()))
			}
		default: // Duration、Time 等转成可读字符串
			kv = append(kv, attribute.String(key, v.String()))
		}
	}
	return kv
}

// Propagator 适配 OTel 的 TextMapPropagator（W3C traceparent、baggage、B3、Jaeger……）。
type Propagator struct{ p propagation.TextMapPropagator }

var _ tracing.Propagator = Propagator{}

// NewPropagator 的参数为 nil 时使用 otel 全局 propagator。
// 需要多种格式时传 propagation.NewCompositeTextMapPropagator(...)。
func NewPropagator(p propagation.TextMapPropagator) Propagator {
	if p == nil {
		p = otel.GetTextMapPropagator()
	}
	return Propagator{p}
}

// tracing.Carrier 与 propagation.TextMapCarrier 方法集相同，可以直接传。
func (p Propagator) Inject(ctx context.Context, c tracing.Carrier) {
	p.p.Inject(parentFromTracing(ctx), c)
}

// Extract 恢复上游链路，同时放进 tracing 的 ctx，使 tracing.SpanFromContext / LinkFromContext
// 在没有全局 ContextBridge 时也能读到远端 span。
// 未提取到有效父级时保留当前 span，以及传播器提取的 baggage 等值。
func (p Propagator) Extract(ctx context.Context, c tracing.Carrier) context.Context {
	// 首次接入时同步 Gala 父级。已绑定的 ctx 交给传播器原样读取，保留显式绑定的标记。
	if tracing.BoundContextBridge(ctx) == nil {
		ctx = parentFromTracing(ctx)
	} else if !trace.SpanContextFromContext(ctx).IsValid() {
		ctx = (contextBridge{}).ContextWithSpan(ctx, tracing.SpanFromContext(ctx))
	}
	before := trace.SpanFromContext(ctx)
	out := p.p.Extract(ctx, c)
	after := trace.SpanFromContext(out)
	if after.SpanContext().IsValid() {
		if !sameNativeSpan(before, after) {
			// 保留传播器写入的原生实例，后续原生埋点和 Gala 都从这个 ctx 读取。
			return tracing.ContextWithBridge(out, contextBridge{})
		}
	} else if before.SpanContext().IsValid() {
		out = trace.ContextWithSpan(out, before)
	}
	if tracing.BoundContextBridge(out) == nil {
		return tracing.ContextWithSpanFrom(out, ctx)
	}
	return out
}
