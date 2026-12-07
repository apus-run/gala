package conf_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	conf "github.com/apus-run/gala/components/conf/v2"
)

type watchFunc func(context.Context) (<-chan struct{}, error)

func (f watchFunc) Watch(ctx context.Context) (<-chan struct{}, error) { return f(ctx) }

type reloadFunc func(context.Context) error

func (f reloadFunc) Reload(ctx context.Context) error { return f(ctx) }

func TestRunMaxWait(t *testing.T) {
	const ms = time.Millisecond
	for _, tc := range []struct {
		name    string
		maxWait time.Duration
		first   time.Duration
	}{
		{"bounded burst", 250 * ms, 250 * ms},
		{"wait for quiet by default", 0, 315 * ms},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				reloads := make(chan time.Duration, 8)
				signals := make(chan struct{})
				watcher := watchFunc(func(context.Context) (<-chan struct{}, error) { return signals, nil })
				reload := reloadFunc(func(context.Context) error {
					reloads <- time.Since(start)
					return nil
				})
				checkReload := func(want time.Duration) {
					t.Helper()
					synctest.Wait()
					if n := len(reloads); n != 1 {
						t.Fatalf("got %d reloads, want one at %v", n, want)
					}
					if at := <-reloads; at != want {
						t.Fatalf("reloaded at %v, want %v", at, want)
					}
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() {
					done <- conf.Run(ctx, reload, conf.RunOptions{MaxWait: tc.maxWait}, watcher)
				}()

				// Seven changes at 0, 40, ..., 240ms keep the 75ms quiet timer moving.
				for i := range 7 {
					if i > 0 {
						time.Sleep(40 * ms)
					}
					signals <- struct{}{}
					synctest.Wait()
				}
				time.Sleep(tc.first - time.Since(start) - time.Nanosecond)
				synctest.Wait()
				if len(reloads) != 0 {
					t.Fatalf("early reload at %v", <-reloads)
				}
				time.Sleep(time.Nanosecond)
				checkReload(tc.first)

				// A new batch gets its own window and can finish as soon as it is quiet.
				time.Sleep(20 * ms)
				signals <- struct{}{}
				synctest.Wait()
				time.Sleep(75 * ms)
				checkReload(tc.first + 95*ms)
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestRunMaxWaitDuringReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var reloads []time.Duration
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		signals := make(chan struct{})
		watcher := watchFunc(func(context.Context) (<-chan struct{}, error) { return signals, nil })
		go func() {
			signals <- struct{}{}
			time.Sleep(80 * time.Millisecond)
			signals <- struct{}{}
		}()
		reload := reloadFunc(func(context.Context) error {
			reloads = append(reloads, time.Since(start))
			if len(reloads) == 1 {
				time.Sleep(300 * time.Millisecond)
			} else {
				cancel()
			}
			return nil
		})
		err := conf.Run(ctx, reload, conf.RunOptions{MaxWait: 250 * time.Millisecond}, watcher)
		want := []time.Duration{75 * time.Millisecond, 375 * time.Millisecond}
		if !errors.Is(err, context.Canceled) || !slices.Equal(reloads, want) {
			t.Fatalf("reloads = %v, err = %v, want %v and cancellation", reloads, err, want)
		}
	})
}

func TestRunRejectsNegativeMaxWait(t *testing.T) {
	reload := reloadFunc(func(context.Context) error { return nil })
	watcher := watchFunc(func(context.Context) (<-chan struct{}, error) {
		t.Fatal("started watcher with invalid MaxWait")
		return nil, nil
	})
	if err := conf.Run(t.Context(), reload, conf.RunOptions{MaxWait: -1}, watcher); err == nil {
		t.Fatal("accepted negative MaxWait")
	}
}

func TestRunCoalescesAndRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ch1, ch2 := make(chan struct{}, 4), make(chan struct{}, 4)
		var reads atomic.Int32
		value := 1
		failure := errors.New("temporarily unavailable")
		source := conf.SourceFunc(func(context.Context) (map[string]any, error) {
			if reads.Add(1) == 2 {
				return nil, failure
			}
			return map[string]any{"Value": value}, nil
		})
		cfg, err := conf.Open(ctx, struct{ Value int }{}, source)
		if err != nil {
			t.Fatal(err)
		}
		var failures atomic.Int32
		result := make(chan error, 1)
		go func() {
			result <- conf.Run(ctx, cfg, conf.RunOptions{Debounce: 10 * time.Millisecond, MaxWait: 20 * time.Millisecond, RetryInitial: time.Second, RetryMax: time.Second, OnError: func(err error) {
				if !errors.Is(err, failure) {
					t.Error(err)
				}
				failures.Add(1)
			}},
				watchFunc(func(context.Context) (<-chan struct{}, error) { return ch1, nil }), watchFunc(func(context.Context) (<-chan struct{}, error) { return ch2, nil }))
		}()
		synctest.Wait()
		value = 2
		ch1 <- struct{}{}
		synctest.Wait()
		time.Sleep(7 * time.Millisecond)
		ch2 <- struct{}{}
		synctest.Wait()
		time.Sleep(6 * time.Millisecond)
		synctest.Wait()
		if reads.Load() != 1 {
			t.Fatal("reloaded during burst", reads.Load())
		}
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		if failures.Load() != 1 || reads.Load() != 2 || cfg.Current().Value != 1 {
			t.Fatal(failures.Load(), reads.Load(), cfg.Current())
		}
		ch1 <- struct{}{}
		synctest.Wait()
		time.Sleep(100 * time.Millisecond) // Beyond MaxWait, still inside retry backoff.
		synctest.Wait()
		if reads.Load() != 2 {
			t.Fatalf("watch signal bypassed retry backoff: %d reads", reads.Load())
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if reads.Load() != 3 || cfg.Current().Value != 2 {
			t.Fatal("did not retry", reads.Load())
		}
		cancel()
		if !errors.Is(<-result, context.Canceled) {
			t.Fatal("cancellation not returned")
		}
	})
}
func TestRunRollbackAndLastError(t *testing.T) {
	cfg, e := conf.OpenTree(t.Context())
	if e != nil {
		t.Fatal(e)
	}
	denied := errors.New("watch failed")
	var started context.Context
	w := watchFunc(func(ctx context.Context) (<-chan struct{}, error) { started = ctx; return make(chan struct{}), nil })
	if e = conf.Run(t.Context(), cfg, conf.RunOptions{}, w, watchFunc(func(context.Context) (<-chan struct{}, error) { return nil, denied })); !errors.Is(e, denied) || started.Err() == nil {
		t.Fatal(e)
	}
	s := &fakeSource{}
	c, e := conf.Open(t.Context(), typed{}, s)
	if e != nil {
		t.Fatal(e)
	}
	s.err = denied
	w = func(context.Context) (<-chan struct{}, error) {
		ch := make(chan struct{}, 1)
		ch <- struct{}{}
		close(ch)
		return ch, nil
	}
	if e = conf.Run(t.Context(), c, conf.RunOptions{}, w); !errors.Is(e, denied) {
		t.Fatal(e)
	}
}

func TestOptional(t *testing.T) {
	ctx := t.Context()
	src := &fakeSource{err: fmt.Errorf("missing: %w", fs.ErrNotExist)}
	c, e := conf.Open(ctx, typed{Port: 8}, conf.Optional(src))
	if e != nil || c.Current().Port != 8 {
		t.Fatal(e)
	}
	old := c.Current()
	other := errors.New("decoder failed")
	for _, failure := range []error{fs.ErrPermission, other, fmt.Errorf("read: %w", errors.Join(fs.ErrNotExist, other))} {
		src.err = failure
		if e = c.Reload(ctx); !errors.Is(e, failure) || c.Current() != old {
			t.Fatal(e)
		}
	}
	if _, e = conf.Open(ctx, typed{}, conf.Optional((*fakeSource)(nil))); e == nil {
		t.Fatal("accepted nil")
	}
}

func TestRunCancelDuringRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		signals := make(chan struct{}, 1)
		signals <- struct{}{}
		var reads atomic.Int32
		src := conf.SourceFunc(func(context.Context) (map[string]any, error) {
			if reads.Add(1) > 1 {
				return nil, errors.New("load failed")
			}
			return nil, nil
		})
		cfg, err := conf.OpenTree(ctx, src)
		if err != nil {
			t.Fatal(err)
		}
		failed := make(chan struct{}, 1)
		done := make(chan error, 1)
		go func() {
			done <- conf.Run(ctx, cfg, conf.RunOptions{OnError: func(error) { failed <- struct{}{} }}, watchFunc(func(context.Context) (<-chan struct{}, error) { return signals, nil }))
		}()
		<-failed
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || reads.Load() != 2 {
			t.Fatal(err, reads.Load())
		}
	})
}
