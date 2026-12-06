// Package cache 是一个只需要 metrics 的插件示例：只 import metrics，不知道 tracing 的存在。
//
// 演示两类指标：
//   - 同步指标 + Bind：命中/未命中在热路径上，创建时就把 label 绑定好。
//   - 回调指标：条目数是"状态"，采集时读 len(map)，不需要在每次写入时维护计数。
//
// 默认跟随全局 MeterProvider，也允许通过 Option 注入（测试或多租户场景）。
// 没有装配任何后端时一切都是 noop，组件照常工作。
package cache

import (
	"context"
	"log/slog"
	"sync"

	"github.com/apus-run/gala/components/observe/metrics"
)

const scope = "github.com/apus-run/gala/components/observe/examples/cache"

type Cache struct {
	mu   sync.RWMutex
	data map[string]any

	hit, miss metrics.Counter
	entries   metrics.Registration
}

type Option func(*options)

type options struct{ mp metrics.MeterProvider }

// WithMeterProvider 注入 MeterProvider；不传或传 nil 时使用 metrics.GlobalMeterProvider()。
func WithMeterProvider(mp metrics.MeterProvider) Option {
	return func(o *options) {
		if mp != nil {
			o.mp = mp
		}
	}
}

func New(name string, opts ...Option) *Cache {
	o := options{mp: metrics.GlobalMeterProvider()}
	for _, f := range opts {
		f(&o)
	}
	m := o.mp.Meter(scope)
	cacheLabel := slog.String("cache", name)

	lookups := m.Counter("cache.lookups",
		metrics.WithDescription("Cache lookups by result."),
		metrics.WithUnit("{lookup}"),
		metrics.WithLabels("cache", "result"))

	c := &Cache{
		data: map[string]any{},
		hit:  metrics.Bind(lookups, cacheLabel, slog.String("result", "hit")),
		miss: metrics.Bind(lookups, cacheLabel, slog.String("result", "miss")),
	}
	c.entries = m.ObservableGauge("cache.entries", func(_ context.Context, ob metrics.Observer) error {
		c.mu.RLock()
		n := len(c.data)
		c.mu.RUnlock()
		ob.Observe(float64(n), cacheLabel)
		return nil
	}, metrics.WithDescription("Number of cached entries."), metrics.WithUnit("{entry}"), metrics.WithLabels("cache"))
	return c
}

// Close 注销回调指标。多实例场景（每个租户一个 Cache）必须调用，否则旧实例会继续被采集。
func (c *Cache) Close() { c.entries.Unregister() }

func (c *Cache) Get(ctx context.Context, key string) (any, bool) {
	c.mu.RLock()
	v, ok := c.data[key]
	c.mu.RUnlock()
	if ok {
		c.hit.Add(ctx, 1)
	} else {
		c.miss.Add(ctx, 1)
	}
	return v, ok
}

func (c *Cache) Set(_ context.Context, key string, v any) {
	c.mu.Lock()
	c.data[key] = v
	c.mu.Unlock()
}
