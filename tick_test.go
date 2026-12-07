package gala

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestTickWithTasks(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var calls int
	task := &Tick{Every: time.Hour, Immediately: true, Run: func(context.Context) error {
		calls++
		cancel()
		return nil
	}}
	if err := New(WithContext(ctx), WithTasks(task)).Run(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("registered Tick ran %d times, want 1", calls)
	}
}

func TestTickFixedDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		release := make(chan struct{})
		var starts []time.Duration
		task := &Tick{Every: 10 * time.Second, Run: func(ctx context.Context) error {
			starts = append(starts, time.Since(start))
			if len(starts) == 1 {
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			return nil
		}}
		if err := task.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer task.Stop(t.Context())
		if err := task.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(25 * time.Second)
		synctest.Wait()
		if !slices.Equal(starts, []time.Duration{10 * time.Second}) {
			t.Fatalf("starts while first run is blocked = %v", starts)
		}
		close(release)
		synctest.Wait()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if want := []time.Duration{10 * time.Second, 35 * time.Second}; !slices.Equal(starts, want) {
			t.Fatalf("starts = %v, want %v", starts, want)
		}
	})
}

func TestTickStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		canceled := make(chan struct{})
		release := make(chan struct{})
		var calls int
		task := &Tick{Every: time.Second, Run: func(ctx context.Context) error {
			calls++
			if calls == 1 {
				close(started)
				<-ctx.Done()
				close(canceled)
				<-release
			}
			return nil
		}}
		if err := task.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := task.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		<-started
		budget, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		stopped := make(chan error, 1)
		go func() { stopped <- task.Stop(budget) }()
		<-canceled
		if err := <-stopped; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Stop during cleanup = %v", err)
		}
		go func() { stopped <- task.Stop(t.Context()) }()
		synctest.Wait()
		select {
		case err := <-stopped:
			t.Fatalf("Stop returned before cleanup: %v", err)
		default:
		}
		close(release)
		if err := <-stopped; err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if calls != 1 {
			t.Fatalf("calls after Stop = %d, want 1", calls)
		}

		parent, stopParent := context.WithCancel(t.Context())
		defer stopParent()
		if err := task.Start(parent); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		stopParent()
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if calls != 2 {
			t.Fatalf("total calls after restart and parent cancellation = %d, want 2", calls)
		}
	})
}

func TestTickJitter(t *testing.T) {
	task := &Tick{Every: 10 * time.Second, Jitter: 2 * time.Second}
	if got := task.delay(func(time.Duration) time.Duration { return 0 }); got != 8*time.Second {
		t.Fatalf("minimum delay = %v, want 8s", got)
	}
	if got := task.delay(func(n time.Duration) time.Duration { return n - 1 }); got != 12*time.Second {
		t.Fatalf("maximum delay = %v, want 12s", got)
	}
}

func TestTickInvalid(t *testing.T) {
	run := func(context.Context) error { return nil }
	for _, task := range []*Tick{
		{Every: time.Second},
		{Run: run},
		{Every: time.Second, Jitter: -1, Run: run},
		{Every: time.Second, Jitter: time.Second, Run: run},
		{Every: math.MaxInt64, Jitter: 1, Run: run},
	} {
		if err := task.Start(t.Context()); err == nil {
			t.Fatalf("accepted invalid Tick with Every=%v, Jitter=%v, Run set=%t", task.Every, task.Jitter, task.Run != nil)
		}
	}
}

func TestTickContinuesAfterFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int
		task := &Tick{Every: time.Second, Run: func(context.Context) error {
			calls++
			switch calls {
			case 1:
				return errors.New("flush failed")
			case 2:
				panic("flush panicked")
			}
			return nil
		}}
		if err := task.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer task.Stop(t.Context())
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if calls != 3 {
			t.Fatalf("calls = %d, want 3", calls)
		}
	})
}

func TestTickImmediatelyAndRunOnShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int
		var reported error
		flushErr := errors.New("final flush failed")

		task := &Tick{
			Name:          "flush",
			Every:         time.Hour,
			Immediately:   true,
			RunOnShutdown: true,
			Run: func(context.Context) error {
				calls++
				if calls == 1 {
					return errors.New("initial failed")
				}
				return flushErr
			},
			OnError: func(_ context.Context, err error) {
				reported = err
			},
		}

		if err := task.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if calls != 1 {
			t.Fatalf("calls after Immediately Start = %d, want 1", calls)
		}
		if reported == nil || reported.Error() != "initial failed" {
			t.Fatalf("reported = %v, want initial failed", reported)
		}

		if err := task.Stop(t.Context()); !errors.Is(err, flushErr) {
			t.Fatalf("Stop = %v, want %v", err, flushErr)
		}
		if calls != 2 {
			t.Fatalf("calls after RunOnShutdown Stop = %d, want 2", calls)
		}
		// Second Stop is idempotent and does not re-run RunOnShutdown.
		if err := task.Stop(t.Context()); err != nil {
			t.Fatalf("second Stop = %v, want nil", err)
		}
		if calls != 2 {
			t.Fatalf("calls after second Stop = %d, want 2", calls)
		}
	})
}

func TestTickStopBudgetIncludesFinalRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		var calls int
		task := &Tick{Every: time.Second, RunOnShutdown: true, Run: func(context.Context) error {
			calls++
			if calls == 1 {
				close(entered)
				<-release
			}
			return nil
		}}
		if err := task.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		budget, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		stopped := make(chan error, 1)
		go func() { stopped <- task.Stop(budget) }()
		<-entered
		if err := task.Start(t.Context()); err != nil {
			t.Error(err)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		select {
		case err := <-stopped:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Stop = %v, want deadline exceeded", err)
			}
		default:
			t.Error("final run held Stop past its deadline")
		}
		if calls != 1 {
			t.Errorf("calls while final run is blocked = %d, want 1", calls)
		}
		close(release)
		if err := task.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}
