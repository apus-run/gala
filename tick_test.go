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
		defer func() {
			if err := task.Stop(t.Context()); err != nil {
				t.Error(err)
			}
		}()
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
		defer func() {
			if err := task.Stop(t.Context()); err != nil {
				t.Error(err)
			}
		}()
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
		if err := task.Start(t.Context()); !errors.Is(err, ErrTickStopping) {
			t.Errorf("Start during Stop = %v, want ErrTickStopping", err)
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

func TestTickStopTimeoutTakeoverRunOnShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		flushErr := errors.New("final flush error")
		var calls int
		var shutdownCtxErr error

		task := &Tick{
			Every:         time.Hour,
			Immediately:   true,
			RunOnShutdown: true,
			Run: func(ctx context.Context) error {
				calls++
				if calls == 1 {
					close(started)
					<-release
					return nil
				}
				shutdownCtxErr = ctx.Err()
				return flushErr
			},
		}

		if err := task.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		<-started

		shortCtx, shortCancel := context.WithTimeout(t.Context(), time.Second)
		defer shortCancel()
		if err := task.Stop(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first Stop = %v, want DeadlineExceeded", err)
		}

		// Calling Stop again with an already-expired context must not claim RunOnShutdown.
		if err := task.Stop(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expired retry Stop = %v, want DeadlineExceeded", err)
		}

		longDone := make(chan error, 1)
		go func() { longDone <- task.Stop(t.Context()) }()
		synctest.Wait()

		close(release)
		if err := <-longDone; !errors.Is(err, flushErr) {
			t.Fatalf("takeover Stop = %v, want %v", err, flushErr)
		}
		if calls != 2 {
			t.Fatalf("calls = %d, want 2 (1 regular + 1 RunOnShutdown)", calls)
		}
		if shutdownCtxErr != nil {
			t.Fatalf("RunOnShutdown received expired ctx: %v", shutdownCtxErr)
		}
		// Subsequent Stop is idempotent.
		if err := task.Stop(t.Context()); err != nil {
			t.Fatalf("idempotent Stop = %v, want nil", err)
		}
		if calls != 2 {
			t.Fatalf("calls after idempotent Stop = %d, want 2", calls)
		}
	})
}

func TestTickStartDuringStopReturnsErrTickStopping(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var calls int

		task := &Tick{
			Every:       time.Second,
			Immediately: true,
			Run: func(ctx context.Context) error {
				calls++
				if calls == 1 {
					close(started)
					<-release
				}
				return nil
			},
		}

		if err := task.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		<-started

		stopDone := make(chan error, 1)
		go func() { stopDone <- task.Stop(t.Context()) }()
		synctest.Wait()

		if err := task.Start(t.Context()); !errors.Is(err, ErrTickStopping) {
			t.Fatalf("Start while stopping = %v, want ErrTickStopping", err)
		}

		close(release)
		if err := <-stopDone; err != nil {
			t.Fatal(err)
		}

		// After Stop completes, Start succeeds and runs a new loop.
		if err := task.Start(t.Context()); err != nil {
			t.Fatalf("Start after Stop = %v, want nil", err)
		}
		synctest.Wait()
		if calls != 2 {
			t.Fatalf("calls after restart = %d, want 2", calls)
		}
		if err := task.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestTickCoverageEdgeBranches(t *testing.T) {
	bad := &Tick{Every: 0, Run: func(context.Context) error { return nil }}
	if err := bad.Start(context.Background()); err == nil {
		t.Fatal("expected Start error for Every <= 0")
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	tk := &Tick{Every: time.Second, Run: func(context.Context) error { return nil }}
	if err := tk.Start(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Start(canceled) = %v, want context.Canceled", err)
	}

	if err := tk.Start(nil); err != nil { //nolint:staticcheck // Verify support for a nil caller context.
		t.Fatalf("Start(nil) = %v", err)
	}
	if err := tk.Start(context.Background()); err != nil {
		t.Fatalf("idempotent Start() = %v", err)
	}
	if err := tk.Stop(nil); err != nil { //nolint:staticcheck // Verify support for a nil caller context.
		t.Fatalf("Stop(nil) = %v", err)
	}

	idle := &Tick{Every: time.Second, Run: func(context.Context) error { return nil }}
	if err := idle.Stop(context.Background()); err != nil {
		t.Fatalf("Stop before Start = %v, want nil", err)
	}

	// Restart after parent context canceled without calling Stop.
	parent, cancelParent := context.WithCancel(context.Background())
	reusable := &Tick{Every: time.Hour, Run: func(context.Context) error { return nil }}
	if err := reusable.Start(parent); err != nil {
		t.Fatalf("Start(parent) = %v", err)
	}
	cancelParent()
	reusable.mu.Lock()
	doneCh := reusable.active.done
	reusable.mu.Unlock()
	<-doneCh
	if err := reusable.Start(context.Background()); err != nil {
		t.Fatalf("restart after parent cancel = %v", err)
	}
	if err := reusable.Stop(context.Background()); err != nil {
		t.Fatalf("Stop() = %v", err)
	}

	// !RunOnShutdown tick: Start returns ErrTickStopping during drain, then cleans up once done.
	entered := make(chan struct{})
	release := make(chan struct{})
	noShutdown := &Tick{
		Every:         time.Hour,
		Immediately:   true,
		RunOnShutdown: false,
		Run: func(context.Context) error {
			select {
			case <-entered:
			default:
				close(entered)
			}
			<-release
			return nil
		},
	}
	if err := noShutdown.Start(context.Background()); err != nil {
		t.Fatalf("Start() = %v", err)
	}
	<-entered
	shortCtx, cancelShort := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancelShort()
	if err := noShutdown.Stop(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop(shortCtx) = %v, want DeadlineExceeded", err)
	}
	if err := noShutdown.Start(context.Background()); !errors.Is(err, ErrTickStopping) {
		t.Fatalf("Start during active stop = %v, want ErrTickStopping", err)
	}
	close(release)
	noShutdown.mu.Lock()
	doneCh = noShutdown.active.done
	noShutdown.mu.Unlock()
	<-doneCh
	if err := noShutdown.Start(context.Background()); err != nil {
		t.Fatalf("Start after !RunOnShutdown done = %v, want nil", err)
	}
	if err := noShutdown.Stop(context.Background()); err != nil {
		t.Fatalf("final Stop() = %v", err)
	}

	// RunOnShutdown tick whose Stop timed out before drain: once run.done closes,
	// Start must succeed instead of staying permanently stuck in ErrTickStopping.
	entered2 := make(chan struct{})
	release2 := make(chan struct{})
	withShutdown := &Tick{
		Every:         time.Hour,
		Immediately:   true,
		RunOnShutdown: true,
		Run: func(context.Context) error {
			select {
			case <-entered2:
			default:
				close(entered2)
			}
			<-release2
			return nil
		},
	}
	if err := withShutdown.Start(context.Background()); err != nil {
		t.Fatalf("Start() = %v", err)
	}
	<-entered2
	shortCtx2, cancelShort2 := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancelShort2()
	if err := withShutdown.Stop(shortCtx2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop(shortCtx2) = %v, want DeadlineExceeded", err)
	}
	close(release2)
	withShutdown.mu.Lock()
	doneCh2 := withShutdown.active.done
	withShutdown.mu.Unlock()
	<-doneCh2
	if err := withShutdown.Start(context.Background()); err != nil {
		t.Fatalf("Start after drained RunOnShutdown stop timeout = %v, want nil", err)
	}
	if err := withShutdown.Stop(context.Background()); err != nil {
		t.Fatalf("final Stop() = %v", err)
	}

	// Concurrent Stop waiting on an active finalizer wakes on finalDone and takes over
	// when the first finalizer aborts before starting Run because its ctx expired.
	var takeoverCalls int
	skipTick := &Tick{
		Every:         time.Second,
		RunOnShutdown: true,
		Run: func(context.Context) error {
			takeoverCalls++
			return nil
		},
	}
	doneClosed := make(chan struct{})
	close(doneClosed)
	finalDone := make(chan struct{})
	canceledRun := &tickRun{
		done:         doneClosed,
		stopped:      make(chan struct{}),
		finalDone:    finalDone,
		stopping:     true,
		finalStarted: true,
	}
	skipTick.active = canceledRun
	stopErrCh := make(chan error, 1)
	go func() { stopErrCh <- skipTick.Stop(context.Background()) }()
	for {
		skipTick.mu.Lock()
		waiters := canceledRun.stopWaiters
		skipTick.mu.Unlock()
		if waiters == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	skipTick.finishShutdown(canceled, canceledRun, finalDone)
	if err := <-stopErrCh; err != nil {
		t.Fatalf("concurrent takeover Stop() = %v", err)
	}
	if takeoverCalls != 1 {
		t.Fatalf("takeoverCalls = %d, want 1", takeoverCalls)
	}
}
