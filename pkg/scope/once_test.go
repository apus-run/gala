package scope_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/apus-run/gala/pkg/scope"
)

func TestOnceForMemoizesPerUnitFunctionAndKey(t *testing.T) {
	ctx := scope.New(t.Context())
	failed := errors.New("missing")
	calls := 0
	fn := func(context.Context, int) (int, error) { calls++; return calls, failed }
	get, other := scope.OnceFor(fn), scope.OnceFor(fn)
	check := func(get func(context.Context, int) (int, error), ctx context.Context, key, want int) {
		t.Helper()
		if got, err := get(ctx, key); got != want || err != failed {
			t.Fatalf("key %d returned %d, %v; want %d, %v", key, got, err, want, failed)
		}
	}
	check(get, ctx, 1, 1)
	check(get, ctx, 1, 1)
	check(get, ctx, 2, 2)
	check(other, ctx, 1, 3)
	check(get, scope.New(ctx), 1, 4)
}

func TestOnceCancellationAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := scope.New(t.Context())
		leader, stopLeader := context.WithCancel(ctx)
		waiter, stopWaiter := context.WithCancel(ctx)
		defer stopLeader()
		defer stopWaiter()
		var calls atomic.Int32
		get := scope.Once(func(ctx context.Context) (int, error) {
			if calls.Add(1) == 1 {
				<-ctx.Done()
				return 0, ctx.Err()
			}
			return 42, nil
		})
		read := func(ctx context.Context, want int, wantErr error) {
			if got, err := get(ctx); got != want || err != wantErr {
				t.Errorf("get = %d, %v; want %d, %v", got, err, want, wantErr)
			}
		}
		go read(leader, 0, context.Canceled)
		synctest.Wait()
		go read(waiter, 0, context.Canceled)
		go read(ctx, 42, nil)
		synctest.Wait()
		stopWaiter()
		synctest.Wait()
		if calls.Load() != 1 {
			t.Fatal("canceling a waiter started a new computation")
		}
		stopLeader()
		synctest.Wait()
		read(ctx, 42, nil)
		if calls.Load() != 2 {
			t.Fatal("expected a single retry")
		}
	})
}

func expectCycle(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if got := recover(); got != "scope: cyclic dependency in Once or OnceFor" {
			t.Errorf("cycle panic = %v", got)
		}
	}()
	fn()
}

func TestOnceCycleAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := scope.New(t.Context())
		var get func(context.Context, int) (int, error)
		cycle := true
		get = scope.OnceFor(func(ctx context.Context, key int) (int, error) {
			if key == 0 {
				return get(ctx, 1)
			}
			if cycle {
				return get(ctx, 0)
			}
			return key, nil
		})
		expectCycle(t, func() { get(ctx, 0) })
		cycle = false
		if got, err := get(ctx, 0); got != 1 || err != nil {
			t.Fatalf("retry = %d, %v", got, err)
		}
	})
}

func TestOnceConcurrentCycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := scope.New(t.Context())
		var a, b func(context.Context) (int, error)
		release := make(chan struct{})
		a = scope.Once(func(ctx context.Context) (int, error) { return b(ctx) })
		b = scope.Once(func(ctx context.Context) (int, error) {
			<-release
			expectCycle(t, func() { a(ctx) })
			return 42, nil
		})
		check := func(fn func(context.Context) (int, error)) {
			if got, err := fn(ctx); got != 42 || err != nil {
				t.Errorf("get = %d, %v", got, err)
			}
		}
		go check(b)
		synctest.Wait()
		go check(a)
		synctest.Wait()
		close(release)
		synctest.Wait()
	})
}

func TestOnceSkipsCanceledCaller(t *testing.T) {
	ctx := scope.New(t.Context())
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	calls := 0
	read := scope.Once(func(context.Context) (int, error) { calls++; return calls, nil })
	if _, err := read(canceled); err != context.Canceled || calls != 0 {
		t.Fatalf("canceled caller started %d computations, error %v", calls, err)
	}
	if value, err := read(ctx); err != nil || value != 1 {
		t.Fatalf("live caller got %d, %v", value, err)
	}
}

func TestOnceForInvalidKeyReleasesUnitLock(t *testing.T) {
	ctx := scope.New(t.Context())
	read := scope.OnceFor(func(context.Context, any) (int, error) { return 7, nil })
	func() {
		defer func() {
			if recover() == nil {
				t.Error("expected an unhashable dynamic key to panic")
			}
		}()
		read(ctx, []string{"bad"})
	}()
	if value, err := read(ctx, "valid"); err != nil || value != 7 {
		t.Fatalf("unit after invalid key = %d, %v", value, err)
	}
}
