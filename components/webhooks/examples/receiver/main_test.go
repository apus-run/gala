package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOnce(t *testing.T) {
	var d inbox
	ctx := t.Context()
	const id = "same"
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	err := d.Once(canceled, "a", id, func(context.Context) error {
		t.Error("started a canceled callback")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Once: %v", err)
	}
	errRetry := errors.New("try again")
	err = d.Once(ctx, "a", id, func(context.Context) error { return errRetry })
	if !errors.Is(err, errRetry) {
		t.Fatalf("callback failure: %v", err)
	}

	var calls atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		wg.Go(func() {
			<-start
			err := d.Once(ctx, "a", id, func(context.Context) error {
				calls.Add(1)
				return nil
			})
			if err != nil {
				t.Errorf("concurrent Once: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Fatalf("successful callbacks after failure = %d, want 1", n)
	}
	if err := d.Once(ctx, "a", id, func(context.Context) error {
		t.Error("repeated a successful callback")
		return nil
	}); err != nil {
		t.Fatalf("duplicate: %v", err)
	}
	for _, key := range [][2]string{{"b", id}, {"a", "other"}} {
		err := d.Once(ctx, key[0], key[1], func(context.Context) error {
			calls.Add(1)
			return nil
		})
		if err != nil {
			t.Fatalf("independent key: %v", err)
		}
	}
	if n := calls.Load(); n != 3 {
		t.Fatalf("different sources or IDs shared a marker, count = %d", n)
	}
	t.Run("WaitForCommit", func(t *testing.T) { testWaitForCommit(t, &d) })
}

// Keep the first callback open. A waiter must be able to cancel, and a
// surviving waiter must run its own callback when the first writer fails.
func testWaitForCommit(t *testing.T, d *inbox) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const source, id = "a", "pending"
	entered := make(chan struct{})
	release := make(chan struct{})
	first := make(chan error, 1)
	failed := errors.New("first writer rolled back")
	go func() {
		first <- d.Once(ctx, source, id, func(context.Context) error {
			close(entered)
			select {
			case <-release:
				return failed
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	select {
	case <-entered:
	case err := <-first:
		t.Fatalf("first Once returned before running its callback: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	var calls atomic.Int32
	second := make(chan error, 1)
	go func() {
		second <- d.Once(ctx, source, id, func(context.Context) error {
			calls.Add(1)
			return nil
		})
	}()
	// The held callback cannot succeed during this deadline. Returning nil
	// just because a different caller is working would lose the delivery.
	wait, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stop()
	err := d.Once(wait, source, id, func(context.Context) error {
		return errors.New("concurrent callback for a held key")
	})
	if !errors.Is(err, context.DeadlineExceeded) || wait.Err() == nil {
		t.Fatalf("waiter returned before the first writer settled: %v", err)
	}
	select {
	case err := <-second:
		t.Fatalf("pending writer treated as committed: %v", err)
	default:
	}
	if calls.Load() != 0 {
		t.Fatal("second callback ran while the first writer was pending")
	}
	close(release)
	select {
	case err := <-first:
		if !errors.Is(err, failed) {
			t.Fatalf("first writer: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case err := <-second:
		if err != nil || calls.Load() != 1 {
			t.Fatalf("waiter did not take over after rollback: calls=%d err=%v", calls.Load(), err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
