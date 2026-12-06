package scope_test

import (
	"context"
	"database/sql"
	"sync"
	"testing"

	"github.com/apus-run/gala/pkg/scope"
)

func TestDatabaseWrites(t *testing.T) {
	ctx, orders := scope.WatchDatabaseWrites(t.Context(), "commerce:orders", false)
	ctx, billing := scope.WatchDatabaseWrites(ctx, "billing:orders", true)
	if orders.ReadFromWriter() || orders.Written() || !billing.ReadFromWriter() || billing.Written() {
		t.Fatal("initial read preference and current write flag must be independent")
	}

	child, cancel := context.WithCancel(ctx)
	defer cancel()
	scope.DatabaseWritesFor(child, "commerce:orders").MarkWritten()
	if !orders.Written() || orders.ReadFromWriter() || billing.Written() {
		t.Fatal("marking orders changed the read preference or the wrong database")
	}
	_, again := scope.WatchDatabaseWrites(child, "commerce:orders", true)
	if again != orders || again.ReadFromWriter() || !again.Written() {
		t.Fatal("watching orders twice replaced its entry preference or write flag")
	}
	next := scope.New(child)
	if scope.DatabaseWritesFor(next, "commerce:orders") != nil {
		t.Fatal("a fresh unit inherited the previous request's write")
	}
	_, nextOrders := scope.WatchDatabaseWrites(next, "commerce:orders", orders.Written())
	if !nextOrders.ReadFromWriter() || nextOrders.Written() {
		t.Fatal("a read-only follow-up request would renew its write window")
	}
}

func TestDatabaseWritesByPool(t *testing.T) {
	primary, other := new(sql.DB), new(sql.DB)
	ctx, byName := scope.WatchDatabaseWrites(t.Context(), "commerce:orders", true)
	ctx, byPool := scope.WatchDatabaseWrites(ctx, primary, false)
	ctx, byOther := scope.WatchDatabaseWrites(ctx, other, false)
	scope.DatabaseWritesFor(ctx, primary).MarkWritten()
	_, again := scope.WatchDatabaseWrites(ctx, primary, true)
	if again != byPool || !again.Written() || again.ReadFromWriter() {
		t.Fatal("watching the same pool did not preserve its state")
	}
	if byName.Written() || byOther.Written() || scope.DatabaseWritesFor(ctx, other) != byOther {
		t.Fatal("pool write affected another tracker")
	}
	if scope.DatabaseWritesFor(scope.New(ctx), primary) != nil {
		t.Fatal("new unit inherited a pool tracker")
	}
	var missing *sql.DB
	next, tracker := scope.WatchDatabaseWrites(ctx, missing, true)
	if next != ctx || tracker != nil || scope.DatabaseWritesFor(ctx, missing) != nil {
		t.Fatal("nil pool registered a tracker")
	}
}

func TestDatabaseWritesOptional(t *testing.T) {
	for _, ctx := range []context.Context{t.Context(), scope.New(t.Context())} {
		w := scope.DatabaseWritesFor(ctx, "commerce:unwatched")
		w.MarkWritten()
		if w != nil || w.Written() || w.ReadFromWriter() {
			t.Fatal("unwatched database has active signals")
		}
	}
}

func TestWatchDatabaseWritesConcurrent(t *testing.T) {
	ctx := scope.New(t.Context())
	var results [16]*scope.DatabaseWrites
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() {
			_, results[i] = scope.WatchDatabaseWrites(ctx, "commerce:orders", false)
			results[i].MarkWritten()
			if !scope.DatabaseWritesFor(ctx, "commerce:orders").Written() {
				t.Error("committed write lost during registration")
			}
		})
	}
	wg.Wait()
	for _, w := range results {
		if w != results[0] {
			t.Fatal("concurrent watchers received different trackers")
		}
	}
}
