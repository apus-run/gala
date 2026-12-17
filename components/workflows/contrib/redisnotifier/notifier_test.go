package redisnotifier_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/redisnotifier"
	"github.com/apus-run/gala/components/workflows/memory"
	"github.com/redis/go-redis/v9"
)

func TestDelayedHintsKeepEarliestWakeTime(t *testing.T) {
	rdb, prefix := openRedis(t)
	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	n := redisnotifier.New(rdb, redisnotifier.WithKeyPrefix(prefix), redisnotifier.WithClock(func() time.Time { return base }), redisnotifier.WithMaxDelay(time.Minute))
	hint := workflows.Wakeup{RunID: "test", Queue: "expenses}", At: base.Add(3 * time.Second)}
	check(t, n.Notify(t.Context(), hint))
	hint.At = base.Add(time.Second + time.Nanosecond)
	check(t, n.Notify(t.Context(), hint))
	hint.At = base.Add(time.Minute)
	check(t, n.Notify(t.Context(), hint))
	hint.RunID, hint.At = "long-delay", base.Add(time.Hour)
	check(t, n.Notify(t.Context(), hint))
	items, err := rdb.ZRangeWithScores(t.Context(), prefix+"{expenses%7D}:delay", 0, -1).Result()
	check(t, err)
	expiry := float64(base.Add(time.Second + time.Millisecond).UnixMilli())
	if len(items) != 1 || items[0].Member != "test" || items[0].Score != expiry {
		t.Fatalf("delayed hints = %+v", items)
	}
}

func TestRedisDrainsAllDueHintBatchesBeforeNextPoll(t *testing.T) {
	rdb, prefix := openRedis(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	key := prefix + "{bulk}:delay"
	due := make([]redis.Z, 250)
	for i := range due {
		due[i] = redis.Z{Score: float64(base.UnixMilli()), Member: fmt.Sprintf("due-%d", i)}
	}
	future := redis.Z{Score: float64(base.Add(time.Millisecond).UnixMilli()), Member: "future"}
	check(t, rdb.ZAdd(ctx, key, append(due, future)...).Err())
	check(t, rdb.ZAdd(ctx, prefix+"{small}:delay", redis.Z{Score: float64(base.UnixMilli()), Member: "small"}).Err())
	n := redisnotifier.New(rdb, redisnotifier.WithKeyPrefix(prefix), redisnotifier.WithQueues("bulk", "small"),
		redisnotifier.WithClock(func() time.Time { return base }), redisnotifier.WithPollInterval(time.Hour))
	worker, err := workflows.NewWorker(memory.New(), workflows.NewRegistry())
	check(t, err)
	done := make(chan error, 1)
	go func() { done <- n.Run(ctx, worker) }()
	await(t, func() bool {
		bulk, err := rdb.ZCard(ctx, key).Result()
		check(t, err)
		small, err := rdb.ZCard(ctx, prefix+"{small}:delay").Result()
		check(t, err)
		return bulk == 1 && small == 0
	})
	score, err := rdb.ZScore(ctx, key, "future").Result()
	check(t, err)
	if score != future.Score {
		t.Fatalf("score of future hint = %v, want %v", score, future.Score)
	}
	cancel()
	waitError(t, done, context.Canceled)
}

func TestRedisHintsShareWorkerSlotsAndScanRecoversLostHints(t *testing.T) {
	rdb, prefix := openRedis(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	persistence := memory.New()
	n := redisnotifier.New(rdb, redisnotifier.WithKeyPrefix(prefix), redisnotifier.WithQueues("idle", "expenses"), redisnotifier.WithConcurrency(2))
	ref := workflows.NewRef[string, string](workflows.DefinitionKey{Name: "expense.redis", Version: 1})
	var calls atomic.Int32
	entered, released := make(chan struct{}), make(chan struct{})
	registry := workflows.NewRegistry()
	check(t, registry.Register(ref, func(run *workflows.Run, input string) (string, error) {
		calls.Add(1)
		if input == "manual" {
			close(entered)
			select {
			case <-released:
			case <-run.Context().Done():
				return "", run.Context().Err()
			}
		}
		return input, nil
	}))
	worker, err := workflows.NewWorker(persistence, registry, workflows.WithQueues("expenses"),
		workflows.WithConcurrency(1), workflows.WithSweepInterval(5*time.Millisecond))
	check(t, err)
	client, err := workflows.NewClient(persistence, workflows.WithDefaultQueue("expenses"))
	check(t, err)
	manual, err := client.Start(ctx, ref, "manual")
	check(t, err)
	manualDone := make(chan error, 1)
	go func() {
		_, err := worker.Advance(ctx, manual.ID())
		manualDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("manual run did not enter its handler")
	}

	hintsClient, err := workflows.NewClient(persistence, workflows.WithDefaultQueue("expenses"), workflows.WithNotifier(n))
	check(t, err)
	redisDone := make(chan error, 1)
	go func() { redisDone <- n.Run(ctx, worker) }()
	triggered, err := hintsClient.Start(ctx, ref, "redis")
	check(t, err)
	check(t, n.Notify(ctx, workflows.Wakeup{RunID: triggered.ID(), Queue: "expenses"}))
	await(t, func() bool {
		queued, err := rdb.LLen(ctx, prefix+"{expenses}:ready").Result()
		check(t, err)
		return queued == 0
	})
	if run, _, err := client.Find(ctx, triggered.ID()); err != nil || run.Status != workflows.StatusPending || calls.Load() != 1 {
		t.Fatalf("Redis claimed despite occupied Worker slot: run = %+v, calls = %d, error = %v", run, calls.Load(), err)
	}
	close(released)
	waitResult(t, ctx, manual, "manual")
	waitResult(t, ctx, triggered, "redis")
	waitError(t, manualDone, nil)

	lostClient, err := workflows.NewClient(persistence, workflows.WithDefaultQueue("expenses"),
		workflows.WithNotifier(workflows.NotifierFunc(func(context.Context, workflows.Wakeup) error {
			return errors.New("simulated dropped hint")
		})))
	check(t, err)
	lost, err := lostClient.Start(ctx, ref, "scan")
	check(t, err)
	scanDone := make(chan error, 1)
	go func() { scanDone <- worker.Run(ctx) }()
	waitResult(t, ctx, lost, "scan")
	cancel()
	waitError(t, scanDone, context.Canceled)
	waitError(t, redisDone, context.Canceled)
	if calls.Load() != 3 {
		t.Fatalf("handler executions with duplicate and lost hints = %d, want 3", calls.Load())
	}
}

func TestDelayedHintWakesWorker(t *testing.T) {
	rdb, prefix := openRedis(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	var elapsed atomic.Int64
	clock := func() time.Time { return base.Add(time.Duration(elapsed.Load())) }
	n := redisnotifier.New(rdb, redisnotifier.WithKeyPrefix(prefix), redisnotifier.WithClock(clock), redisnotifier.WithPollInterval(5*time.Millisecond))
	persistence := memory.New()
	client, err := workflows.NewClient(persistence, workflows.WithNotifier(n), workflows.WithClock(clock))
	check(t, err)
	ref := workflows.NewRef[string, string](workflows.DefinitionKey{Name: "delayed", Version: 1})
	registry := workflows.NewRegistry()
	check(t, registry.Register(ref, func(_ *workflows.Run, input string) (string, error) { return input, nil }))
	worker, err := workflows.NewWorker(persistence, registry, workflows.WithClock(clock))
	check(t, err)
	delayed, err := client.Start(ctx, ref, "delayed", workflows.WithDelay(time.Second))
	check(t, err)
	done := make(chan error, 1)
	go func() { done <- n.Run(ctx, worker) }()
	// An early prompt must pass through the same claim gate as an eventual prompt.
	check(t, n.Notify(ctx, workflows.Wakeup{RunID: delayed.ID(), Queue: "default"}))
	await(t, func() bool {
		size, err := rdb.LLen(ctx, prefix+"{default}:ready").Result()
		check(t, err)
		return size == 0
	})
	_, err = delayed.Result(ctx)
	if !errors.Is(err, workflows.ErrNotReady) {
		t.Fatalf("early Redis hint bypassed the schedule: %v", err)
	}
	elapsed.Store(int64(time.Second))
	waitResult(t, ctx, delayed, "delayed")
	cancel()
	waitError(t, done, context.Canceled)
}

func openRedis(t *testing.T) (*redis.Client, string) {
	t.Helper()
	addr := os.Getenv("WORKFLOWS_V2_REDIS_ADDR")
	if addr == "" {
		addr = miniredis.RunT(t).Addr()
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	prefix := "wf:test:" + rand.Text() + ":"
	t.Cleanup(func() {
		defer rdb.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		keys := rdb.Scan(ctx, 0, prefix+"*", 100).Iterator()
		for keys.Next(ctx) {
			check(t, rdb.Del(ctx, keys.Val()).Err())
		}
		check(t, keys.Err())
	})
	return rdb, prefix
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func await(t *testing.T, ready func() bool) {
	t.Helper()
	timeout := time.After(3 * time.Second)
	for !ready() {
		select {
		case <-timeout:
			t.Fatal("condition not reached")
		case <-time.After(time.Millisecond):
		}
	}
}

func waitResult(t *testing.T, ctx context.Context, handle workflows.Handle[string], want string) {
	t.Helper()
	await(t, func() bool {
		got, err := handle.Result(ctx)
		if errors.Is(err, workflows.ErrNotReady) {
			return false
		}
		check(t, err)
		if got != want {
			t.Fatalf("Result = %q, want %q", got, want)
		}
		return true
	})
}

func waitError(t *testing.T, ch <-chan error, want error) {
	t.Helper()
	select {
	case err := <-ch:
		if !errors.Is(err, want) {
			t.Fatalf("goroutine returned %v, want %v", err, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("goroutine did not stop")
	}
}
