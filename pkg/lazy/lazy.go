// Package lazy 提供可替换的源值，以及在源值更新后按需重建的派生值。
package lazy

import "sync/atomic"

// Global 保存可并发读取和替换的源值。调用 Load 前需用 NewGlobal 或 Set 初始化。
type Global[P any] struct{ ptr atomic.Pointer[snapshot[P]] }

type snapshot[P any] struct {
	value P
	_     byte // 即使 P 的大小为零，每次发布的快照也有独立地址。
}

// NewGlobal 创建持有 initial 的源值。
func NewGlobal[P any](initial P) *Global[P] {
	g := &Global[P]{}
	g.Set(initial)
	return g
}

// Set 发布新的源值快照。每次调用都会使之前的派生缓存失效，即使传入相同的值。
func (g *Global[P]) Set(p P) { g.ptr.Store(&snapshot[P]{value: p}) }

// Load 返回当前源值。
func (g *Global[P]) Load() P { return g.ptr.Load().value }

// Value 缓存从 Global 派生的值。使用 New 创建。
type Value[P, T any] struct {
	g     *Global[P]
	build func(P) T
	cur   atomic.Pointer[entry[P, T]]
}

type entry[P, T any] struct {
	source *snapshot[P]
	value  T
}

// New 创建派生值，由 Get 按需调用 build。并发调用 Get 时可能针对同一源值
// 多次调用 build，因此 build 应可安全地并发、重复执行。
func New[P, T any](g *Global[P], build func(P) T) *Value[P, T] {
	return &Value[P, T]{g: g, build: build}
}

// Get 返回基于本次读取到的源值构建的结果。缓存命中时只需两次原子读取，
// 分别取得源值快照指针和缓存条目指针。
func (v *Value[P, T]) Get() T {
	value, bind := v.Lookup()
	if bind != nil {
		return bind()
	}
	return value
}

// Lookup 命中时返回缓存值和 nil。未命中时返回零值和一个绑定函数，
// 调用它会基于本次读取的源值构建结果，即使期间有新的 Set。
func (v *Value[P, T]) Lookup() (T, func() T) {
	source := v.g.ptr.Load()
	if cached := v.cur.Load(); cached != nil && cached.source == source {
		return cached.value, nil
	}
	var zero T
	return zero, func() T {
		cached := v.cur.Load()
		if cached != nil && cached.source == source {
			return cached.value
		}
		value := v.build(source.value)
		if v.g.ptr.Load() == source {
			v.cur.CompareAndSwap(cached, &entry[P, T]{source: source, value: value})
		}
		return value
	}
}
