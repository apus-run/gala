package cache_test

import (
	"testing"

	"github.com/apus-run/gala/components/observe/examples/cache"
	"github.com/apus-run/gala/components/observe/metrics"
	"github.com/apus-run/gala/components/observe/metrics/metricstest"
)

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
	rec := metricstest.New()
	mp := muteScope{next: rec, muted: "github.com/apus-run/gala/components/observe/examples/cache"}
	c := cache.New("orders", cache.WithMeterProvider(mp))
	t.Cleanup(c.Close)
	c.Get(t.Context(), "A1")
	mp.Meter("checkout").Counter("orders.placed").Add(t.Context(), 1)

	if len(rec.Points("cache.lookups")) != 0 || len(rec.Points("cache.entries")) != 0 {
		t.Fatal("muted cache still produced metrics")
	}
	if rec.Sum("orders.placed") != 1 {
		t.Fatal("checkout counter missing")
	}
}
