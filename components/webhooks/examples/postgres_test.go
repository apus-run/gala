package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/apus-run/gala/components/db"
	w "github.com/apus-run/gala/components/webhooks"
	whdb "github.com/apus-run/gala/components/webhooks/provider/db"
	"github.com/apus-run/gala/pkg/crypt"
)

func postgresDSN(t testing.TB) string {
	t.Helper()
	dsn := os.Getenv("GALA_WEBHOOKS_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set GALA_WEBHOOKS_POSTGRES_DSN for PostgreSQL integration tests")
	}
	return dsn
}

// Give each test a private schema on every connection, including reconnects.
// Never truncate, migrate or drop a table from the caller's search path.
func postgresFixture(t testing.TB) func(w.StoreConfig) (*whdb.Store, db.Provider) {
	t.Helper()
	config, err := pgx.ParseConfig(postgresDSN(t))
	if err != nil {
		t.Fatal("invalid PostgreSQL test DSN")
	}
	schema := "wh_test_" + strings.ToLower(rand.Text())
	admin := stdlib.OpenDB(*config)
	if _, err := admin.ExecContext(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer admin.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	keys, err := crypt.New(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return func(cfg w.StoreConfig) (*whdb.Store, db.Provider) {
		t.Helper()
		c := config.Copy()
		c.RuntimeParams["search_path"] = schema
		pool := stdlib.OpenDB(*c)
		p, err := db.NewDB(postgres.New(postgres.Config{Conn: pool}))
		if err != nil {
			pool.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := p.Close(); err != nil {
				t.Error(err)
			}
		})
		s, err := whdb.New(t.Context(), p, keys, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Migrate(t.Context()); err != nil {
			t.Fatal(err)
		}
		return s, p
	}
}

func TestPostgresSkipsLockedWork(t *testing.T) {
	open := postgresFixture(t)
	s, p := open(w.StoreConfig{})
	other, _ := open(w.StoreConfig{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, id := range []string{"one", "two"} {
		if err := s.PutEndpoint(ctx, w.Subscription{Tenant: id, Endpoint: w.Endpoint{ID: id, Scheme: w.SchemeV2a, URL: "https://example.org"}}); err != nil {
			t.Fatal(err)
		}
		if err := s.Publish(ctx, event(id, id)); err != nil {
			t.Fatal(err)
		}
	}
	for _, query := range []string{
		"SELECT 1 FROM wh_endpoints WHERE id = 'one' FOR UPDATE",
		"SELECT 1 FROM wh_deliveries WHERE endpoint_id = 'one' FOR UPDATE",
	} {
		err := p.TX(ctx, func(tx context.Context) error {
			if err := p.DB(tx).Exec(query).Error; err != nil {
				return err
			}
			ds, err := other.ClaimDue(ctx, request())
			if err != nil {
				return err
			}
			if len(ds) != 1 || ds[0].Endpoint.ID != "two" || !ds[0].CanStart(time.Now(), time.Second) {
				t.Fatalf("expected second endpoint with a live lease, got %v", ds)
			}
			return other.Release(ctx, ds[0], 0)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	ds, err := other.ClaimDue(ctx, request())
	if err != nil || len(ds) != 1 || ds[0].Endpoint.ID != "one" {
		t.Fatal("lost locked work", ds, err)
	}
	if err := s.Complete(ctx, ds[0], w.Attempt{StatusCode: 204}, w.Outcome{Action: w.Succeed}); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresConcurrentCapacity(t *testing.T) {
	open := postgresFixture(t)
	cfg := w.StoreConfig{MaxInFlight: 3}
	s, _ := open(cfg)
	other, _ := open(cfg)
	ctx := t.Context()
	if err := s.PutEndpoint(ctx, w.Subscription{Tenant: "a", Endpoint: w.Endpoint{ID: "ep", Scheme: w.SchemeV2a, URL: "https://example.org"}}); err != nil {
		t.Fatal(err)
	}
	var ids []string
	s.OnPublish(func(batch []string) { ids = append(ids, batch...) })
	for range 16 {
		if err := s.Publish(ctx, event("a", rand.Text())); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	batches := make(chan []*w.Delivery, 16)
	start := make(chan struct{})
	for i, id := range ids {
		wg.Go(func() {
			<-start
			store := []*whdb.Store{s, other}[i%2]
			req := request()
			if i%2 != 0 {
				req.DeliveryIDs = []string{id}
			}
			ds, err := store.ClaimDue(ctx, req)
			if err != nil {
				t.Error(err)
			}
			batches <- ds
		})
	}
	close(start)
	wg.Wait()
	close(batches)
	var held []*w.Delivery
	for batch := range batches {
		held = append(held, batch...)
	}
	if len(held) == 0 || len(held) > cfg.MaxInFlight {
		t.Fatal("invalid live lease count", len(held))
	}
	for _, d := range held {
		if err := other.Release(ctx, d, 0); err != nil {
			t.Fatal(err)
		}
	}
	ds, err := s.ClaimDue(ctx, w.ClaimRequest{Limit: 16, Lease: time.Minute})
	if err != nil || len(ds) != cfg.MaxInFlight {
		t.Fatal("capacity", len(ds), err)
	}
	tokens := map[string]bool{}
	for _, d := range ds {
		if d.Lease == "" || tokens[d.Lease] {
			t.Fatal("missing or reused lease token")
		}
		tokens[d.Lease] = true
	}
	// An ID and token from two different deliveries cannot settle either.
	forged := *ds[0]
	forged.Lease = ds[1].Lease
	if err := other.Release(ctx, &forged, 0); !errors.Is(err, w.ErrLeaseLost) {
		t.Fatal("mixed lease accepted", err)
	}
}

func TestPostgresCallerOwnedTransaction(t *testing.T) {
	s, p := postgresFixture(t)(w.StoreConfig{})
	ctx := t.Context()
	if err := s.PutEndpoint(ctx, w.Subscription{Tenant: "a", Endpoint: w.Endpoint{ID: "ep", Scheme: w.SchemeV2a, URL: "https://example.org"}}); err != nil {
		t.Fatal(err)
	}
	s.OnPublish(func([]string) { t.Error("unexpected hint from external transaction") })
	for _, commit := range []bool{false, true} {
		raw := p.DB(ctx, db.WithMaster()).Begin()
		if raw.Error != nil {
			t.Fatal(raw.Error)
		}
		t.Cleanup(func() { _ = raw.Rollback().Error })
		ev := event("a", rand.Text())
		err := p.TX(ctx, func(tx context.Context) error { return s.Publish(tx, ev) }, db.WithTransaction(raw))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.DeliveryIDs(ctx, ev.Key()); !errors.Is(err, w.ErrNotFound) {
			t.Fatal("event visible before commit", err)
		}
		if !commit {
			if err := raw.Rollback().Error; err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := raw.Commit().Error; err != nil {
			t.Fatal(err)
		}
		ds, err := s.ClaimDue(ctx, request())
		if err != nil || len(ds) != 1 || !ds[0].Event.Equal(ev) {
			t.Fatal("poll missed external commit", ds, err)
		}
	}
}

func TestPostgresPurgeRacingReplay(t *testing.T) {
	open := postgresFixture(t)
	s, _ := open(w.StoreConfig{})
	other, _ := open(w.StoreConfig{})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := s.PutEndpoint(ctx, w.Subscription{Tenant: "a", Endpoint: w.Endpoint{ID: "ep", Scheme: w.SchemeV2a, URL: "https://example.org"}}); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		ev := event("a", rand.Text())
		if err := s.Publish(ctx, ev); err != nil {
			t.Fatal(err)
		}
		ds, err := s.ClaimDue(ctx, request())
		if err != nil || len(ds) != 1 {
			t.Fatal(ds, err)
		}
		d := ds[0]
		if err := s.Complete(ctx, d, w.Attempt{StatusCode: 500}, w.Outcome{Action: w.Exhaust}); err != nil {
			t.Fatal(err)
		}
		h, err := s.History(ctx, "a", d.ID)
		if err != nil || len(h) != 1 {
			t.Fatal("missing initial receipt", err)
		}
		cutoff := h[0].At.Add(time.Nanosecond)
		var wg sync.WaitGroup
		var replay, purge error
		start := make(chan struct{})
		wg.Go(func() { <-start; replay = other.Tenant("a").Replay(ctx, d.ID) })
		wg.Go(func() { <-start; purge = s.Purge(ctx, cutoff) })
		close(start)
		wg.Wait()
		if purge != nil {
			t.Fatal(purge)
		}
		h, err = s.History(ctx, "a", d.ID)
		if errors.Is(replay, w.ErrNotFound) {
			if !errors.Is(err, w.ErrNotFound) {
				t.Fatal("purged delivery is still visible", err)
			}
			continue
		}
		if replay != nil || err != nil || len(h) != 1 {
			t.Fatal("replay lost its history", replay, err)
		}
		ds, err = s.ClaimDue(ctx, request())
		if err != nil || len(ds) != 1 || ds[0].ID != d.ID || !ds[0].Event.Equal(ev) {
			t.Fatal("replay lost its event", ds, err)
		}
		if err := s.Complete(ctx, ds[0], w.Attempt{StatusCode: 204}, w.Outcome{Action: w.Succeed}); err != nil {
			t.Fatal(err)
		}
	}
}

// Simulate a pool configured for repeatable reads. Both workers target
// different deliveries of one endpoint with a single shared slot.
func TestPostgresClaimRechecksSiblingLease(t *testing.T) {
	open := postgresFixture(t)
	s, p := open(w.StoreConfig{})
	other, _ := open(w.StoreConfig{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := s.PutEndpoint(ctx, w.Subscription{Tenant: "a", Endpoint: w.Endpoint{ID: "ep", Scheme: w.SchemeV2a, URL: "https://example.org"}}); err != nil {
		t.Fatal(err)
	}
	var ids []string
	s.OnPublish(func(batch []string) { ids = append(ids, batch...) })
	for _, id := range []string{"first", "second"} {
		if err := s.Publish(ctx, event("a", id)); err != nil {
			t.Fatal(err)
		}
	}
	if len(ids) != 2 {
		t.Fatal(ids)
	}
	g, ok := db.Unwrap(p)
	if !ok {
		t.Fatal("missing GORM session")
	}
	pool, err := g.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	if err := g.WithContext(ctx).Exec("SET default_transaction_isolation TO 'repeatable read'").Error; err != nil {
		t.Fatal(err)
	}

	// The first clock read establishes the transaction snapshot. Grant a
	// sibling lease on the other pool before the first candidate is locked.
	started, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	err = g.Callback().Row().After("gorm:row").Register("test:pause_clock", func(q *gorm.DB) {
		if strings.Contains(q.Statement.SQL.String(), "clock_timestamp()") {
			once.Do(func() {
				close(started)
				select {
				case <-resume:
				case <-ctx.Done():
				}
			})
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		ds, err := s.ClaimDue(ctx, request(ids[1]))
		if err == nil && len(ds) != 0 {
			err = errors.New("second worker exceeded the shared endpoint limit")
		}
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("claim returned before snapshot: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	ds, err := other.ClaimDue(ctx, request(ids[0]))
	close(resume)
	claimErr := <-done
	if err != nil || len(ds) != 1 {
		t.Fatal("sibling claim", ds, err)
	}
	if claimErr != nil {
		t.Fatal(claimErr)
	}
	if err := other.Release(ctx, ds[0], 0); err != nil {
		t.Fatal(err)
	}
	if ds, err := s.ClaimDue(ctx, request(ids[1])); err != nil || len(ds) != 1 {
		t.Fatal("released capacity", ds, err)
	}
	var level string
	if err := g.WithContext(ctx).Raw("SHOW transaction_isolation").Scan(&level).Error; err != nil || level != "repeatable read" {
		t.Fatal("worker changed the connection default", level, err)
	}
}

// Unlike the synchronized claim benchmark, workers here immediately compete
// for new work after committing each batch, without resetting queue state.
func TestPostgresConcurrentDrain(t *testing.T) {
	if testing.Short() {
		t.Skip("PostgreSQL contention test")
	}
	const workers, total, slots = 8, 2048, 4
	open := postgresFixture(t)
	stores := make([]*whdb.Store, workers)
	var primary db.Provider
	for i := range stores {
		s, p := open(w.StoreConfig{MaxInFlight: slots})
		stores[i] = s
		if i == 0 {
			primary = p
		}
	}
	load := claimLoad{rows: total, hot: total * 9 / 10}
	load.seed(t, stores[0], primary.DB(t.Context()))
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var completed atomic.Int64
	var seen sync.Map
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, s := range stores {
		wg.Go(func() {
			<-start
			for ctx.Err() == nil && completed.Load() < total {
				ds, err := s.ClaimDue(ctx, w.ClaimRequest{Limit: benchBatch, Lease: time.Minute})
				if err != nil {
					t.Error(err)
					cancel()
					return
				}
				if len(ds) == 0 {
					time.Sleep(5 * time.Millisecond)
					continue
				}
				for _, d := range ds {
					if _, duplicate := seen.LoadOrStore(d.ID, true); duplicate {
						t.Errorf("duplicate delivery %q", d.ID)
						cancel()
						return
					}
					if err := s.Complete(ctx, d, w.Attempt{StatusCode: 204}, w.Outcome{Action: w.Succeed}); err != nil {
						t.Error(err)
						cancel()
						return
					}
					completed.Add(1)
				}
			}
		})
	}
	begin := time.Now()
	close(start)
	wg.Wait()
	elapsed := time.Since(begin)
	if completed.Load() != total {
		t.Fatalf("completed %d/%d: %v", completed.Load(), total, ctx.Err())
	}
	var n int64
	err := primary.DB(t.Context()).Raw(`SELECT count(*) FROM wh_deliveries d
		JOIN wh_attempts a ON a.delivery_id=d.id AND a.number=1
		WHERE d.done AND NOT d.failed AND d.attempts=1 AND d.expiry=0 AND d.token='' AND a.status=204`).Scan(&n).Error
	if err != nil || n != total {
		t.Fatalf("consistent receipts %d/%d: %v", n, total, err)
	}
	t.Logf("%d instances claimed and completed %d deliveries in %s (%.0f/s)", workers, total, elapsed, total/elapsed.Seconds())
}

func TestPostgresClaimBeyondHotPrefix(t *testing.T) {
	for _, ordered := range []bool{false, true} {
		t.Run(fmt.Sprintf("ordered=%t", ordered), func(t *testing.T) {
			cfg := w.StoreConfig{Ordered: ordered}
			open := postgresFixture(t)
			s, p := open(cfg)
			other, _ := open(cfg)
			ctx := t.Context()
			load := claimLoad{rows: 512, hot: 256}
			load.seed(t, s, p.DB(ctx))
			first, err := s.ClaimDue(ctx, request("dlv-1"))
			if err != nil || len(first) != 1 {
				t.Fatal(first, err)
			}
			// A saturated endpoint covers the first page. A targeted hint must
			// not widen to a cold endpoint, but a full poll must reach them.
			if ds, err := other.ClaimDue(ctx, request("dlv-2", "dlv-2", "unknown")); err != nil || len(ds) != 0 {
				t.Fatal("escaped hint scope", ds, err)
			}
			ds, err := other.ClaimDue(ctx, w.ClaimRequest{Limit: 200, Lease: time.Minute})
			if err != nil || len(ds) != 200 {
				t.Fatal("did not fill multiple pages", len(ds), err)
			}
			seen := map[string]bool{"ep-0": true}
			for _, d := range ds {
				if seen[d.Endpoint.ID] || d.Event.ID != "ev-"+strings.TrimPrefix(d.ID, "dlv-") || len(d.Event.Payload) != 256 {
					t.Fatal("incorrect fan-out or duplicate grant", d)
				}
				seen[d.Endpoint.ID] = true
			}
			if err := s.Release(ctx, first[0], time.Hour); err != nil {
				t.Fatal(err)
			}
			hinted, err := s.ClaimDue(ctx, request("dlv-2"))
			if err != nil || ordered && len(hinted) != 0 || !ordered && len(hinted) != 1 {
				t.Fatal("head policy", hinted, err)
			}
		})
	}
}

func TestPostgresMultiSlotHints(t *testing.T) {
	cfg := w.StoreConfig{MaxInFlight: 4}
	open := postgresFixture(t)
	s, p := open(cfg)
	other, _ := open(cfg)
	ctx := t.Context()
	load := claimLoad{rows: 128, hot: 128}
	load.seed(t, s, p.DB(ctx))
	if ds, err := s.ClaimDue(ctx, request("dlv-1")); err != nil || len(ds) != 1 {
		t.Fatal(ds, err)
	}
	req := w.ClaimRequest{Limit: 10, Lease: time.Minute, DeliveryIDs: []string{"dlv-1", "dlv-9", "dlv-9", "\xff", "\x00", "dlv-11", "dlv-30", "dlv-94"}}
	ds, err := other.ClaimDue(ctx, req)
	if err != nil || len(ds) != 3 || ds[0].ID != "dlv-9" || ds[1].ID != "dlv-11" || ds[2].ID != "dlv-30" {
		t.Fatal("wrong hint scope or remaining capacity", ds, err)
	}
	ds[0].Endpoint.Secrets[0] = w.Secret{}
	ds[0].Event.Payload[0] = 'y'
	if ds[1].Endpoint.Secrets[0].Value() == "" || ds[1].Event.Payload[0] != 'x' {
		t.Fatal("shared mutable snapshot")
	}
	if more, err := s.ClaimDue(ctx, request()); err != nil || len(more) != 0 {
		t.Fatal("over capacity", more, err)
	}
}

func TestPostgresSkipLockedSibling(t *testing.T) {
	open := postgresFixture(t)
	s, p := open(w.StoreConfig{})
	other, _ := open(w.StoreConfig{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	load := claimLoad{rows: 3, hot: 3}
	load.seed(t, s, p.DB(ctx))
	err := p.TX(ctx, func(tx context.Context) error {
		if err := p.DB(tx).Exec("SELECT id FROM wh_deliveries WHERE id = 'dlv-1' FOR UPDATE").Error; err != nil {
			return err
		}
		ds, err := other.ClaimDue(ctx, request())
		if err != nil {
			return err
		}
		if len(ds) != 1 || ds[0].ID != "dlv-2" {
			return errors.New("locked delivery blocked an unordered sibling")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPostgresUnreadableHead(t *testing.T) {
	open := postgresFixture(t)
	cfg := w.StoreConfig{Ordered: true}
	s, p := open(cfg)
	ctx := t.Context()
	load := claimLoad{rows: 4, hot: 2}
	load.seed(t, s, p.DB(ctx))
	// Keep the healthy endpoints encrypted under a different key.
	keys, err := crypt.New(bytes.Repeat([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	partial, err := whdb.New(ctx, p, keys, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"ep-3", "ep-4"} {
		if err := partial.PutEndpoint(ctx, w.Subscription{Tenant: "bench", Endpoint: w.Endpoint{ID: id, Scheme: w.SchemeV2a, URL: "https://example.org"}}); err != nil {
			t.Fatal(err)
		}
	}
	if ds, err := partial.ClaimDue(ctx, request("dlv-2")); err != nil || len(ds) != 0 {
		t.Fatalf("ineligible hint should be ignored: %v %v", ds, err)
	}
	ds, err := partial.ClaimDue(ctx, w.ClaimRequest{Limit: 2, Lease: time.Minute})
	if err != nil || len(ds) != 2 || ds[0].ID != "dlv-3" || ds[1].ID != "dlv-4" {
		t.Fatal("unreadable head blocked healthy endpoints", ds, err)
	}
	if ds, err := partial.ClaimDue(ctx, request()); err == nil || len(ds) != 0 {
		t.Fatal("missing decryption error", ds, err)
	}
	if ds, err := s.ClaimDue(ctx, request()); err != nil || len(ds) != 1 || ds[0].ID != "dlv-1" {
		t.Fatal("bad key consumed lease", ds, err)
	}
}

type observeBeforeCommit struct {
	db.Provider
	check func()
}

func (p *observeBeforeCommit) TX(ctx context.Context, fn func(context.Context) error, opts ...db.Option) error {
	return p.Provider.TX(ctx, func(tx context.Context) error {
		if err := fn(tx); err != nil {
			return err
		}
		p.check()
		return nil
	}, opts...)
}

func TestPostgresLocksOnlyClaimedRows(t *testing.T) {
	ctx := t.Context()
	open := postgresFixture(t)
	cfg := w.StoreConfig{MaxInFlight: 128}
	first, p := open(cfg)
	_, observer := open(cfg)
	const n = 256 * 128
	load := claimLoad{rows: n}
	load.seed(t, first, p.DB(ctx))
	var visible int64
	hooked := &observeBeforeCommit{p, func() {
		if err := observer.DB(ctx).Raw("SELECT count(*) FROM (SELECT seq FROM wh_deliveries FOR NO KEY UPDATE SKIP LOCKED) AS free").Scan(&visible).Error; err != nil {
			t.Fatal(err)
		}
	}}
	keys, _ := crypt.New(bytes.Repeat([]byte{7}, 32))
	s, err := whdb.New(ctx, hooked, keys, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ds, err := s.ClaimDue(ctx, w.ClaimRequest{Limit: 128, Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("total=%d granted=%d locked before commit=%d", n, len(ds), n-visible)
	if len(ds) != 128 || n-visible != 128 {
		t.Error("excess locked rows")
	}
}

func TestPostgresLeaseStartsAfterSelection(t *testing.T) {
	ctx := t.Context()
	open := postgresFixture(t)
	now := time.Now().UTC()
	cfg := w.StoreConfig{Now: func() time.Time { return now }}
	s, p := open(cfg)
	other, _ := open(cfg)
	load := claimLoad{rows: 129}
	load.seed(t, s, p.DB(ctx))
	g, ok := db.Unwrap(p)
	if !ok {
		t.Fatal("missing GORM session")
	}
	pages := 0
	err := g.Callback().Query().After("gorm:query").Register("test:delay_page", func(q *gorm.DB) {
		if strings.Contains(q.Statement.SQL.String(), "head.seq") {
			pages++
			if pages == 2 {
				now = now.Add(2 * time.Second)
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	req := w.ClaimRequest{Limit: 129, Lease: time.Second}
	ds, err := s.ClaimDue(ctx, req)
	if err != nil || len(ds) != 129 || pages < 2 {
		t.Fatal("paging", len(ds), pages, err)
	}
	for _, d := range ds {
		if !d.LeaseUntil.Equal(now.Add(req.Lease)) {
			t.Fatal("inconsistent batch expiry", d)
		}
	}
	if next, err := other.ClaimDue(ctx, req); err != nil || len(next) != 0 {
		t.Fatal("immediate takeover", len(next), err)
	}
}

func TestPostgresClockRollbackDuringRefill(t *testing.T) {
	ctx := t.Context()
	open := postgresFixture(t)
	start := time.Now().UTC()
	clock := start
	active := false
	cfg := w.StoreConfig{Now: func() time.Time {
		n := clock
		if active {
			clock = start.Add(-2 * time.Minute)
		}
		return n
	}}
	s, _ := open(cfg)
	_, p := open(cfg)
	for _, id := range []string{"A", "B"} {
		if err := s.PutEndpoint(ctx, w.Subscription{Tenant: id, Endpoint: w.Endpoint{ID: id, URL: "https://example.org", Scheme: w.SchemeV2a}}); err != nil {
			t.Fatal(err)
		}
		if err := s.Publish(ctx, event(id, "msg")); err != nil {
			t.Fatal(err)
		}
	}
	active = true
	var ds []*w.Delivery
	err := p.TX(ctx, func(tx context.Context) error {
		if err := p.DB(tx).Exec("SELECT id FROM wh_deliveries WHERE endpoint_id='B' FOR UPDATE").Error; err != nil {
			return err
		}
		var err error
		ds, err = s.ClaimDue(ctx, w.ClaimRequest{Limit: 2, Lease: time.Minute})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 1 || ds[0].Endpoint.ID != "A" || !ds[0].LeaseUntil.After(start) {
		t.Fatal("duplicate or expired lease", ds)
	}
	if err := s.Release(ctx, ds[0], 0); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresUnreadablePrefix(t *testing.T) {
	const n = 4096
	ctx := t.Context()
	s, p := postgresFixture(t)(w.StoreConfig{Ordered: true})
	if err := p.DB(ctx).Exec(`INSERT INTO wh_endpoints(id,tenant,credentials,types,failure_limit,failure_age)
		SELECT 'old-'||i,'t','unreadable','[]',0,0 FROM generate_series(1,?::int) i`, n).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.PutEndpoint(ctx, w.Subscription{Tenant: "t", Endpoint: w.Endpoint{ID: "z-healthy", URL: "https://example.org", Scheme: w.SchemeV2a}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Publish(ctx, event("t", "a")); err != nil {
		t.Fatal(err)
	}
	if err := p.DB(ctx).Exec("ANALYZE wh_deliveries").Error; err != nil {
		t.Fatal(err)
	}
	if err := p.DB(ctx).Exec("ANALYZE wh_endpoints").Error; err != nil {
		t.Fatal(err)
	}
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	now := time.Now()
	ds, err := s.ClaimDue(bounded, w.ClaimRequest{Limit: 1, Lease: time.Minute})
	t.Logf("bad keys=%d time=%v got=%d err=%v", n, time.Since(now), len(ds), err)
	if len(ds) != 1 || ds[0].Endpoint.ID != "z-healthy" || err != nil {
		t.Error("healthy tail missed")
	}
}
