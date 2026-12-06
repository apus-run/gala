package layercache_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/apus-run/gala/components/layercache"
	"github.com/apus-run/gala/components/layercache/redisstore"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type casBackend interface {
	layercache.Store
	layercache.CompareAndSwapStore
}

func TestCompareAndSwapContract(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			store := layercache.NewMemoryCASForTest()
			runCASContract(t, store, time.Sleep, func(key string) time.Duration {
				entry, err := store.Get(t.Context(), key)
				require.NoError(t, err)
				return time.Until(entry.ExpiresAt)
			})
		})
	})
	t.Run("redis", func(t *testing.T) {
		server := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: server.Addr()})
		t.Cleanup(func() { require.NoError(t, client.Close()) })
		store, err := redisstore.New(client)
		require.NoError(t, err)
		runCASContract(t, store, server.FastForward, server.TTL)
	})
}

func runCASContract(t *testing.T, store casBackend, advance func(time.Duration), remaining func(string) time.Duration) {
	ctx := t.Context()
	const key = "contract"
	empty := []byte{}
	binary := []byte{1, 0, 255}
	swap := func(old, next []byte, ttl time.Duration, want bool) {
		t.Helper()
		deadline, ok, err := store.CompareAndSwap(ctx, key, old, next, ttl)
		require.NoError(t, err)
		require.Equal(t, want, ok)
		if next == nil || !ok {
			require.True(t, deadline.IsZero())
		} else {
			require.False(t, deadline.After(time.Now().Add(ttl)))
			require.Positive(t, time.Until(deadline))
		}
	}
	swap(nil, nil, 0, true)
	swap(nil, empty, time.Minute, true)
	swap(nil, binary, time.Hour, false)
	swap(empty, binary, time.Minute, true)
	advance(10 * time.Second)
	swap(empty, nil, 0, false)
	swap(empty, empty, time.Hour, false)
	for _, invalid := range []struct {
		next []byte
		ttl  time.Duration
	}{{binary, 0}, {binary, -time.Second}, {nil, time.Second}} {
		_, ok, err := store.CompareAndSwap(ctx, key, binary, invalid.next, invalid.ttl)
		require.ErrorIs(t, err, layercache.ErrInvalidTTL)
		require.False(t, ok)
	}
	require.Equal(t, 50*time.Second, remaining(key))
	entry, err := store.Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, binary, entry.Data)
	advance(time.Minute)
	swap(binary, binary, time.Minute, false)
	swap(nil, binary, time.Minute, true)
	swap(binary, nil, 0, true)
	_, err = store.Get(ctx, key)
	require.ErrorIs(t, err, layercache.ErrMiss)

	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			_, ok, err := store.CompareAndSwap(ctx, key, nil, binary, time.Minute)
			if err != nil {
				t.Errorf("concurrent CAS: %v", err)
			}
			if ok {
				winners.Add(1)
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 1, winners.Load())
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, _, err = store.CompareAndSwap(cancelled, key, binary, nil, 0)
	require.ErrorIs(t, err, context.Canceled)
}
