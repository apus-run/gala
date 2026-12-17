package wasm

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tetratelabs/wazero"
)

// Minimal modules exporting an empty _start. An optional nop changes the
// module hash without needing a second compiler invocation.
func command(nop bool) []byte {
	b := []byte("\x00asm\x01\x00\x00\x00" +
		"\x01\x04\x01\x60\x00\x00" +
		"\x03\x02\x01\x00" +
		"\x07\x0a\x01\x06_start\x00\x00")
	if nop {
		return append(b, 10, 5, 1, 3, 0, 1, 11)
	}
	return append(b, 10, 4, 1, 2, 0, 11)
}

func TestCacheReservations(t *testing.T) {
	r := runtimeFor(t, Config{CacheSize: 1})
	a, b := command(false), command(true)
	first, err := r.cache.acquire(t.Context(), r.engine, a)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			item, err := r.cache.acquire(t.Context(), r.engine, a)
			if err != nil || item != first {
				t.Error("did not share")
			} else {
				r.cache.release(item)
			}
		})
	}
	wg.Wait()
	deadline, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := r.cache.acquire(deadline, r.engine, b); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	ready := make(chan error, 1)
	go func() {
		item, err := r.cache.acquire(t.Context(), r.engine, b)
		if err == nil {
			r.cache.release(item)
		}
		ready <- err
	}()
	r.cache.release(first)
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	second, err := r.cache.acquire(t.Context(), r.engine, a)
	if err != nil || first == second || len(r.cache.entries) != 1 {
		t.Fatal("expected recompile")
	}
	r.cache.release(second)
}

func TestCanceledAcquireDoesNotReserveSlot(t *testing.T) {
	r := runtimeFor(t, Config{})
	cache := newModuleCache(1, nil)
	defer cache.close(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if entry, err := cache.acquire(ctx, r.engine, command(false)); entry != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled acquire = %v, %v", entry, err)
	}
	if len(cache.entries) != 0 {
		t.Fatal("canceled caller reserved a cache slot")
	}
	entry, err := cache.acquire(t.Context(), r.engine, command(false))
	if err != nil {
		t.Fatal(err)
	}
	cache.release(entry)
}

func TestAbandonedCompileWakesNextModule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runtimeFor(t, Config{CacheSize: 1})
		g := &gatedCompiler{Runtime: r.engine, release: make(chan struct{})}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first := make(chan error, 1)
		go func() {
			_, err := r.cache.acquire(ctx, g, command(false))
			first <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Errorf("canceled waiter: %v", err)
		}

		// The only slot still belongs to the compilation with no waiters.
		second := make(chan error, 1)
		go func() {
			entry, err := r.cache.acquire(t.Context(), g, command(true))
			if err == nil {
				r.cache.release(entry)
			}
			second <- err
		}()
		synctest.Wait()
		if g.calls.Load() != 1 {
			t.Error("in-flight compilation was evicted")
		}
		close(g.release)
		if err := <-second; err != nil || g.calls.Load() != 2 {
			t.Fatalf("next module: %v, total compilations = %d", err, g.calls.Load())
		}
	})
}

func TestCompilationFailureDuringShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runtimeFor(t, Config{})
		stop, cancel := context.WithCancel(t.Context())
		defer cancel()
		cache := newModuleCache(1, stop)
		defer cache.close(t.Context())
		g := &gatedCompiler{Runtime: r.engine, release: make(chan struct{})}
		done := make(chan error, 1)
		go func() {
			_, err := cache.acquire(t.Context(), g, []byte("invalid module"))
			done <- err
		}()
		synctest.Wait()
		// Stop the cache's compiler while the caller is still waiting.
		cancel()
		close(g.release)
		if err := <-done; !errors.Is(err, ErrClosed) {
			t.Fatalf("compile during shutdown = %v, want ErrClosed", err)
		}
		if len(cache.entries) != 0 {
			t.Fatal("failed compilation retained after shutdown")
		}
	})
}

func TestConcurrentCacheEviction(t *testing.T) {
	r := runtimeFor(t, Config{CacheSize: 1})
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Go(func() {
			_, err := r.Run(t.Context(), command(i%2 == 0), []byte("1"))
			// These empty commands instantiate successfully but have no result.
			if !errors.Is(err, ErrProtocol) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(r.cache.entries) != 1 {
		t.Fatal(len(r.cache.entries))
	}
}

func TestMemoryLimit(t *testing.T) {
	r := runtimeFor(t, Config{MemoryLimitPages: 1})
	b := command(false)
	// Add a memory section requiring two pages after the function section.
	b = append(append(b[:18:18], 5, 3, 1, 0, 2), b[18:]...)
	if _, err := r.Run(t.Context(), b, []byte("1")); !errors.Is(err, ErrModule) {
		t.Fatal(err)
	}
	ok := runtimeFor(t, Config{MemoryLimitPages: 2})
	if _, err := ok.Run(t.Context(), b, []byte("1")); !errors.Is(err, ErrProtocol) {
		t.Fatal(err)
	}
}

// Pause only the first compilation. All other operations use the real engine.
type gatedCompiler struct {
	wazero.Runtime
	release chan struct{}
	calls   atomic.Int32
	fail    bool
}

func (g *gatedCompiler) CompileModule(ctx context.Context, code []byte) (wazero.CompiledModule, error) {
	if g.calls.Add(1) == 1 {
		<-g.release
		if g.fail {
			panic("private compiler diagnostic")
		}
	}
	return g.Runtime.CompileModule(ctx, code)
}

func TestSharedCompilation(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail bool
	}{{"caller reuses input after cancellation", false}, {"compiler panic wakes waiters and allows retry", true}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := runtimeFor(t, Config{CacheSize: 1})
				g := &gatedCompiler{Runtime: r.engine, release: make(chan struct{}), fail: tc.fail}
				r.engine = g
				code := command(false)
				original := bytes.Clone(code)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				first, second := make(chan error, 1), make(chan error, 1)
				go func() { _, err := r.Run(ctx, code, []byte("1")); first <- err }()
				synctest.Wait()
				go func() { _, err := r.Run(t.Context(), original, []byte("1")); second <- err }()
				synctest.Wait()
				if !tc.fail {
					cancel()
					if err := <-first; !errors.Is(err, context.Canceled) {
						t.Error(err)
					}
					clear(code)
				}
				close(g.release)
				// The empty guest has no stdout. ErrProtocol proves compilation
				// and instantiation succeeded, in contrast to ErrModule.
				want, wantCalls := ErrProtocol, int32(1)
				if tc.fail {
					want = ErrModule
					wantCalls = 2
					if err := <-first; err != want {
						t.Error(err)
					}
				}
				if err := <-second; err != want {
					t.Fatalf("second caller: got %v, want %v", err, want)
				}
				if g.calls.Load() != 1 {
					t.Fatal("compilation was not shared")
				}
				if _, err := r.Run(t.Context(), original, []byte("1")); err != ErrProtocol {
					t.Fatal(err)
				}
				if g.calls.Load() != wantCalls {
					t.Fatal("compile count", g.calls.Load())
				}
			})
		})
	}
}
