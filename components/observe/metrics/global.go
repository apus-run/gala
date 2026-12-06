package metrics

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"

	"github.com/apus-run/gala/pkg/lazy"
)

// 全局 MeterProvider，延迟绑定：
//
//	var calls = metrics.GetMeter("mypkg").Counter("mypkg.calls") // 包级变量，此时还没装配
//	func main() { metrics.SetMeterProvider(prommetric.New(reg)) } // 之后装配，calls 自动跟随
//
// 同步指标在记录时通过两次原子读取检查绑定，Provider 未变时复用缓存的指标。
// 回调指标在 SetMeterProvider 时从旧 Provider 注销、在新 Provider 上重新注册。

var globalMP = lazy.NewGlobal[MeterProvider](noopProvider{})

// SetMeterProvider 设置全局 MeterProvider；nil 恢复 noop。
// 切换期间若有后端注册尚未返回，过期的句柄会在注册返回时注销。
func SetMeterProvider(mp MeterProvider) {
	switch mp.(type) {
	case nil:
		mp = noopProvider{}
	case globalMeterProvider:
		return // 防止自引用导致无限递归
	}
	observables.mu.Lock()
	globalMP.Set(mp)
	observables.generation++
	generation := observables.generation
	regs := slices.Collect(maps.Keys(observables.regs))
	observables.mu.Unlock()

	for _, r := range regs {
		r.rebind(mp, generation)
	}
}

// GlobalMeterProvider 返回跟随全局设置的 MeterProvider，作为组件的默认值。
func GlobalMeterProvider() MeterProvider { return globalMeterProvider{} }

// GetMeter 是 GlobalMeterProvider().Meter(scope) 的简写。
func GetMeter(scope string) Meter { return globalMeter{scope} }

type globalMeterProvider struct{}

func (globalMeterProvider) Meter(scope string) Meter { return globalMeter{scope} }

type globalMeter struct{ scope string }

// ---- 同步指标 ----

// global 是随全局 Provider 重建的指标。build 保留下来，Bind 时在它外面再包一层。
type global[T any] struct {
	build func(MeterProvider) T
	v     *lazy.Value[MeterProvider, T]
}

func newGlobal[T any](build func(MeterProvider) T) global[T] {
	return global[T]{build: build, v: lazy.New(globalMP, build)}
}

// Snapshot 取得同步指标当前绑定的后端实例，用于让成对的记录落在同一 Provider。
// 直接由后端创建的指标会原样返回。
func Snapshot[T any](inst T) T {
	if g, ok := any(inst).(interface{ snapshot() any }); ok {
		if current, ok := g.snapshot().(T); ok {
			return current
		}
	}
	return inst
}

func (g global[T]) snapshot() any { return g.v.Get() }

func (g global[T]) bound(attrs []slog.Attr) global[T] {
	return newGlobal(func(mp MeterProvider) T { return Bind(g.build(mp), attrs...) })
}

func (m globalMeter) Counter(name string, opts ...Option) Counter {
	opts = slices.Clone(opts)
	return globalCounter{newGlobal(func(mp MeterProvider) Counter { return mp.Meter(m.scope).Counter(name, opts...) })}
}
func (m globalMeter) UpDownCounter(name string, opts ...Option) UpDownCounter {
	opts = slices.Clone(opts)
	return globalUpDown{newGlobal(func(mp MeterProvider) UpDownCounter { return mp.Meter(m.scope).UpDownCounter(name, opts...) })}
}
func (m globalMeter) Histogram(name string, opts ...Option) Histogram {
	opts = slices.Clone(opts)
	return globalHistogram{newGlobal(func(mp MeterProvider) Histogram { return mp.Meter(m.scope).Histogram(name, opts...) })}
}
func (m globalMeter) Gauge(name string, opts ...Option) Gauge {
	opts = slices.Clone(opts)
	return globalGauge{newGlobal(func(mp MeterProvider) Gauge { return mp.Meter(m.scope).Gauge(name, opts...) })}
}

type (
	globalCounter   struct{ global[Counter] }
	globalUpDown    struct{ global[UpDownCounter] }
	globalHistogram struct{ global[Histogram] }
	globalGauge     struct{ global[Gauge] }
)

// 首次绑定可能需要 SDK 的采集锁，此时交回采集回调在返回后处理。
func recordUnbound[T any](bind func() T, ctx context.Context, v float64, attrs []Attr, record func(T, context.Context, float64, ...Attr)) {
	if ctx != nil {
		if c, ok := ctx.Value(collectionKey{}).(*collection); ok {
			owned := slices.Clone(attrs)
			if c.deferRecord(func() { record(bind(), ctx, v, owned...) }) {
				return
			}
		}
	}
	record(bind(), ctx, v, attrs...)
}

func (c globalCounter) Add(ctx context.Context, v float64, a ...slog.Attr) {
	if inst, bind := c.v.Lookup(); bind == nil {
		inst.Add(ctx, v, a...)
	} else {
		recordUnbound(bind, ctx, v, a, Counter.Add)
	}
}
func (c globalUpDown) Add(ctx context.Context, v float64, a ...slog.Attr) {
	if inst, bind := c.v.Lookup(); bind == nil {
		inst.Add(ctx, v, a...)
	} else {
		recordUnbound(bind, ctx, v, a, UpDownCounter.Add)
	}
}
func (h globalHistogram) Record(ctx context.Context, v float64, a ...slog.Attr) {
	if inst, bind := h.v.Lookup(); bind == nil {
		inst.Record(ctx, v, a...)
	} else {
		recordUnbound(bind, ctx, v, a, Histogram.Record)
	}
}
func (g globalGauge) Set(ctx context.Context, v float64, a ...slog.Attr) {
	if inst, bind := g.v.Lookup(); bind == nil {
		inst.Set(ctx, v, a...)
	} else {
		recordUnbound(bind, ctx, v, a, Gauge.Set)
	}
}

// Bind 让全局指标的绑定也能跟随 Provider 切换。
func (c globalCounter) Bind(a ...slog.Attr) Counter      { return globalCounter{c.bound(a)} }
func (c globalUpDown) Bind(a ...slog.Attr) UpDownCounter { return globalUpDown{c.bound(a)} }
func (h globalHistogram) Bind(a ...slog.Attr) Histogram  { return globalHistogram{h.bound(a)} }
func (g globalGauge) Bind(a ...slog.Attr) Gauge          { return globalGauge{g.bound(a)} }

// ---- 回调指标 ----

var observables = struct {
	mu         sync.Mutex
	generation uint64
	regs       map[*globalReg]Registration // nil 表示登记仍有效，后端句柄尚未就绪。
}{regs: make(map[*globalReg]Registration)}

type globalReg struct {
	register func(MeterProvider) Registration
}

func (r *globalReg) Unregister() {
	observables.mu.Lock()
	inner := observables.regs[r]
	delete(observables.regs, r)
	observables.mu.Unlock()
	if inner != nil {
		inner.Unregister()
	}
}

// swap 只替换当前代仍在登记的句柄。取走旧句柄的一方负责在锁外注销它。
func (r *globalReg) swap(generation uint64, next Registration) (Registration, bool) {
	observables.mu.Lock()
	defer observables.mu.Unlock()
	old, active := observables.regs[r]
	if !active || generation != observables.generation {
		return nil, false
	}
	observables.regs[r] = next
	return old, true
}

func (r *globalReg) rebind(mp MeterProvider, generation uint64) {
	for {
		old, current := r.swap(generation, nil)
		if !current {
			return
		}
		if old == nil {
			break
		}
		old.Unregister() // 后端可能再次切换 Provider 或注销 r，返回后重新检查。
	}
	next := r.register(mp)
	if _, current := r.swap(generation, next); !current && next != nil {
		next.Unregister()
	}
}

func registerGlobal(register func(MeterProvider) Registration) (reg Registration) {
	r := &globalReg{register: register}
	observables.mu.Lock()
	observables.regs[r] = nil
	mp, generation := globalMP.Load(), observables.generation
	observables.mu.Unlock()

	defer func() {
		if reg == nil { // 初次绑定 panic 时，调用方拿不到注销句柄。
			r.Unregister()
		}
	}()
	r.rebind(mp, generation)
	return r
}

func (m globalMeter) ObservableGauge(name string, cb Callback, opts ...Option) Registration {
	if cb == nil {
		HandleError(fmt.Errorf("metrics: %s: nil callback", name))
		return NoopRegistration
	}
	opts = slices.Clone(opts)
	return registerGlobal(func(mp MeterProvider) Registration { return mp.Meter(m.scope).ObservableGauge(name, cb, opts...) })
}

func (m globalMeter) ObservableCounter(name string, cb Callback, opts ...Option) Registration {
	if cb == nil {
		HandleError(fmt.Errorf("metrics: %s: nil callback", name))
		return NoopRegistration
	}
	opts = slices.Clone(opts)
	return registerGlobal(func(mp MeterProvider) Registration { return mp.Meter(m.scope).ObservableCounter(name, cb, opts...) })
}
