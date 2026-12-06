package cache_test

import (
	"testing"

	"github.com/apus-run/gala/components/observe/examples/cache"
	"github.com/apus-run/gala/components/observe/metrics/metricstest"
)

func TestCacheMetrics(t *testing.T) {
	ctx := t.Context()
	rec := metricstest.New()
	c := cache.New("users", cache.WithMeterProvider(rec))
	c.Set(ctx, "k", 1)
	c.Get(ctx, "k")
	c.Get(ctx, "nope")
	if rec.Sum("cache.lookups", "cache=users", "result=hit") != 1 || rec.Sum("cache.lookups", "cache=users", "result=miss") != 1 {
		t.Fatalf("%+v", rec.Points("cache.lookups"))
	}
	if rec.Sum("cache.entries", "cache=users") != 1 {
		t.Fatalf("entries: %+v", rec.Points("cache.entries"))
	}
	c.Close()
	if len(rec.Points("cache.entries")) != 0 {
		t.Fatal("closed cache still reported")
	}
}
