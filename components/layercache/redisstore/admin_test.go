package redisstore

import (
	"context"
	"crypto/rand"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/apus-run/gala/components/layercache"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestNamespaceIsolation(t *testing.T) {
	server := miniredis.RunT(t)
	server.SetTime(time.Now())
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), ContextTimeoutEnabled: true})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	testNamespaceIsolation(t, client, "fixture")
}

func testNamespaceIsolation(t *testing.T, client redis.UniversalClient, ns string) {
	t.Helper()
	ctx := t.Context()
	store, err := New(client)
	require.NoError(t, err)
	c := layercache.NewTyped[string](newRedisIntegrationCache(t, store, ns))
	peer := layercache.NewTyped[string](newRedisIntegrationCache(t, store, ns))
	sibling := layercache.NewTyped[string](newRedisIntegrationCache(t, store, ns+"-other"))
	scoped := layercache.WithMemoScope(ctx)
	const label = "shared"
	// Simulate a live lock owned by an independent application component.
	lockKey := "locks:" + ns + ":" + label
	require.NoError(t, client.Set(ctx, lockKey, "owner-token", time.Minute).Err())
	t.Cleanup(func() { require.NoError(t, client.Del(context.Background(), lockKey).Err()) })
	lockExpiry, err := client.Do(ctx, "pexpiretime", lockKey).Int64()
	require.NoError(t, err)
	p := redisIntegrationKey(ns, label)
	// A same-name business lock, a refresh lease and another namespace all survive.
	lease := "\x00layercache:refresh:" + p
	_, held, err := store.AcquireLease(ctx, lease, "internal-owner", time.Minute)
	require.NoError(t, err)
	require.True(t, held)
	t.Cleanup(func() { require.NoError(t, client.Del(context.Background(), lease).Err()) })
	require.NoError(t, c.Set(ctx, label, "value"))
	require.NoError(t, sibling.Set(ctx, label, "sibling"))
	require.NoError(t, sibling.SetCounter(ctx, label, 12, time.Minute))
	v, err := peer.Get(scoped, label)
	require.NoError(t, err)
	require.Equal(t, "value", v)
	require.NoError(t, c.SetCounter(ctx, label, math.MaxInt64-1, time.Minute))
	physicalCounter := "\x00layercache:counter:" + p
	before, err := client.Do(ctx, "pexpiretime", physicalCounter).Int64()
	require.NoError(t, err)
	n, ok, err := peer.Increment(ctx, label, 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, math.MaxInt64, n)
	_, _, err = c.Increment(ctx, label, 1)
	require.ErrorIs(t, err, layercache.ErrCounterOverflow)
	_, err = c.IncrementOrAdd(ctx, label, 1, time.Hour)
	require.ErrorIs(t, err, layercache.ErrCounterOverflow)
	require.NoError(t, c.Delete(ctx, label))
	require.NoError(t, peer.InvalidateLocal(scoped, label))
	_, ok, err = peer.Lookup(scoped, label)
	require.NoError(t, err)
	require.False(t, ok)
	_, err = c.Prune(ctx)
	require.NoError(t, err)
	n, ok, err = peer.Increment(ctx, label, 0)
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, math.MaxInt64, n)
	after, err := client.Do(ctx, "pexpiretime", physicalCounter).Int64()
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.NoError(t, client.Set(ctx, physicalCounter, "invalid", redis.KeepTTL).Err())
	_, _, err = c.Increment(ctx, label, -1)
	require.ErrorIs(t, err, layercache.ErrNotInteger)
	_, err = c.IncrementOrAdd(ctx, label, -1, time.Hour)
	require.ErrorIs(t, err, layercache.ErrNotInteger)
	require.Equal(t, "invalid", client.Get(ctx, physicalCounter).Val())
	v, err = sibling.GetSkippingLocal(ctx, label)
	require.NoError(t, err)
	require.Equal(t, "sibling", v)
	n, ok, err = sibling.Increment(ctx, label, 0)
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, 12, n)
	require.Equal(t, "internal-owner", client.Get(ctx, lease).Val())
	require.Equal(t, "owner-token", client.Get(ctx, lockKey).Val())
	expiry, err := client.Do(ctx, "pexpiretime", lockKey).Int64()
	require.NoError(t, err)
	require.Equal(t, lockExpiry, expiry)
}

func TestLostMutationRepliesAreNotReplayed(t *testing.T) {
	for _, mode := range []string{"pull", "touch", "increment", "set-counter"} {
		t.Run(mode, func(t *testing.T) {
			server := miniredis.RunT(t)
			script := compareAndSwapScript
			switch mode {
			case "increment":
				script = incrementScript
			case "set-counter":
				script = "638279571" // payload identifying this SET on the wire
			}
			client, attempts := lostReplyClient(t, server.Addr(), script, 3)
			store, err := New(client)
			require.NoError(t, err)
			ctx := layercache.WithMemoScope(t.Context())
			base := newRedisIntegrationCache(t, store, "lost")
			view := layercache.NewTyped[string](base)
			require.NoError(t, view.Set(ctx, "k", "value"))
			_, err = view.Get(ctx, "k")
			require.NoError(t, err)
			switch mode {
			case "pull":
				v, ok, err := view.Pull(ctx, "k")
				require.Error(t, err)
				require.False(t, ok)
				require.Empty(t, v)
				_, ok, err = view.Lookup(ctx, "k")
				require.NoError(t, err)
				require.False(t, ok)
			case "touch":
				ok, err := view.Touch(ctx, "k", time.Hour)
				require.Error(t, err)
				require.False(t, ok)
				require.Equal(t, time.Hour, server.TTL(redisIntegrationKey("lost", "k")))
			case "increment":
				require.NoError(t, base.SetCounter(ctx, "k", 7, time.Minute))
				_, ok, err := base.Increment(ctx, "k", 2)
				require.Error(t, err)
				require.False(t, ok)
				v, err := server.Get("\x00layercache:counter:" + redisIntegrationKey("lost", "k"))
				require.NoError(t, err)
				require.Equal(t, "9", v)
			case "set-counter":
				require.Error(t, base.SetCounter(ctx, "k", 638279571, time.Minute))
			}
			require.EqualValues(t, 1, attempts.Load())
		})
	}
}

func TestIncrementOrAddLostReplies(t *testing.T) {
	testIncrementOrAddLostReplies(t, miniredis.RunT(t).Addr(), 3)
}

func testIncrementOrAddLostReplies(t *testing.T, addr string, protocol int) {
	t.Helper()
	for _, test := range []struct {
		name, script string
		initial      int64
	}{
		{"create", conditionalScript, 0},
		{"increment", incrementScript, 7},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, attempts := lostReplyClient(t, addr, test.script, protocol)
			store, err := New(client)
			require.NoError(t, err)
			ns := "layercache-counter-reply-" + rand.Text()
			c := newRedisIntegrationCache(t, store, ns)
			ctx := t.Context()
			key := "\x00layercache:counter:" + redisIntegrationKey(ns, "errors")
			t.Cleanup(func() { require.NoError(t, client.Del(context.Background(), key).Err()) })
			if test.initial != 0 {
				require.NoError(t, c.SetCounter(ctx, "errors", test.initial, time.Minute))
			}
			_, err = c.IncrementOrAdd(ctx, "errors", 2, time.Hour)
			require.Error(t, err)
			n, err := client.Get(ctx, key).Int64()
			require.NoError(t, err)
			require.Equal(t, test.initial+2, n)
			require.EqualValues(t, 1, attempts.Load())
		})
	}
}

// Pause after a confirmed miss, just before this instance sends its NX write.
type pausedCounterCreate struct {
	*Store
	entered, resume chan struct{}
}

func (s pausedCounterCreate) SetIf(ctx context.Context, key string, data []byte, ttl time.Duration, mode layercache.SetMode) (time.Time, bool, error) {
	select {
	case s.entered <- struct{}{}:
	case <-ctx.Done():
		return time.Time{}, false, ctx.Err()
	}
	select {
	case <-s.resume:
		return s.Store.SetIf(ctx, key, data, ttl, mode)
	case <-ctx.Done():
		return time.Time{}, false, ctx.Err()
	}
}

func TestIncrementOrAddFirstWriteRace(t *testing.T) {
	server := miniredis.RunT(t)
	server.SetTime(time.Now())
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	testIncrementOrAddFirstWriteRace(t, client, "cold")
}

func testIncrementOrAddFirstWriteRace(t *testing.T, client redis.UniversalClient, ns string) {
	t.Helper()
	ctx := t.Context()
	store, err := New(client)
	require.NoError(t, err)
	paused := pausedCounterCreate{store, make(chan struct{}), make(chan struct{})}
	a := newRedisIntegrationCache(t, paused, ns, layercache.WithRemoteTimeout(5*time.Second))
	b := newRedisIntegrationCache(t, store, ns)
	resume := sync.OnceFunc(func() { close(paused.resume) })
	defer resume()
	type result struct {
		total int64
		err   error
	}
	done := make(chan result, 1)
	go func() {
		total, err := a.IncrementOrAdd(ctx, "errors", 1, time.Hour)
		done <- result{total, err}
	}()
	select {
	case <-paused.entered:
	case r := <-done:
		t.Fatalf("IncrementOrAdd returned before conditional creation: %v", r)
	}
	first, err := b.IncrementOrAdd(ctx, "errors", 1, time.Minute)
	require.NoError(t, err)
	require.EqualValues(t, 1, first)
	key := "\x00layercache:counter:" + redisIntegrationKey(ns, "errors")
	originalExpiry, err := client.Do(ctx, "pexpiretime", key).Int64()
	require.NoError(t, err)
	require.Positive(t, originalExpiry)
	resume()
	second := <-done
	require.NoError(t, second.err)
	require.EqualValues(t, 2, second.total)
	value, err := client.Get(ctx, key).Int64()
	require.NoError(t, err)
	require.EqualValues(t, 2, value)
	expiry, err := client.Do(ctx, "pexpiretime", key).Int64()
	require.NoError(t, err)
	require.Equal(t, originalExpiry, expiry)
}

func TestConcurrentCounters(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	store, err := New(client)
	require.NoError(t, err)
	clients := []*layercache.Cache{newRedisIntegrationCache(t, store, "multi"), newRedisIntegrationCache(t, store, "multi")}
	ctx := t.Context()
	require.NoError(t, clients[0].SetCounter(ctx, "n", 0, time.Minute))
	var wg sync.WaitGroup
	for i := range 30 {
		wg.Go(func() {
			_, ok, err := clients[i%2].Increment(ctx, "n", 1)
			if err != nil || !ok {
				t.Errorf("Increment = %v, %v", ok, err)
			}
		})
	}
	wg.Wait()
	n, ok, err := clients[0].Increment(ctx, "n", 0)
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, 30, n)
	server.FastForward(time.Minute)
	_, ok, err = clients[0].Increment(ctx, "n", -1)
	require.NoError(t, err)
	require.False(t, ok)
	n, err = clients[1].IncrementOrAdd(ctx, "n", -3, 2*time.Minute)
	require.NoError(t, err)
	require.EqualValues(t, -3, n)
	require.Equal(t, 2*time.Minute, server.TTL("\x00layercache:counter:"+redisIntegrationKey("multi", "n")))
}
