package main

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apus-run/gala/components/task/cron"
	"github.com/apus-run/gala/components/task/job"
	"github.com/apus-run/gala/pkg/scope"
)

func TestMorningBriefStartsFreshScope(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type markerKey struct{}
		type tenantKey struct{}
		appCtx := scope.New(context.WithValue(t.Context(), tenantKey{}, "orders"))
		scope.Store(appCtx, markerKey{}, "parent")

		registry := job.NewRegistry()
		type observation struct {
			firedAt time.Time
			tenant  any
			marker  string
		}
		runs := make(chan observation, 2)
		if err := registry.Register(briefName, func(ctx context.Context) error {
			firedAt := time.Now().UTC()
			marker, _ := scope.Load[string](ctx, markerKey{})
			scope.Store(ctx, markerKey{}, "previous run")
			runs <- observation{firedAt: firedAt, tenant: ctx.Value(tenantKey{}), marker: marker}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		c := cron.New()
		if err := addMorningBrief(appCtx, c, registry); err != nil {
			t.Fatal(err)
		}
		c.Start()
		defer func() {
			if err := c.Shutdown(context.Background()); err != nil {
				t.Error(err)
			}
		}()

		// The synctest clock starts on Saturday, 2000-01-01 UTC.
		monday := time.Date(2000, time.January, 3, 9, 0, 0, 0, time.UTC)
		for i, want := range []time.Time{monday, monday.AddDate(0, 0, 1)} {
			n := i + 1
			select {
			case got := <-runs:
				if !got.firedAt.Equal(want) {
					t.Errorf("run %d fired at %s, want %s", n, got.firedAt, want)
				}
				if got.tenant != "orders" || got.marker != "" {
					t.Fatalf("run %d saw tenant %v and scope marker %q", n, got.tenant, got.marker)
				}
			case <-time.After(4 * 24 * time.Hour): // covers a weekend on the virtual clock
				t.Fatalf("missing scheduled run %d", n)
			}
		}
	})
}
