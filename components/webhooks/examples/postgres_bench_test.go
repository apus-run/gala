package main

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/apus-run/gala/components/db"
	w "github.com/apus-run/gala/components/webhooks"
	whdb "github.com/apus-run/gala/components/webhooks/provider/db"
)

const (
	benchBatch     = 16
	benchEndpoints = 256
)

type claimLoad struct {
	name      string
	rows      int
	hot       int // The first hot rows all target a single endpoint.
	instances int
	delayed   int
	capacity  int
	batch     int
	ordered   bool
	hints     bool
}

// BenchmarkPostgresClaimDue measures a synchronized round of one ClaimDue
// call per independent pool. All leases stay live until the round finishes.
// Setup, warm-up, correctness checks and restoring the backlog are untimed.
func BenchmarkPostgresClaimDue(b *testing.B) {
	postgresDSN(b)
	rows := 100_000
	if raw := os.Getenv("GALA_WEBHOOKS_BENCH_ROWS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 10*benchEndpoints || n > 2147483647 {
			b.Fatal("GALA_WEBHOOKS_BENCH_ROWS must be between 2560 and 2147483647")
		}
		rows = n
	}
	hot := rows - rows/10
	for _, load := range []claimLoad{
		{name: "Small", rows: 1024, instances: 1},
		{name: "Balanced", rows: rows, instances: 1},
		{name: "Balanced", rows: rows, instances: 4},
		{name: "Balanced", rows: rows, instances: 8},
		{name: "Hot90", rows: rows, hot: hot, instances: 8},
		{name: "Hot90FourSlots", rows: rows, hot: hot, capacity: 4, instances: 8},
		{name: "HighCapacity", rows: rows, capacity: 128, batch: 128, instances: 1},
		{name: "SingleHot", rows: rows, hot: rows, instances: 8},
		{name: "Ordered", rows: rows, hot: hot, delayed: 1, ordered: true, instances: 8},
		{name: "Delayed", rows: rows, delayed: rows - benchEndpoints, instances: 8},
		{name: "Hints", rows: rows, instances: 8, hints: true},
	} {
		load.capacity = max(1, load.capacity)
		if load.batch == 0 {
			load.batch = benchBatch
		}
		b.Run(fmt.Sprintf("%s/rows=%d/instances=%d", load.name, load.rows, load.instances), func(b *testing.B) {
			load.benchmark(b)
		})
	}
}

// Generate the bulk rows directly but use the store to populate real
// encrypted endpoint credentials. Each delivery references a distinct event.
func (l claimLoad) seed(b testing.TB, s *whdb.Store, tx *gorm.DB) {
	b.Helper()
	ctx := b.Context()
	for i := range benchEndpoints + 1 {
		if i == 0 && l.hot == 0 || i > 0 && l.hot == l.rows {
			continue
		}
		err := s.PutEndpoint(ctx, w.Subscription{Tenant: "bench", Endpoint: w.Endpoint{
			ID: fmt.Sprintf("ep-%d", i), URL: "https://example.org/hook", Scheme: w.SchemeV1, Secrets: []w.Secret{w.NewSecret(w.GenerateSecret())},
		}})
		if err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Exec(`INSERT INTO wh_events (tenant,id,type,payload)
		SELECT 'bench','ev-'||i,'invoice.paid',repeat('x',256)::bytea FROM generate_series(1,?::int) i`, l.rows).Error; err != nil {
		b.Fatal(err)
	}
	// The ordered case keeps the hot queue's head in backoff while all of
	// its successors appear due. They must never be sent out of order.
	if err := tx.Exec(`INSERT INTO wh_deliveries (id,tenant,event_id,endpoint_id,due)
		SELECT 'dlv-'||i,'bench','ev-'||i,
			'ep-'||CASE WHEN i <= ? THEN 0 ELSE 1+(i-1)%? END,
			CASE WHEN i<=? THEN ?::bigint ELSE 0 END
		FROM generate_series(1,?::int) i ORDER BY i`, l.hot, benchEndpoints, l.delayed, time.Now().Add(24*time.Hour).UnixNano(), l.rows).Error; err != nil {
		b.Fatal(err)
	}
	for _, table := range []string{"wh_events", "wh_endpoints", "wh_deliveries"} {
		if err := tx.Exec("ANALYZE " + table).Error; err != nil {
			b.Fatal(err)
		}
	}
}

type claimClient struct {
	store   *whdb.Store
	req     w.ClaimRequest
	got     []*w.Delivery
	elapsed time.Duration
	err     error
}

func (l claimLoad) benchmark(b *testing.B) {
	open := postgresFixture(b)
	ctx := b.Context()
	var tx *gorm.DB
	clients := make([]claimClient, l.instances)
	for i := range clients {
		s, p := open(w.StoreConfig{Ordered: l.ordered, MaxInFlight: l.capacity})
		g, ok := db.Unwrap(p)
		if !ok {
			b.Fatal("missing GORM session")
		}
		g.Logger = g.Logger.LogMode(logger.Error)
		if i == 0 {
			tx = p.DB(ctx)
			l.seed(b, s, tx)
		}
		req := w.ClaimRequest{Limit: l.batch, Lease: time.Minute}
		if l.hints {
			for j := range l.batch {
				req.DeliveryIDs = append(req.DeliveryIDs, fmt.Sprintf("dlv-%d", l.rows-i*l.batch-j))
			}
		}
		clients[i] = claimClient{store: s, req: req}
	}
	b.Run(fmt.Sprintf("batch=%d", l.batch), func(b *testing.B) {
		l.measure(b, clients, tx)
	})
}

func (l claimLoad) measure(b *testing.B, clients []claimClient, tx *gorm.DB) {
	ctx := b.Context()
	round := func() {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range clients {
			c := &clients[i]
			wg.Go(func() {
				<-start
				now := time.Now()
				c.got, c.err = c.store.ClaimDue(ctx, c.req)
				c.elapsed = time.Since(now)
			})
		}
		close(start)
		wg.Wait()
	}
	var samples []time.Duration
	var claimed, empty int
	check := func(measure bool) {
		b.Helper()
		ids := make([]string, 0, l.batch*l.instances)
		active := map[string]int{}
		tokens := map[string]bool{}
		for _, c := range clients {
			if c.err != nil {
				b.Fatal(c.err)
			}
			if len(c.got) > c.req.Limit {
				b.Fatal("claim limit exceeded")
			}
			if measure {
				samples = append(samples, c.elapsed)
				if len(c.got) == 0 {
					empty++
				}
			}
			for _, d := range c.got {
				if active[d.Endpoint.ID] >= l.capacity || tokens[d.Lease] || d.Lease == "" || !d.LeaseUntil.After(time.Now()) {
					b.Fatalf("duplicate or invalid lease for endpoint %q", d.Endpoint.ID)
				}
				if l.ordered && d.Endpoint.ID == "ep-0" {
					b.Fatal("skipped delayed head")
				}
				if l.hints && !slices.Contains(c.req.DeliveryIDs, d.ID) {
					b.Fatal("unexpected hint result")
				}
				active[d.Endpoint.ID]++
				tokens[d.Lease] = true
				ids = append(ids, d.ID)
			}
		}
		if len(ids) == 0 {
			b.Fatal("no progress")
		}
		if measure {
			claimed += len(ids)
		}
		res := tx.Exec("UPDATE wh_deliveries SET token='', expiry=0 WHERE id IN ? AND expiry>0", ids)
		if res.Error != nil || int(res.RowsAffected) != len(ids) {
			b.Fatalf("reset %d/%d: %v", res.RowsAffected, len(ids), res.Error)
		}
	}
	for range 2 {
		round()
		check(false)
	}
	b.ReportAllocs()
	for b.Loop() {
		round()
		b.StopTimer()
		check(true)
		b.StartTimer()
	}
	slices.Sort(samples)
	b.ReportMetric(float64(claimed)/b.Elapsed().Seconds(), "leases/s")
	b.ReportMetric(float64(claimed)/float64(b.N), "leases/round")
	b.ReportMetric(100*float64(empty)/float64(len(samples)), "empty-%")
	b.ReportMetric(float64(samples[(len(samples)*95-1)/100])/float64(time.Microsecond), "p95-us")
}
