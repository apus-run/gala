package main

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	w "github.com/apus-run/gala/components/webhooks"
	whdb "github.com/apus-run/gala/components/webhooks/provider/db"
)

type countingSender struct{ calls atomic.Int32 }

func (s *countingSender) Send(context.Context, *w.Delivery) w.Attempt {
	s.calls.Add(1)
	return w.Attempt{StatusCode: 204}
}

func TestNoDispatchInsideBusinessTransaction(t *testing.T) {
	for _, kind := range []string{"sqlite", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t, w.StoreConfig{}, kind)
			f.advance(time.Now().Sub(f.now()))
			sender := new(countingSender)
			engine, err := w.NewEngine(f.store, sender, w.EngineConfig{})
			f.check(err)
			ev := event("a", "uncommitted")
			abort := errors.New("business rollback")
			err = f.store.Transaction(f.ctx, func(tx context.Context) error {
				if err := f.store.Publish(tx, ev); err != nil {
					return err
				}
				if err := engine.RunOnce(tx); !errors.Is(err, w.ErrInTransaction) {
					t.Error("scheduler accepted an uncommitted transaction")
				}
				return abort
			})
			if !errors.Is(err, abort) || sender.calls.Load() != 0 {
				t.Fatalf("rolled back event was sent %d times, rollback=%v", sender.calls.Load(), err)
			}
			if _, err := f.store.DeliveryIDs(f.ctx, ev.Key()); !errors.Is(err, w.ErrNotFound) {
				t.Fatal(err)
			}
			f.publish(ev)
			d := f.take()
			f.check(f.store.Transaction(f.ctx, func(tx context.Context) error {
				if err := f.store.Complete(tx, d, w.Attempt{StatusCode: 204}, w.Outcome{Action: w.Succeed}); !errors.Is(err, w.ErrInTransaction) {
					t.Error("nested settlement")
				}
				if err := f.store.Release(tx, d, 0); !errors.Is(err, w.ErrInTransaction) {
					t.Error("nested release")
				}
				return nil
			}))
			f.succeed(d)
		})
	}
}

func TestReplayTimeBounds(t *testing.T) {
	for _, kind := range []string{"sqlite", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t, w.StoreConfig{}, kind)
			s := f.store.(*whdb.Store)
			admin := s.Tenant("a")
			id := f.publish(event("a", "failed"))
			f.check(s.Complete(f.ctx, f.take(), w.Attempt{StatusCode: 500}, w.Outcome{Action: w.Exhaust}))
			s.OnPublish(func([]string) { t.Error("unexpected committed replay hint") })
			for _, year := range []int{2300, 1500} {
				cutoff := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)
				if n, err := admin.ReplayFailed(f.ctx, "ep-a", cutoff); err == nil || n != 0 {
					t.Errorf("year %d: reopened %d, error %v", year, n, err)
				}
				if err := s.Purge(f.ctx, cutoff); err == nil {
					t.Errorf("accepted purge year %d", year)
				}
			}
			f.blocked(request(), id)
			rows, err := admin.Deliveries(f.ctx, whdb.DeliveryFilter{Status: whdb.DeliveryFailed})
			if err != nil || len(rows) != 1 || rows[0].ID != id {
				t.Fatal("failed status lost", rows, err)
			}
		})
	}
}

func TestStoreTimeBounds(t *testing.T) {
	for _, kind := range []string{"memory", "sqlite", "postgres"} {
		t.Run(kind+"/Throttle", func(t *testing.T) {
			f := newFixture(t, w.StoreConfig{MaxInFlight: 2}, kind)
			f.publish(event("a", "first"))
			f.publish(event("a", "second"))
			first, second := f.take(), f.take()
			for i, d := range []*w.Delivery{first, second} {
				wait := []time.Duration{time.Hour, math.MaxInt64}[i]
				f.check(f.store.Complete(f.ctx, d, w.Attempt{StatusCode: 429}, w.Outcome{Action: w.Exhaust, ThrottleFor: wait}))
			}
			id := f.publish(event("a", "next"))
			f.advance(time.Hour)
			f.blocked(request(), id)
		})
		t.Run(kind+"/Epoch", func(t *testing.T) {
			f := newFixture(t, w.StoreConfig{}, kind)
			f.advance(time.Unix(0, 0).Sub(f.now()))
			f.put("a", "ep-a", 2, time.Hour)
			for _, name := range []string{"first", "second"} {
				f.publish(event("a", name))
				f.check(f.store.Complete(f.ctx, f.take(), w.Attempt{StatusCode: 503}, w.Outcome{Action: w.Exhaust}))
			}
			f.publish(event("a", "eligible"))
			f.succeed(f.take())
		})
	}
}

func TestCompetingSettlements(t *testing.T) {
	for _, kind := range []string{"memory", "sqlite", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t, w.StoreConfig{}, kind)
			id := f.publish(event("a", "same-lease"))
			d := f.take()
			start := make(chan struct{})
			var wg sync.WaitGroup
			var winners atomic.Int32
			for i := range 8 {
				wg.Go(func() {
					<-start
					var err error
					if i%2 == 0 {
						err = f.store.Release(f.ctx, d, 0)
					} else {
						err = f.store.Complete(f.ctx, d, w.Attempt{StatusCode: 503}, w.Outcome{Action: w.Retry})
					}
					if err == nil {
						winners.Add(1)
					} else if !errors.Is(err, w.ErrLeaseLost) {
						t.Error(err)
					}
				})
			}
			close(start)
			wg.Wait()
			if winners.Load() != 1 {
				t.Fatalf("lease consumed %d times", winners.Load())
			}
			next := f.take()
			h, err := f.store.History(f.ctx, "a", id)
			if err != nil || len(h) > 1 || len(h) != next.Attempts || next.Lease == d.Lease {
				t.Fatal("inconsistent receipts", h, next, err)
			}
			if err := f.store.Release(f.ctx, d, -1); !errors.Is(err, w.ErrLeaseLost) {
				t.Errorf("stale release: %v", err)
			}
			if err := f.store.Release(f.ctx, next, -1); !errors.Is(err, w.ErrInvalidOutcome) {
				t.Errorf("negative delay: %v", err)
			}
			f.succeed(next)
		})
	}
}

// Advance exactly to expiry after validation but before consuming the lease.
// Both the receipt and the endpoint disable must roll back.
func TestLeaseExpiresDuringSettlement(t *testing.T) {
	for _, kind := range []string{"sqlite", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			now := time.Now().UTC()
			expireAfterRead := false
			f := newFixture(t, w.StoreConfig{Now: func() time.Time {
				current := now
				if expireAfterRead {
					now = now.Add(lease)
					expireAfterRead = false
				}
				return current
			}}, kind)
			id := f.publish(event("a", "expiry"))
			take := func() *w.Delivery {
				t.Helper()
				ds, err := f.store.ClaimDue(f.ctx, request(id))
				if err != nil || len(ds) != 1 {
					t.Fatal("claim", ds, err)
				}
				return ds[0]
			}
			first := take()
			expireAfterRead = true
			err := f.store.Complete(f.ctx, first, w.Attempt{StatusCode: 410}, w.Outcome{Action: w.DisableEndpoint})
			if !errors.Is(err, w.ErrLeaseLost) {
				t.Fatalf("late completion: %v", err)
			}
			h, err := f.store.History(f.ctx, "a", id)
			if err != nil || len(h) != 0 {
				t.Fatal("late receipt persisted", h, err)
			}
			next := take()
			if next.Attempts != 0 || next.Lease == first.Lease {
				t.Fatal("stale grant", next)
			}
			f.succeed(next)
		})
	}
}

func TestConcurrentReplayKeepsOrderAndBudget(t *testing.T) {
	for _, kind := range []string{"sqlite", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t, w.StoreConfig{Ordered: true}, kind)
			admin := f.store.(*whdb.Store).Tenant("a")
			ev := event("a", "first")
			id := f.publish(ev)
			first := f.take()
			f.check(f.store.Complete(f.ctx, first, w.Attempt{StatusCode: 503}, w.Outcome{Action: w.Exhaust}))
			laterID := f.publish(event("a", "later"))
			later := f.take()
			var reopened, hints atomic.Int64
			f.store.OnPublish(func(ids []string) {
				if len(ids) != 1 || ids[0] != id {
					t.Errorf("unexpected replay hints %v", ids)
				}
				hints.Add(1)
			})
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := range 8 {
				wg.Go(func() {
					<-start
					if i%2 == 0 {
						err := admin.Replay(f.ctx, id)
						if err == nil {
							reopened.Add(1)
						} else if !errors.Is(err, w.ErrNotFound) {
							t.Error(err)
						}
					} else {
						n, err := admin.ReplayFailed(f.ctx, "ep-a", f.now())
						if err != nil {
							t.Error(err)
						}
						reopened.Add(n)
					}
				})
			}
			close(start)
			wg.Wait()
			if reopened.Load() != 1 || hints.Load() != 1 {
				t.Fatalf("reopened %d times, hints %d", reopened.Load(), hints.Load())
			}
			// Reopening a predecessor cannot preempt a live successor.
			f.blocked(request(), id)
			f.check(f.store.Release(f.ctx, later, 0))
			f.blocked(request(laterID))
			current := f.take()
			if current.ID != id || current.Attempts != 0 || current.Lease == first.Lease || !current.Event.Equal(ev) {
				t.Fatal("unexpected replay", current)
			}
			if err := f.store.Complete(f.ctx, first, w.Attempt{StatusCode: 204}, w.Outcome{Action: w.Succeed}); !errors.Is(err, w.ErrLeaseLost) {
				t.Fatal("old token won", err)
			}
			if err := admin.Replay(f.ctx, id); !errors.Is(err, w.ErrNotFound) {
				t.Fatal("reopened live delivery", err)
			}
			f.check(f.store.Complete(f.ctx, current, w.Attempt{StatusCode: 503}, w.Outcome{Action: w.Retry, Delay: time.Second}))
			f.reopen()
			f.blocked(request(), laterID)
			f.advance(time.Second)
			retry := f.take()
			if retry.ID != id || retry.Attempts != 1 {
				t.Fatal("wrong retry count after replay", retry)
			}
			f.succeed(retry)
			history, err := f.store.History(f.ctx, "a", id)
			if err != nil || len(history) != 3 || history[0].Outcome.Action != w.Exhaust || history[1].Outcome.Action != w.Retry || history[2].Outcome.Action != w.Succeed {
				t.Fatal("lost replay history", history, err)
			}
			if last := f.take(); last.ID != laterID {
				t.Fatal("lost successor")
			} else {
				f.succeed(last)
			}
		})
	}
}
