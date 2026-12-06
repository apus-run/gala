package layercache

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOrderedFacadeFlexible(t *testing.T) {
	const fresh, stale = time.Second, 3 * time.Second
	for _, tc := range []struct {
		name string
		age  time.Duration
		wait bool
	}{
		{"stale read returns old value", fresh, false},
		{"expired read waits for origin", stale + time.Nanosecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				base := newCache[string](t, newLocal(), nil, WithSeparator("/"))
				users := NewT[int, string](base.Cache)
				_, err := base.Flexible(t.Context(), "users/42", fresh, stale, func(context.Context, string) (string, error) {
					return "old", nil
				})
				require.NoError(t, err)
				time.Sleep(tc.age)

				started := make(chan int, 1)
				release, done := make(chan struct{}), make(chan struct{})
				var got string
				go func() {
					defer close(done)
					got, err = users.Flexible(t.Context(), "users", 42, fresh, stale, func(task context.Context, id int) (string, error) {
						started <- id
						select {
						case <-release:
							return "new", nil
						case <-task.Done():
							return "", task.Err()
						}
					})
				}()
				synctest.Wait()
				require.Len(t, started, 1)
				require.Equal(t, 42, <-started)
				select {
				case <-done:
					require.False(t, tc.wait, "expired read returned before the loader completed")
					require.NoError(t, err)
					require.Equal(t, "old", got)
				default:
					require.True(t, tc.wait, "stale read blocked on the loader")
				}
				close(release)
				<-done
				synctest.Wait()
				if tc.wait {
					require.NoError(t, err)
					require.Equal(t, "new", got)
				}
				stored, err := base.Get(t.Context(), "users/42")
				require.NoError(t, err)
				require.Equal(t, "new", stored)
			})
		})
	}
}

func TestFlexibleServesStaleAndSharesRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const fresh, stale = 10 * time.Second, 30 * time.Second
		c := newCache[int](t, newLocal(), nil, WithLoadTimeout(time.Minute))
		var calls atomic.Int32
		release := make(chan struct{})
		load := func(ctx context.Context, _ string) (int, error) {
			n := int(calls.Add(1))
			if n > 1 {
				select {
				case <-release:
				case <-ctx.Done():
					return 0, ctx.Err()
				}
			}
			return n, nil
		}
		read := func() (int, error) { return c.Flexible(ctx, "key", fresh, stale, load) }
		value, err := read()
		require.NoError(t, err)
		require.Equal(t, 1, value)

		time.Sleep(fresh - time.Nanosecond)
		value, err = read()
		require.NoError(t, err)
		require.Equal(t, 1, value)
		synctest.Wait()
		require.EqualValues(t, 1, calls.Load())

		time.Sleep(time.Nanosecond)
		const readers = 16
		var wg sync.WaitGroup
		var values [readers]int
		var errs [readers]error
		for i := range readers {
			wg.Go(func() { values[i], errs[i] = read() })
		}
		wg.Wait() // All callers return while the refresh is still blocked.
		synctest.Wait()
		for i := range readers {
			require.NoError(t, errs[i])
			require.Equal(t, 1, values[i])
		}
		require.EqualValues(t, 2, calls.Load())

		time.Sleep(stale - fresh)
		waited := make(chan struct{})
		go func() { value, err = read(); close(waited) }()
		synctest.Wait()
		select {
		case <-waited:
			t.Fatal("expired read returned before the in-flight refresh completed")
		default:
		}
		close(release)
		<-waited
		require.NoError(t, err)
		require.Equal(t, 2, value)
		require.EqualValues(t, 2, calls.Load())
		value, err = c.Get(ctx, "key")
		require.NoError(t, err)
		require.Equal(t, 2, value)
	})
}

func TestFlexibleExpiredReadLoadsSynchronously(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const fresh, stale = time.Second, 3 * time.Second
		c := newCache[string](t, nil, &casTestRemote{newRemote()})
		got, err := c.Flexible(ctx, "key", fresh, stale, func(context.Context, string) (string, error) { return "old", nil })
		require.NoError(t, err)
		require.Equal(t, "old", got)
		time.Sleep(stale + time.Nanosecond)

		started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			got, err = c.Flexible(ctx, "key", fresh, stale, func(context.Context, string) (string, error) {
				close(started)
				<-release
				return "new", nil
			})
		}()
		<-started
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("expired read returned before the loader completed")
		default:
		}
		close(release)
		<-done
		require.NoError(t, err)
		require.Equal(t, "new", got)
	})
}

func TestFlexibleRemoteRefillPreservesAge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const fresh, stale = 2 * time.Second, 5 * time.Second
		r := &casTestRemote{newRemote()}
		writer := newCache[string](t, nil, r)
		_, err := writer.Flexible(ctx, "key", fresh, stale, func(context.Context, string) (string, error) { return "old", nil })
		require.NoError(t, err)

		time.Sleep(fresh)
		reported := make(chan error, 1)
		reader := newCache[string](t, newLocal(), r, WithErrorHandler(func(err error) { reported <- err }))
		fail := func(context.Context, string) (string, error) { return "", errBackend }
		value, err := reader.Flexible(ctx, "key", fresh, stale, fail)
		require.NoError(t, err)
		require.Equal(t, "old", value)
		require.ErrorIs(t, <-reported, errBackend)
		value, err = reader.Get(ctx, "key")
		require.NoError(t, err)
		require.Equal(t, "old", value)

		time.Sleep(stale - fresh)
		_, err = reader.Flexible(ctx, "key", fresh, stale, fail)
		require.ErrorIs(t, err, errBackend)
	})
}

func TestFlexibleRefreshCannotUndoDelete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCache[string](t, newLocal(), nil)
		require.NoError(t, c.Set(ctx, "key", "untimestamped"))
		value, err := c.Flexible(ctx, "key", time.Second, time.Minute, func(context.Context, string) (string, error) {
			return "first fill", nil
		})
		require.NoError(t, err)
		require.Equal(t, "first fill", value)

		time.Sleep(time.Second)
		release := make(chan struct{})
		value, err = c.Flexible(ctx, "key", time.Second, time.Minute, func(context.Context, string) (string, error) {
			<-release
			return "late refresh", nil
		})
		require.NoError(t, err)
		require.Equal(t, "first fill", value)
		synctest.Wait()
		require.NoError(t, c.Delete(ctx, "key"))
		close(release)
		synctest.Wait()
		_, err = c.Get(ctx, "key")
		require.ErrorIs(t, err, ErrMiss)
	})
}

func TestFlexibleInvalidArguments(t *testing.T) {
	c := newCache[int](t, nil, newRemote())
	load := func(context.Context, string) (int, error) { return 0, errBackend }
	for _, windows := range [][2]time.Duration{{-1, time.Second}, {0, 0}, {time.Minute, time.Second}} {
		_, err := c.Flexible(ctx, "key", windows[0], windows[1], load)
		require.ErrorIs(t, err, ErrInvalidTTL)
	}
	_, err := c.Flexible(ctx, "key", time.Second, time.Minute, nil)
	require.ErrorIs(t, err, ErrInvalidOptions)
}

type casTestRemote struct{ *memRemote }

func (r *casTestRemote) CompareAndSwap(ctx context.Context, key string, old, next []byte, ttl time.Duration) (time.Time, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return time.Time{}, false, err
	}
	if (next == nil && ttl != 0) || (next != nil && ttl <= 0) {
		return time.Time{}, false, ErrInvalidTTL
	}
	entry, found := r.data[key]
	found = found && time.Now().Before(entry.ExpiresAt)
	if found != (old != nil) || (found && !bytes.Equal(entry.Data, old)) {
		return time.Time{}, false, nil
	}
	if next == nil {
		delete(r.data, key)
		return time.Time{}, true, nil
	}
	deadline := time.Now().Add(ttl)
	r.data[key] = Entry{Data: bytes.Clone(next), ExpiresAt: deadline}
	return deadline, true, nil
}

func TestFlexibleConflictingRefreshPreservesWinner(t *testing.T) {
	for _, tc := range []struct {
		name        string
		negativeTTL time.Duration
		sourceErr   error
	}{
		{"replacement", 0, nil},
		{"negative entry", time.Minute, ErrNotFound},
		{"conditional deletion", 0, ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := &casTestRemote{newRemote()}
				var refreshEvents atomic.Int64
				a := newCache[string](t, newLocal(), r, WithNotFoundTTL(tc.negativeTTL), WithEventHandler(func(_ context.Context, e Event) error {
					if e.Type == EventRefresh {
						refreshEvents.Add(1)
					}
					return nil
				}))
				b := newCache[string](t, newLocal(), r)
				read := func(load Loader[string]) (string, error) {
					return a.Flexible(ctx, "key", time.Second, time.Minute, load)
				}
				_, err := read(func(context.Context, string) (string, error) { return "old", nil })
				require.NoError(t, err)
				time.Sleep(time.Second)
				release := make(chan struct{})
				value, err := read(func(context.Context, string) (string, error) { <-release; return "late", tc.sourceErr })
				require.NoError(t, err)
				require.Equal(t, "old", value)
				synctest.Wait()
				require.NoError(t, b.Set(ctx, "key", "winner", TTL(10*time.Minute)))
				before, err := r.Get(ctx, b.prefix+"key")
				require.NoError(t, err)
				close(release)
				synctest.Wait()
				after, err := r.Get(ctx, b.prefix+"key")
				require.NoError(t, err)
				require.Equal(t, before, after)
				require.Zero(t, refreshEvents.Load())
				value, err = a.Get(ctx, "key")
				require.NoError(t, err)
				require.Equal(t, "winner", value)
			})
		})
	}
}

func TestFlexibleColdLoadReturnsConcurrentWinner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &casTestRemote{newRemote()}
		a := newCache[string](t, newLocal(), r)
		b := newCache[string](t, nil, r)
		release, done := make(chan struct{}), make(chan struct{})
		var value string
		var err error
		go func() {
			defer close(done)
			value, err = a.Flexible(ctx, "key", time.Second, time.Minute, func(context.Context, string) (string, error) { <-release; return "late", nil })
		}()
		synctest.Wait()
		require.NoError(t, b.Set(ctx, "key", "winner"))
		close(release)
		<-done
		require.NoError(t, err)
		require.Equal(t, "winner", value)
	})
}

func TestFlexibleRequiresRemoteCAS(t *testing.T) {
	r := newRemote()
	c := newCache[string](t, nil, r)
	var calls atomic.Int32
	_, err := c.Flexible(ctx, "key", time.Second, time.Minute, func(context.Context, string) (string, error) { calls.Add(1); return "", errBackend })
	require.ErrorIs(t, err, ErrUnsupported)
	require.Zero(t, calls.Load())
	require.Zero(t, r.reads.Load())
}

// NewMemoryCASForTest supplies the in-memory implementation to external contract tests.
func NewMemoryCASForTest() *casTestRemote { return &casTestRemote{newRemote()} }

func TestFlexibleWinnerMustStillBeUsable(t *testing.T) {
	for _, scenario := range []string{"deleted", "expired", "past caller stale", "negative"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := &casTestRemote{newRemote()}
				a := newCache[string](t, newLocal(), store, WithLoadTimeout(time.Minute))
				b := newCache[string](t, nil, store, WithNotFoundTTL(time.Minute))
				// Ordinary Set records require a synchronous Flexible fill.
				require.NoError(t, a.Set(ctx, "key", "initial", TTL(time.Second)))
				release, done := make(chan struct{}), make(chan error, 1)
				go func() {
					_, err := a.Flexible(ctx, "key", time.Second, 2*time.Second, func(context.Context, string) (string, error) { <-release; return "late", nil })
					done <- err
				}()
				synctest.Wait()
				want := ErrInvalidated
				switch scenario {
				case "deleted":
					require.NoError(t, b.Delete(ctx, "key"))
				case "expired":
					time.Sleep(time.Second)
				case "past caller stale":
					_, err := b.Flexible(ctx, "key", time.Second, time.Minute, func(context.Context, string) (string, error) { return "other", nil })
					require.NoError(t, err)
					time.Sleep(2 * time.Second)
				case "negative":
					_, err := b.Flexible(ctx, "key", time.Second, time.Minute, func(context.Context, string) (string, error) { return "", ErrNotFound })
					require.ErrorIs(t, err, ErrNotFound)
					want = ErrNotFound
				}
				close(release)
				require.ErrorIs(t, <-done, want)
				got, err := b.Get(ctx, "key")
				switch scenario {
				case "deleted", "expired":
					require.ErrorIs(t, err, ErrMiss)
				case "negative":
					require.ErrorIs(t, err, ErrNotFound)
				default:
					require.NoError(t, err)
					require.Equal(t, "other", got)
				}
			})
		})
	}
}

func TestFlexibleInvalidatesMemoScope(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCache[string](t, newLocal(), nil)
		scoped := WithMemoScope(t.Context())
		_, err := c.Get(scoped, "key")
		require.ErrorIs(t, err, ErrMiss)

		got, err := c.Flexible(scoped, "key", time.Second, time.Minute, func(context.Context, string) (string, error) {
			return "v1", nil
		})
		require.NoError(t, err)
		require.Equal(t, "v1", got)

		got, err = c.Get(scoped, "key")
		require.NoError(t, err)
		require.Equal(t, "v1", got)

		time.Sleep(time.Second)
		got, err = c.Flexible(scoped, "key", time.Second, time.Minute, func(context.Context, string) (string, error) {
			return "v2", nil
		})
		require.NoError(t, err)
		require.Equal(t, "v1", got)
		synctest.Wait()

		got, err = c.Get(scoped, "key")
		require.NoError(t, err)
		require.Equal(t, "v2", got)
	})
}
