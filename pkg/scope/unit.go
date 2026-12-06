// 工作单元的边界由调用入口决定。每次 MQ 投递都调用 New(parent)，即使是同一条消息重投。
// 下游沿用入口返回的 ctx。一个函数也可以独立作为入口时，可用 Ensure 复用已有单元，
// 或在缺少单元时创建一个。新单元继承父 ctx 的 deadline、取消信号和时钟。
//
// Store / Load 适合用包私有的可比较键共享临时值。缺少工作单元时 Store 会 panic，
// Load 返回未命中。组件需要工作单元私有状态时，可用 Local 在包级创建一次访问器，
// 各单元首次访问时各自初始化。共享的值若可变，调用方负责同步对值本身的并发读写。

package scope

import (
	"context"
	"sync"
)

type unitKey struct{}

// A unit owns the temporary state of one request or job attempt.
type unit struct {
	cache sync.Map
	memos memoTable
}

// New starts a fresh unit, inheriting the parent's deadline, cancellation,
// clock and other context values. Cached values and computations start empty.
func New(parent context.Context) context.Context {
	return context.WithValue(parent, unitKey{}, new(unit))
}

func unitFrom(ctx context.Context) *unit {
	u, _ := ctx.Value(unitKey{}).(*unit)
	return u
}

// Ensure returns ctx if it already has a unit, otherwise it starts one.
func Ensure(ctx context.Context) context.Context {
	if unitFrom(ctx) != nil {
		return ctx
	}
	return New(ctx)
}

// Store saves a temporary value under a comparable key. It panics if ctx has
// no work unit. Prefer package-specific key types when sharing a context.
func Store(ctx context.Context, key, value any) {
	u := unitFrom(ctx)
	if u == nil {
		panic("scope: Store requires a work unit")
	}
	u.cache.Store(key, value)
}

// Load reports whether the current unit contains a value of type T for key.
func Load[T any](ctx context.Context, key any) (T, bool) {
	if u := unitFrom(ctx); u != nil {
		value, _ := u.cache.Load(key)
		result, ok := value.(T)
		return result, ok
	}
	var zero T
	return zero, false
}

// Local returns an accessor for private component state. Declare it once per
// component. Its initializer runs once per unit, even on concurrent first use.
// Outside a work unit the accessor returns the zero value without initializing.
func Local[T any](init func() T) func(context.Context) T {
	id := new(byte)
	return func(ctx context.Context) T {
		u := unitFrom(ctx)
		if u == nil {
			var zero T
			return zero
		}
		entry, ok := u.cache.Load(id)
		if !ok {
			entry, _ = u.cache.LoadOrStore(id, sync.OnceValue(init))
		}
		return entry.(func() T)()
	}
}
