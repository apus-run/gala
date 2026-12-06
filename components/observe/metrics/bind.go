package metrics

import (
	"context"
	"fmt"
	"reflect"
	"slices"
)

// Bind 返回预先绑定了 attrs 的同一类指标（思路同 go-kit / kratos 的 With(labelValues...)）：
//
//	var lookups = meter.Counter("cache.lookups", metrics.WithLabels("cache", "result"))
//	hit := metrics.Bind(lookups, slog.String("cache", "users"), slog.String("result", "hit"))
//	hit.Add(ctx, 1) // 热路径：Prometheus 后端直接命中预先取好的子指标，不再查 label
//
// Bind 会复制 attrs 切片，调用方可在返回后复用它。记录时传入的 attrs 会追加在绑定的 attrs 之后。
// 对于空 attrs 或 noop 句柄，Bind 直接返回 inst。
//
// 后端可实现 Bind(...Attr) T 预绑定标签。否则，Bind 为 Counter、UpDownCounter、
// Histogram 和 Gauge 在记录时合并属性。遇到其他 T 时，Bind 调用一次 [HandleError] 并返回 inst。
// 业务变量若声明为自定义 Add 接口，可显式调用 Bind[Counter](c, attrs...) 绑定计数器。
func Bind[T any](inst T, attrs ...Attr) T {
	instrument := any(inst)
	if instrument == nil {
		return inst
	}
	if _, noop := instrument.(noopInst); noop || len(attrs) == 0 {
		return inst
	}
	attrs = slices.Clone(attrs)
	if b, ok := instrument.(interface{ Bind(...Attr) T }); ok {
		return b.Bind(attrs...)
	}
	// 一个后端实现可能满足多个指标接口，因此按目标类型 T 选择包装。
	var bound any
	switch any((*T)(nil)).(type) {
	case *Counter, *UpDownCounter:
		bound = boundAdder{instrument.(Counter), attrs}
	case *Histogram:
		bound = boundRecorder{instrument.(Histogram), attrs}
	case *Gauge:
		bound = boundSetter{instrument.(Gauge), attrs}
	default:
		HandleError(fmt.Errorf("Bind[%v] requires Counter, UpDownCounter, Histogram, or Gauge as its type argument", reflect.TypeFor[T]()))
		return inst
	}
	return bound.(T)
}

func merge(bound, call []Attr) []Attr {
	return append(slices.Clip(bound), call...)
}

type boundAdder struct {
	inst  Counter
	attrs []Attr
}

func (b boundAdder) Add(ctx context.Context, v float64, a ...Attr) {
	b.inst.Add(ctx, v, merge(b.attrs, a)...)
}

type boundRecorder struct {
	inst  Histogram
	attrs []Attr
}

func (b boundRecorder) Record(ctx context.Context, v float64, a ...Attr) {
	b.inst.Record(ctx, v, merge(b.attrs, a)...)
}

type boundSetter struct {
	inst  Gauge
	attrs []Attr
}

func (b boundSetter) Set(ctx context.Context, v float64, a ...Attr) {
	b.inst.Set(ctx, v, merge(b.attrs, a)...)
}
