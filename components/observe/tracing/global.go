package tracing

import (
	"context"

	"github.com/apus-run/gala/pkg/lazy"
)

// 全局 TracerProvider 和 Propagator，延迟绑定：
//
//	var tracer = tracing.GetTracer("mypkg")                         // 包级变量，此时还没装配
//	func main() { tracing.SetTracerProvider(oteltrace.New(tp)) }  // 之后装配，tracer 自动跟随

var (
	globalTP   = lazy.NewGlobal[TracerProvider](noopProvider{})
	globalProp = lazy.NewGlobal[Propagator](noopPropagator{})
	appTracer  = bindTracer("github.com/apus-run/gala/components/observe/tracing")
)

// SetTracerProvider 设置全局 TracerProvider；nil 恢复 noop。
func SetTracerProvider(tp TracerProvider) {
	switch tp.(type) {
	case nil:
		tp = noopProvider{}
	case globalTracerProvider:
		return // 防止自引用导致无限递归
	}
	globalTP.Set(tp)
}

// SetPropagator 设置全局 Propagator；nil 恢复 noop。
func SetPropagator(p Propagator) {
	switch p.(type) {
	case nil:
		p = noopPropagator{}
	case globalPropagator:
		return
	}
	globalProp.Set(p)
}

// GlobalTracerProvider 返回跟随全局设置的 TracerProvider，作为组件的默认值。
func GlobalTracerProvider() TracerProvider { return globalTracerProvider{} }

// GlobalPropagator 返回跟随全局设置的 Propagator。
func GlobalPropagator() Propagator { return globalPropagator{} }

// GetTracer 是 GlobalTracerProvider().Tracer(scope) 的简写。
func GetTracer(scope string) Tracer { return globalTracerProvider{}.Tracer(scope) }

type globalTracerProvider struct{}

func (globalTracerProvider) Tracer(scope string) Tracer {
	return globalTracer{bindTracer(scope)}
}

func bindTracer(scope string) *lazy.Value[TracerProvider, Tracer] {
	return lazy.New(globalTP, func(tp TracerProvider) Tracer { return tp.Tracer(scope) })
}

type globalTracer struct {
	v *lazy.Value[TracerProvider, Tracer]
}

func (t globalTracer) Start(ctx context.Context, name string, opts ...SpanOption) (context.Context, Span) {
	return t.v.Get().Start(ctx, name, opts...)
}

type globalPropagator struct{}

func (globalPropagator) Inject(ctx context.Context, c Carrier) { globalProp.Load().Inject(ctx, c) }
func (globalPropagator) Extract(ctx context.Context, c Carrier) context.Context {
	return globalProp.Load().Extract(ctx, c)
}
