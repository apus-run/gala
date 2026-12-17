package rdb

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/apus-run/gala/components/rdb"
)

func TestRejectWrappedClient(t *testing.T) {
	m := miniredis.RunT(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	type inner struct{ *redis.Client }
	type outer struct{ inner }
	client := redis.NewClient(&redis.Options{Addr: m.Addr()})
	db, err := rdb.NewFromUniversalClient(outer{inner{client}})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	q, err := New(db, "q", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Push(ctx, "id", time.Now()); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Push: %v", err)
	}
	if err := q.Subscribe(func(context.Context, string) { t.Error("unexpected delivery") }); err != nil {
		t.Fatal(err)
	}
	if err := q.Run(ctx); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Run: %v", err)
	}
	if n := m.CommandCount(); n != 0 {
		t.Fatalf("sent %d commands through a wrapper", n)
	}
}

type traceHook struct{ afterWrite error }

func (traceHook) DialHook(n redis.DialHook) redis.DialHook                                  { return n }
func (traceHook) ProcessPipelineHook(n redis.ProcessPipelineHook) redis.ProcessPipelineHook { return n }
func (h traceHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if err := next(ctx, cmd); err != nil {
			return errors.Join(fmt.Errorf("trace %s: %w", cmd.Name(), err), nil)
		}
		if cmd.Name() == "eval" || cmd.Name() == "evalsha" {
			return h.afterWrite
		}
		return nil
	}
}

func TestPostWriteErrorKeepsNextBatch(t *testing.T) {
	m := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: m.Addr()})
	client.AddHook(traceHook{afterWrite: fmt.Errorf("after write: %w", redis.ErrNoScript)})
	cache, err := rdb.NewFromClient(client)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	q, err := New(cache, "hints", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for i := range batchSize + 1 {
		if _, err := m.ZAdd("hints", float64(i), strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.Subscribe(func(context.Context, string) { t.Error("unexpected callback") }); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := q.Run(ctx); err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, redis.ErrNoScript) {
		t.Fatalf("post-write error: %v", err)
	}
	if ids, err := m.ZMembers("hints"); err != nil || len(ids) != 1 || ids[0] != strconv.Itoa(batchSize) {
		t.Fatalf("unclaimed hints = %v, %v", ids, err)
	}
}

func TestTenantQueue(t *testing.T) {
	m := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: m.Addr()})
	client.AddHook(traceHook{})
	cache, err := rdb.NewFromClient(client)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	if _, err := m.ZAdd("q", 0, "unrelated"); err != nil {
		t.Fatal(err)
	}
	// Each instance uses the same explicit tenant key.
	for _, id := range []string{"first", "second"} {
		t.Run(id, func(t *testing.T) {
			q, err := New(cache, "tenant-7:q", time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			var got string
			if err := q.Subscribe(func(_ context.Context, delivery string) {
				got = delivery
				cancel()
			}); err != nil {
				t.Fatal(err)
			}
			if err := q.Push(ctx, id, time.UnixMilli(1)); err != nil {
				t.Fatal(err)
			}
			if !m.Exists("tenant-7:q") {
				t.Fatal("missing tenant queue")
			}
			if err := q.Run(ctx); !errors.Is(err, context.Canceled) || got != id {
				t.Fatalf("consume %q: got %q, %v", id, got, err)
			}
			if !m.Exists("q") || m.Exists("tenant-7:q") {
				t.Fatal("wrong queue drained")
			}
		})
	}
}

// Drop the first dequeue response after Redis removed the batch.
type dropBatch struct {
	net.Conn
	armed *atomic.Bool
}

func (c *dropBatch) Read(buf []byte) (int, error) {
	n, err := c.Conn.Read(buf)
	if n > 0 && buf[0] == '*' && c.armed.Swap(false) {
		_ = c.Close()
		return 0, io.EOF
	}
	return n, err
}

func TestLostDequeueReply(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var armed atomic.Bool
	opts := &rdb.Options{
		Addr: miniredis.RunT(t).Addr(), Protocol: 2, ContextTimeoutEnabled: true,
		Dialer: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := new(net.Dialer).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &dropBatch{conn, &armed}, nil
		},
	}
	cache, err := rdb.Connect(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	p, err := New(cache, "hints", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for i := range batchSize + 1 {
		if err := p.Push(ctx, strconv.Itoa(i), time.UnixMilli(1)); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Subscribe(func(_ context.Context, id string) {
		t.Errorf("unexpected delivery after lost response: %q", id)
		cancel()
	}); err != nil {
		t.Fatal(err)
	}
	armed.Store(true)
	if err := p.Run(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("expected the lost response, got %v", err)
	}
	if left, err := cache.DB(ctx).ZCard(ctx, "hints").Result(); err != nil || left != 1 {
		t.Fatalf("expected one unclaimed hint, got %d, %v", left, err)
	}
}

func TestEarliestHintWins(t *testing.T) {
	opts := &rdb.Options{ContextTimeoutEnabled: true, MaxRetries: -1, ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second}
	if socket := os.Getenv("WEBHOOK_REDIS_SOCKET"); socket != "" {
		opts.Network = "unix"
		opts.Addr = socket
	} else if addr := os.Getenv("WEBHOOK_REDIS_ADDR"); addr != "" {
		opts.Addr = addr
	} else {
		opts.Addr = miniredis.RunT(t).Addr()
	}
	cache, err := rdb.Connect(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	key := "gala_wh_" + rand.Text()
	client := cache.DB(t.Context())
	defer client.Del(t.Context(), key)
	// A full batch must be followed immediately by another read.
	p, err := New(cache, key, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	canceled, stop := context.WithCancel(t.Context())
	stop()
	if err := p.Push(canceled, "canceled", time.Time{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled push: %v", err)
	}
	got := make(chan string, batchSize+1)
	if err := p.Subscribe(func(_ context.Context, id string) { got <- id }); err != nil {
		t.Fatal(err)
	}
	due := time.Now().Add(-time.Second)
	for _, d := range []time.Duration{time.Hour, 0, time.Hour} {
		if err := p.Push(t.Context(), "one", due.Add(d)); err != nil {
			t.Fatal(err)
		}
	}
	// Redis sorts these equal-score IDs before "one", placing it in
	// the next batch. All hints are due before the consumer starts.
	for i := range batchSize {
		if err := p.Push(t.Context(), strconv.Itoa(i), due); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("Run: %v", err)
		}
		if err := client.Ping(t.Context()).Err(); err != nil {
			t.Errorf("shared Redis client after stop: %v", err)
		}
	}()
	timeout := time.After(3 * time.Second)
	for i := range batchSize + 1 {
		select {
		case id := <-got:
			if i == batchSize && id != "one" {
				t.Fatalf("last hint = %q, want one", id)
			}
		case <-timeout:
			t.Fatalf("received %d hints, earliest hint displaced or consumer paused after full batch", i)
		}
	}
}
