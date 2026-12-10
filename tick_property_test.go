package gala

import (
	"context"
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestProperty_TickJitterBounds(t *testing.T) {
	seed := propSeed()
	iters := propIters(500, 150)
	rng := rand.New(rand.NewPCG(seed+31, seed+37))

	boundaries := []struct {
		every  time.Duration
		jitter time.Duration
	}{
		{math.MaxInt64, 0},
		{math.MaxInt64, 1},
		{math.MaxInt64 / 2, math.MaxInt64/2 - 1},
		{math.MaxInt64 / 2, math.MaxInt64 / 2},
		{1, 0},
		{1, 1},
		{0, 0},
		{-1, 0},
		{10, -1},
	}

	check := func(tag string, every, jitter time.Duration) {
		tk := &Tick{
			Name:   tag,
			Every:  every,
			Jitter: jitter,
			Run:    func(context.Context) error { return nil },
		}
		err := tk.validate()
		valid := every > 0 && jitter >= 0 && jitter < every && jitter <= math.MaxInt64-every
		if valid && err != nil {
			t.Fatalf("%s: validate(every=%d, jitter=%d) = %v, want nil", tag, every, jitter, err)
		}
		if !valid && err == nil {
			t.Fatalf("%s: validate(every=%d, jitter=%d) = nil, want error", tag, every, jitter)
		}
		if !valid {
			return
		}
		lo := every - jitter
		hi := every + jitter
		for _, pick := range []func(time.Duration) time.Duration{
			func(time.Duration) time.Duration { return 0 },
			func(n time.Duration) time.Duration { return n - 1 },
			func(n time.Duration) time.Duration { return rng.N(n) },
		} {
			got := tk.delay(pick)
			if got < lo || got > hi {
				t.Fatalf("%s: delay(every=%d, jitter=%d) = %d outside [%d, %d]", tag, every, jitter, got, lo, hi)
			}
		}
	}

	for i, b := range boundaries {
		check("boundary-"+string(rune('0'+i)), b.every, b.jitter)
	}
	for iter := range iters {
		var every, jitter time.Duration
		switch rng.IntN(4) {
		case 0:
			every = time.Duration(rng.Int64N(10_000) + 1)
			jitter = time.Duration(rng.Int64N(int64(every)))
		case 1:
			every = time.Duration(math.MaxInt64 - rng.Int64N(1_000))
			jitter = time.Duration(rng.Int64N(2_000))
		case 2:
			every = time.Duration(math.MaxInt64/2 + rng.Int64N(1_000) - 500)
			jitter = time.Duration(math.MaxInt64/2 + rng.Int64N(1_000) - 500)
		default:
			every = time.Duration(rng.Int64N(200) - 50)
			jitter = time.Duration(rng.Int64N(200) - 50)
		}
		check("seed-iter", every, jitter)
		_ = iter
	}
}

func TestProperty_TickConcurrentStartStop(t *testing.T) {
	seed := propSeed()
	iters := propIters(40, 12)
	rng := rand.New(rand.NewPCG(seed+41, seed+43))

	for iter := range iters {
		var inFlight atomic.Int32
		var maxInFlight atomic.Int32
		runDuration := time.Duration(rng.IntN(2)+1) * time.Millisecond
		tk := &Tick{
			Name:          "prop-tick",
			Every:         time.Millisecond,
			Jitter:        500 * time.Microsecond,
			Immediately:   rng.IntN(2) == 1,
			RunOnShutdown: rng.IntN(2) == 1,
			Run: func(ctx context.Context) error {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				timer := time.NewTimer(runDuration)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
				}
				inFlight.Add(-1)
				return nil
			},
		}

		var wg sync.WaitGroup
		ops := 4 + rng.IntN(5)
		for range ops {
			isStart := rng.IntN(2) == 0
			delay := time.Duration(rng.IntN(3)) * time.Millisecond
			wg.Add(1)
			go func() {
				defer wg.Done()
				if delay > 0 {
					time.Sleep(delay)
				}
				if isStart {
					_ = tk.Start(t.Context())
				} else {
					stopCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
					defer cancel()
					_ = tk.Stop(stopCtx)
				}
			}()
		}
		wg.Wait()

		finalCtx, cancel := context.WithTimeout(t.Context(), time.Second)
		if err := tk.Stop(finalCtx); err != nil {
			cancel()
			t.Fatalf("seed=%d iter=%d: final Stop = %v", seed, iter, err)
		}
		cancel()

		if got := maxInFlight.Load(); got > 1 {
			t.Fatalf("seed=%d iter=%d: max in-flight Run concurrency = %d, want <= 1", seed, iter, got)
		}
	}
}
