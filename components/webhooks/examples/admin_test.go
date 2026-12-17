package main

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	w "github.com/apus-run/gala/components/webhooks"
	whdb "github.com/apus-run/gala/components/webhooks/provider/db"
)

func TestDatabaseAdmin(t *testing.T) {
	for _, kind := range []string{"sqlite", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t, w.StoreConfig{}, kind)
			s := f.store.(*whdb.Store)
			ctx := f.ctx
			admin, other := s.Tenant("merchant"), s.Tenant("other")
			ep, err := admin.CreateEndpoint(ctx, whdb.Endpoint{URL: "https://example.org/v1", Status: whdb.EndpointPaused, EventTypes: []string{"invoice.paid"}})
			f.check(err)
			if ep.ID == "" || len(ep.Secrets) != 1 || w.ValidateSecret(ep.Secrets[0].Value()) != nil {
				t.Fatal("missing generated endpoint ID or key")
			}
			if _, err := other.Endpoint(ctx, ep.ID); !errors.Is(err, w.ErrNotFound) {
				t.Fatal("cross-tenant endpoint read", err)
			}
			if _, err := other.RotateSecret(ctx, ep.ID, 0); !errors.Is(err, w.ErrNotFound) {
				t.Fatal("cross-tenant rotation", err)
			}
			if _, err := s.Tenant(" ").Endpoints(ctx); !errors.Is(err, w.ErrNotFound) {
				t.Fatal("empty tenant", err)
			}
			if list, err := admin.Endpoints(ctx); err != nil || len(list) != 1 || len(list[0].Secrets) != 0 {
				t.Fatal("endpoint list exposed credentials", err)
			}
			first := f.publish(event("merchant", "one"))
			f.blocked(request(), first)
			rotated, err := admin.RotateSecret(ctx, ep.ID, time.Hour)
			f.check(err)
			keys, err := admin.Endpoint(ctx, ep.ID)
			f.check(err)
			if len(keys.Secrets) != 2 || keys.Secrets[0].Value() != rotated || keys.Secrets[1].Value() != ep.Secrets[0].Value() || !keys.Secrets[1].ExpiresAt.Equal(f.now().Add(time.Hour)) {
				t.Fatal("rotation did not preserve old key during overlap")
			}
			fresh, err := admin.RotateSecret(ctx, ep.ID, 0)
			f.check(err)
			change := whdb.EndpointUpdate{Status: new(whdb.EndpointActive), URL: new("https://example.org/v2")}
			if _, err := other.UpdateEndpoint(ctx, ep.ID, change); !errors.Is(err, w.ErrNotFound) {
				t.Fatal("cross-tenant edit", err)
			}
			updated, err := admin.UpdateEndpoint(ctx, ep.ID, change)
			f.check(err)
			if !slices.Equal(updated.EventTypes, ep.EventTypes) || updated.URL != *change.URL {
				t.Fatal("partial update lost configuration")
			}
			d := f.take()
			if d.ID != first || d.Endpoint.URL != updated.URL || len(d.Endpoint.Secrets) != 1 || d.Endpoint.Secrets[0].Value() != fresh {
				t.Fatal("claim used old URL or revoked key")
			}
			fail := func(d *w.Delivery) {
				f.check(s.Complete(ctx, d, w.Attempt{StatusCode: 500}, w.Outcome{Action: w.Exhaust}))
			}
			fail(d)
			if _, err := other.Attempts(ctx, first); !errors.Is(err, w.ErrNotFound) {
				t.Fatal("cross-tenant history", err)
			}
			if err := other.Replay(ctx, first); !errors.Is(err, w.ErrNotFound) {
				t.Fatal("cross-tenant replay", err)
			}
			if n, err := other.ReplayFailed(ctx, ep.ID, time.Time{}); err != nil || n != 0 {
				t.Fatal("cross-tenant batch replay", n, err)
			}
			var hints []string
			s.OnPublish(func(ids []string) { hints = append(hints, ids...) })
			abort := errors.New("rollback replay")
			err = s.Transaction(ctx, func(tx context.Context) error {
				if err := admin.Replay(tx, first); err != nil {
					return err
				}
				return abort
			})
			if !errors.Is(err, abort) || len(hints) != 0 {
				t.Fatal("replay escaped rollback", err)
			}
			f.blocked(request())
			f.check(admin.Replay(ctx, first))
			if !slices.Equal(hints, []string{first}) {
				t.Fatal("missing replay notification", hints)
			}
			if err := admin.Replay(ctx, first); !errors.Is(err, w.ErrNotFound) {
				t.Fatal("replayed pending delivery", err)
			}
			retry := f.take()
			if retry.Attempts != 0 || retry.ID != first || !retry.Event.Equal(d.Event) {
				t.Fatal("replay lost identity or budget")
			}
			fail(retry)
			f.advance(time.Second)
			f.publish(event("merchant", "two"))
			f.succeed(f.take())
			if n, err := admin.ReplayFailed(ctx, ep.ID, f.now()); err != nil || n != 0 {
				t.Fatal("ignored replay cutoff", n, err)
			}
			if n, err := admin.ReplayFailed(ctx, ep.ID, time.Time{}); err != nil || n != 1 {
				t.Fatal("failed replay", n, err)
			}
			f.succeed(f.take())
			history, err := admin.Attempts(ctx, first)
			if err != nil || len(history) != 3 || history[2].Outcome.Action != w.Succeed {
				t.Fatal("lost previous receipts", history, err)
			}
			list, err := admin.Deliveries(ctx, whdb.DeliveryFilter{Status: whdb.DeliverySucceeded, EndpointID: ep.ID})
			if err != nil || len(list) != 2 || list[1].ID != first || list[1].Attempts != 1 {
				t.Fatal("wrong status or cycle count", list, err)
			}
			pending := f.publish(event("merchant", "pending"))
			inflight := f.take()
			f.advance(time.Minute)
			f.check(s.Purge(ctx, f.now()))
			if _, err := admin.Attempts(ctx, first); !errors.Is(err, w.ErrNotFound) {
				t.Fatal("terminal delivery not purged", err)
			}
			if _, err := s.DeliveryIDs(ctx, d.Event.Key()); !errors.Is(err, w.ErrNotFound) {
				t.Fatal("unreferenced event not purged", err)
			}
			if got := f.take(); got.ID != pending || got.ID != inflight.ID {
				t.Fatal("purge removed unfinished delivery")
			}
		})
	}
}

func TestDatabaseInbox(t *testing.T) {
	for _, kind := range []string{"sqlite", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t, w.StoreConfig{}, kind)
			s := f.store.(*whdb.Store)
			e := event("a", "effect")
			abort := errors.New("rollback")
			err := s.Once(f.ctx, "tenant:a", "evt", func(ctx context.Context) error {
				if err := s.Publish(ctx, e); err != nil {
					return err
				}
				return abort
			})
			if !errors.Is(err, abort) {
				t.Fatal(err)
			}
			if _, err := s.DeliveryIDs(f.ctx, e.Key()); !errors.Is(err, w.ErrNotFound) {
				t.Fatal("effect escaped transaction", err)
			}
			var runs atomic.Int32
			fn := func(ctx context.Context) error { runs.Add(1); return s.Publish(ctx, e) }
			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					if err := s.Once(f.ctx, "tenant:a", "evt", fn); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			if runs.Load() != 1 {
				t.Fatal("callback count", runs.Load())
			}
			f.advance(time.Second)
			f.check(s.Once(f.ctx, "tenant:b", "evt", fn))
			f.check(s.Purge(f.ctx, f.now()))
			f.check(s.Once(f.ctx, "tenant:a", "evt", fn))
			f.check(s.Once(f.ctx, "tenant:b", "evt", fn))
			if runs.Load() != 3 {
				t.Fatal("incorrect deduplication scope or retention", runs.Load())
			}
			f.succeed(f.take())
		})
	}
}

func TestAdminDisablesOnlyWaitingDeliveries(t *testing.T) {
	for _, kind := range []string{"sqlite", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t, w.StoreConfig{}, kind)
			s := f.store.(*whdb.Store)
			admin := s.Tenant("a")
			inflight := f.publish(event("a", "one"))
			d := f.take()
			waiting := f.publish(event("a", "two"))
			_, err := admin.UpdateEndpoint(f.ctx, "ep-a", whdb.EndpointUpdate{Status: new(whdb.EndpointDisabled)})
			f.check(err)
			rows, err := admin.Deliveries(f.ctx, whdb.DeliveryFilter{Status: whdb.DeliveryFailed})
			f.check(err)
			if len(rows) != 1 || rows[0].ID != waiting || rows[0].Attempts != 0 {
				t.Fatal("waiting deliveries", rows)
			}
			f.succeed(d)
			if d.ID != inflight {
				t.Fatal("wrong inflight delivery")
			}
			unmatched := event("a", "three")
			f.check(s.Publish(f.ctx, unmatched))
			ids, err := s.DeliveryIDs(f.ctx, unmatched.Key())
			f.check(err)
			if len(ids) != 0 {
				t.Fatal("disabled endpoint received new events")
			}
			_, err = admin.UpdateEndpoint(f.ctx, "ep-a", whdb.EndpointUpdate{Status: new(whdb.EndpointActive)})
			f.check(err)
			f.blocked(request())
			n, err := admin.ReplayFailed(f.ctx, "ep-a", time.Time{})
			if err != nil || n != 1 {
				t.Fatal(n, err)
			}
			if d := f.take(); d.ID != waiting || d.Attempts != 0 {
				t.Fatal(d)
			}
		})
	}
}

// A 410 suspends the queue for compatibility. Explicit administrative
// disablement must still be able to retire that backlog without reopening it.
func TestAdminRetiresSuspendedBacklog(t *testing.T) {
	for _, kind := range []string{"sqlite", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t, w.StoreConfig{MaxInFlight: 2}, kind)
			s := f.store.(*whdb.Store)
			admin := s.Tenant("a")
			first := f.publish(event("a", "gone"))
			inflight := f.publish(event("a", "inflight"))
			waiting := f.publish(event("a", "waiting"))
			a, b := f.take(), f.take()
			if a.ID != first || b.ID != inflight {
				t.Fatal("setup")
			}
			f.check(s.Complete(f.ctx, a, w.Attempt{StatusCode: 410}, w.Outcome{Action: w.DisableEndpoint}))
			disable := func() {
				_, err := admin.UpdateEndpoint(f.ctx, "ep-a", whdb.EndpointUpdate{Status: new(whdb.EndpointDisabled)})
				f.check(err)
			}
			checkPending := func(want ...string) {
				t.Helper()
				list, err := admin.Deliveries(f.ctx, whdb.DeliveryFilter{Status: whdb.DeliveryPending})
				f.check(err)
				var pending []string
				for _, d := range list {
					pending = append(pending, d.ID)
				}
				if !slices.Equal(pending, want) {
					t.Fatalf("pending %v, want %v", pending, want)
				}
			}
			checkPending(waiting, inflight)
			disable()
			checkPending(inflight)
			f.check(s.Release(f.ctx, b, time.Hour))
			disable()
			checkPending()
			_, err := admin.UpdateEndpoint(f.ctx, "ep-a", whdb.EndpointUpdate{Status: new(whdb.EndpointActive)})
			f.check(err)
			n, err := admin.ReplayFailed(f.ctx, "ep-a", time.Time{})
			if n != 3 || err != nil {
				t.Fatal(n, err)
			}
		})
	}
}
