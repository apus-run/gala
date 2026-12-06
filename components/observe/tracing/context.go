package tracing

import "context"

type spanKey struct{}

type spanBinding struct {
	span   Span // nil 表示直接跟随 bridge 中的原生 span
	parent context.Context
	bridge ContextBridge // ContextWithBridge 显式指定的后端
	writer spanWriter
}

type spanWriter interface {
	ContextWithSpan(context.Context, Span) context.Context
}

// ContextWithSpan 把 span 放进 ctx。Tracer 实现在 Start 里调用它；
// 自定义 Propagator 在 Extract 里也可以用它放入只携带标识的远端 span。
// Span 或 Provider 可实现 ContextWithSpan(context.Context, Span) context.Context 同步原生上下文。
func ContextWithSpan(ctx context.Context, s Span) context.Context {
	if s == nil {
		s = noopSpan{}
	}
	outer, _ := ctx.Value(spanKey{}).(spanBinding)
	bridge, w := outer.bridge, outer.writer
	if bridge == nil {
		w, _ = s.(spanWriter)
		if w == nil {
			w, _ = globalTP.Load().(spanWriter)
		}
		if w == nil {
			w = outer.writer
		}
	}
	if w != nil {
		ctx = w.ContextWithSpan(ctx, s)
	}
	return context.WithValue(ctx, spanKey{}, spanBinding{s, ctx, bridge, w})
}

// ContextWithBridge 以 bridge 读取的原生 span 作为当前父级。独立装配的传播器可用它
// 返回原生 Extract 的结果。在原生 ctx 上首次绑定业务包装时，先登记 bridge，再绑定 span。
//
//	ctx = tracing.ContextWithBridge(ctx, provider)
//	ctx = tracing.ContextWithSpan(ctx, wrapped)
func ContextWithBridge(ctx context.Context, bridge ContextBridge) context.Context {
	if bridge == nil {
		return ctx
	}
	w, _ := bridge.(spanWriter)
	return context.WithValue(ctx, spanKey{}, spanBinding{bridge: bridge, writer: w})
}

// BoundContextBridge 供适配器检查 ctx 已绑定的后端。尚未绑定 bridge 时返回 nil。
func BoundContextBridge(ctx context.Context) ContextBridge {
	binding, _ := ctx.Value(spanKey{}).(spanBinding)
	return binding.contextBridge()
}

// ContextWithSpanFrom 把 source 的 Gala span 绑定带到 ctx。传播器返回独立上下文时，
// 用它保留原 bridge 和显式绑定，避免再次触发写入回调。原生 span 由适配器恢复。
func ContextWithSpanFrom(ctx, source context.Context) context.Context {
	if binding, ok := source.Value(spanKey{}).(spanBinding); ok {
		return context.WithValue(ctx, spanKey{}, binding)
	}
	return ctx
}

func (binding spanBinding) contextBridge() ContextBridge {
	if binding.bridge != nil {
		return binding.bridge
	}
	bridge, _ := binding.writer.(ContextBridge)
	return bridge
}

// SpanFromContext 取出当前 span；没有时返回 noop span，永远不为 nil。
//
// 显式放入的 span 和原生埋点创建的 span 以较内层的为准。
func SpanFromContext(ctx context.Context) Span {
	return SpanFromContextWithBridge(ctx, nil)
}

// SpanFromContextWithBridge 供适配器使用自己的 bridge 解析父级，支持独立装配的 Provider。
func SpanFromContextWithBridge(ctx context.Context, bridge ContextBridge) Span {
	binding, _ := ctx.Value(spanKey{}).(spanBinding)
	if bridge == nil {
		bridge = binding.contextBridge()
	}
	if bridge == nil {
		bridge, _ = globalTP.Load().(ContextBridge)
	}
	if bridge != nil {
		if native, ok := bridge.SpanFromContext(ctx); ok {
			if binding.span == nil {
				return native
			}
			// 显式绑定时已有的原生 span 是外层父级。只有之后写入的原生 span 可以覆盖它。
			if outer, ok := bridge.SpanFromContext(binding.parent); !ok || !sameSpan(outer, native) {
				return native
			}
		}
	}
	if binding.span != nil {
		return binding.span
	}
	return noopSpan{}
}

func sameSpan(outer, current Span) bool {
	if s, ok := outer.(interface{ SameSpan(Span) bool }); ok {
		return s.SameSpan(current)
	}
	return outer.SpanContext() == current.SpanContext()
}

// TraceID 返回当前链路的 trace id，用于日志关联；没有时返回空串。
func TraceID(ctx context.Context) string {
	return SpanFromContext(ctx).SpanContext().TraceID
}

// SampledTraceID 返回被采样的 trace id。签名刻意只用标准类型，
// 可以直接传给 metrics 适配器做 exemplar，而 metrics 不需要 import tracing：
//
//	prommetric.New(reg, prommetric.WithTraceIDFunc(tracing.SampledTraceID))
func SampledTraceID(ctx context.Context) (string, bool) {
	sc := SpanFromContext(ctx).SpanContext()
	return sc.TraceID, sc.IsValid() && sc.Sampled
}
