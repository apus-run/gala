package cache_test

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"testing"

	"github.com/apus-run/gala/components/observe/adapters/prommetric"
	"github.com/apus-run/gala/components/observe/examples/cache"
	"github.com/apus-run/gala/components/observe/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestCacheMetrics(t *testing.T) {
	ctx := t.Context()
	rec := newLookupProvider(t)
	c := cache.New("users", cache.WithMeterProvider(rec))
	c.Set(ctx, "k", 1)
	c.Get(ctx, "k")
	c.Get(ctx, "nope")
	const want = `# HELP cache_entries Number of cached entries.
# TYPE cache_entries gauge
cache_entries{cache="users"} 1
# HELP cache_lookups_total Cache lookups by result.
# TYPE cache_lookups_total counter
cache_lookups_total{cache="users",result="hit"} 1
cache_lookups_total{cache="users",result="miss"} 1
`
	if err := testutil.GatherAndCompare(rec.registry, strings.NewReader(want)); err != nil {
		t.Fatal(err)
	}
	c.Close()
	if n, err := testutil.GatherAndCount(rec.registry, "cache_entries"); err != nil || n != 0 {
		t.Fatalf("closed cache reported %d gauges, err = %v", n, err)
	}
}

// 应用可以按插件的 scope 静音，同时继续采集其他组件。
type muteScope struct {
	next  metrics.MeterProvider
	muted string
}

func (p muteScope) Meter(scope string) metrics.Meter {
	if scope == p.muted {
		return metrics.NoopMeterProvider().Meter(scope)
	}
	return p.next.Meter(scope)
}

func TestMuteCacheScope(t *testing.T) {
	rec := newLookupProvider(t)
	mp := muteScope{next: rec, muted: "github.com/apus-run/gala/components/observe/examples/cache"}
	c := cache.New("orders", cache.WithMeterProvider(mp))
	t.Cleanup(c.Close)
	c.Get(t.Context(), "A1")
	mp.Meter("checkout").Counter("orders.placed").Add(t.Context(), 1)

	if n, err := testutil.GatherAndCount(rec.registry, "cache_lookups_total", "cache_entries"); err != nil || n != 0 {
		t.Fatal("muted cache still produced metrics")
	}
	families, err := rec.registry.Gather()
	if err != nil || len(families) != 1 || families[0].GetName() != "orders_placed_total" ||
		len(families[0].Metric) != 1 || families[0].Metric[0].GetCounter().GetValue() != 1 {
		t.Fatalf("checkout counter = %v, err = %v", families, err)
	}
}

func TestCachePrebindAcrossProviders(t *testing.T) {
	ctx := t.Context()
	metrics.SetMeterProvider(nil)
	t.Cleanup(func() { metrics.SetMeterProvider(nil) })
	users := cache.New("users")
	t.Cleanup(users.Close)
	users.Set(ctx, "present", 1)
	users.Get(ctx, "missing") // 装配前的 miss 留在 noop。

	exercise := func(p *lookupProvider, extraKey string) {
		metrics.SetMeterProvider(p)
		for _, key := range []string{"present", "missing", "present", "missing", extraKey} {
			users.Get(ctx, key)
		}
	}
	a, b := newLookupProvider(t), newLookupProvider(t)
	exercise(a, "present")
	exercise(b, "missing")

	check := func(t *testing.T, p *lookupProvider, hits, misses int) {
		t.Helper()
		if want := map[string]int{"hit": 1, "miss": 1}; !maps.Equal(p.binds, want) {
			t.Errorf("Bind calls by result = %v, want %v", p.binds, want)
		}
		if p.adds != hits+misses || p.addAttrs != 0 {
			t.Errorf("got %d Add calls with %d attributes, want %d calls with zero attributes", p.adds, p.addAttrs, hits+misses)
		}
		const want = `# HELP cache_lookups_total Cache lookups by result.
# TYPE cache_lookups_total counter
cache_lookups_total{cache="users",result="hit"} %d
cache_lookups_total{cache="users",result="miss"} %d
`
		if err := testutil.GatherAndCompare(p.registry, strings.NewReader(fmt.Sprintf(want, hits, misses)), "cache_lookups_total"); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("ProviderA", func(t *testing.T) { check(t, a, 3, 2) })
	t.Run("ProviderB", func(t *testing.T) { check(t, b, 2, 3) })
}

type lookupProvider struct {
	*prommetric.Provider
	registry *prometheus.Registry
	t        *testing.T
	binds    map[string]int
	adds     int
	addAttrs int
}

func newLookupProvider(t *testing.T) *lookupProvider {
	reg := prometheus.NewRegistry()
	return &lookupProvider{Provider: prommetric.New(reg), registry: reg, t: t, binds: make(map[string]int)}
}

func (p *lookupProvider) Meter(scope string) metrics.Meter {
	return lookupMeter{p.Provider.Meter(scope), p}
}

type lookupMeter struct {
	metrics.Meter
	p *lookupProvider
}

func (m lookupMeter) Counter(name string, opts ...metrics.Option) metrics.Counter {
	counter := m.Meter.Counter(name, opts...)
	if name == "cache.lookups" {
		return lookupCounter{counter, m.p}
	}
	return counter
}

type lookupCounter struct {
	metrics.Counter
	p *lookupProvider
}

func (c lookupCounter) Bind(attrs ...slog.Attr) metrics.Counter {
	native, ok := c.Counter.(interface {
		Bind(...slog.Attr) metrics.Counter
	})
	if !ok {
		c.p.t.Fatalf("Prometheus counter %T has no native Bind", c.Counter)
	}
	var result string
	for _, attr := range attrs {
		if attr.Key == "result" {
			result = attr.Value.String()
		}
	}
	c.p.binds[result]++
	c.Counter = native.Bind(attrs...)
	return c
}

func (c lookupCounter) Add(ctx context.Context, v float64, attrs ...slog.Attr) {
	c.p.adds++
	c.p.addAttrs += len(attrs)
	c.Counter.Add(ctx, v, attrs...)
}
