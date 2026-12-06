package layercache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTouchFencesSlowFlexibleAndPreservesAge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewMemoryCASForTest()
		a := newCache[string](t, newLocal(), r)
		b := newCache[string](t, newLocal(), r)
		const fresh, stale = time.Second, 5 * time.Second
		key := a.prefix + "k"
		_, err := a.Flexible(ctx, "k", fresh, stale, func(context.Context, string) (string, error) { return "old", nil })
		require.NoError(t, err)
		initial, err := r.Get(ctx, key)
		require.NoError(t, err)
		time.Sleep(fresh)
		release := make(chan struct{})
		got, err := a.Flexible(ctx, "k", fresh, stale, func(task context.Context, _ string) (string, error) {
			select {
			case <-release:
				return "slow", nil
			case <-task.Done():
				return "", task.Err()
			}
		})
		require.NoError(t, err)
		require.Equal(t, "old", got)
		synctest.Wait()
		previous := initial
		for range 2 {
			ok, err := b.Touch(ctx, "k", time.Hour)
			require.NoError(t, err)
			require.True(t, ok)
			current, err := r.Get(ctx, key)
			require.NoError(t, err)
			require.NotEqual(t, previous.Data, current.Data)
			require.Equal(t, initial.Data, originalPacket(current.Data))
			require.Equal(t, time.Now().Add(time.Hour), current.ExpiresAt)
			previous = current
		}
		close(release)
		synctest.Wait()
		winner, err := r.Get(ctx, key)
		require.NoError(t, err)
		require.Equal(t, previous, winner)
		time.Sleep(stale - fresh)
		got, err = b.Flexible(ctx, "k", fresh, stale, func(context.Context, string) (string, error) { return "fresh", nil })
		require.NoError(t, err)
		require.Equal(t, "fresh", got)
	})
}

func TestPullAndTouchLocalAndRemote(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store Store
	}{{"local", nil}, {"remote", NewMemoryCASForTest()}} {
		t.Run(tc.name, func(t *testing.T) {
			view := newCache[int](t, newLocal(), tc.store, WithSeparator("/"), WithNotFoundTTL(time.Minute))
			c := NewT[int, int](view.Cache)
			scoped := WithMemoScope(t.Context())
			ok, err := c.Touch(scoped, "p", 7, time.Minute)
			require.NoError(t, err)
			require.False(t, ok)
			require.NoError(t, view.Set(scoped, "p/7", 0))
			_, ok, err = c.Lookup(scoped, "p", 7)
			require.NoError(t, err)
			require.True(t, ok)
			ok, err = c.Touch(scoped, "p", 7, time.Minute)
			require.NoError(t, err)
			require.True(t, ok)
			v, ok, err := c.Pull(scoped, "p", 7)
			require.NoError(t, err)
			require.True(t, ok)
			require.Zero(t, v)
			_, ok, err = c.Lookup(scoped, "p", 7)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = c.Pull(scoped, "p", 7)
			require.NoError(t, err)
			require.False(t, ok)

			require.NoError(t, NewTyped[string](view.Cache).Set(scoped, "bad", "invalid integer"))
			_, _, err = view.Pull(scoped, "bad")
			require.ErrorIs(t, err, ErrCorrupt)
			preserved, err := NewTyped[string](view.Cache).Get(scoped, "bad")
			require.NoError(t, err)
			require.Equal(t, "invalid integer", preserved)
			_, err = view.GetOrLoad(scoped, "negative", func(context.Context, string) (int, error) { return 0, ErrNotFound })
			require.ErrorIs(t, err, ErrNotFound)
			_, ok, err = view.Pull(scoped, "negative")
			require.NoError(t, err)
			require.False(t, ok)
			ok, err = view.Touch(scoped, "negative", time.Hour)
			require.NoError(t, err)
			require.False(t, ok)
			_, err = view.Get(scoped, "negative")
			require.ErrorIs(t, err, ErrNotFound)
		})
	}
}

type beforeSwap struct {
	*casTestRemote
	before func()
}

func (s *beforeSwap) CompareAndSwap(ctx context.Context, k string, old, next []byte, ttl time.Duration) (time.Time, bool, error) {
	s.before()
	return s.casTestRemote.CompareAndSwap(ctx, k, old, next, ttl)
}

func TestPullReturnsOnlyTheConsumedSnapshot(t *testing.T) {
	backend := NewMemoryCASForTest()
	b := newCache[map[string]string](t, nil, backend)
	replacement := map[string]string{"new": "replacement"}
	before := sync.OnceFunc(func() { require.NoError(t, b.Set(ctx, "k", replacement)) })
	a := newCache[map[string]string](t, newLocal(), &beforeSwap{backend, before})
	scoped := WithMemoScope(t.Context())
	require.NoError(t, a.Set(scoped, "k", map[string]string{"memo": "old"}))
	_, err := a.Get(scoped, "k")
	require.NoError(t, err)
	require.NoError(t, b.Set(ctx, "k", map[string]string{"observed": "changed"}))
	v, ok, err := a.Pull(scoped, "k")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, replacement, v)
	_, err = a.Get(scoped, "k")
	require.ErrorIs(t, err, ErrMiss)
}

func TestConcurrentPullHasOneWinner(t *testing.T) {
	r := NewMemoryCASForTest()
	clients := []*Typed[int]{newCache[int](t, newLocal(), r), newCache[int](t, newLocal(), r)}
	require.NoError(t, clients[0].Set(ctx, "k", 42))
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Go(func() {
			v, ok, err := clients[i%2].Pull(ctx, "k")
			if err != nil || (ok && v != 42) {
				t.Errorf("Pull = (%d, %t, %v)", v, ok, err)
			}
			if ok {
				wins.Add(1)
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 1, wins.Load())
}

func TestTouchLegacyPacketsAndUnsupportedStore(t *testing.T) {
	r := NewMemoryCASForTest()
	c := newCache[int](t, nil, r)
	for _, version := range []byte{1, 2} {
		_, err := r.Set(ctx, c.prefix+"k", []byte{'L', 'C', version, 0, '3'}, time.Minute)
		require.NoError(t, err)
		ok, err := c.Touch(ctx, "k", time.Minute)
		require.NoError(t, err)
		require.True(t, ok)
		v, ok, err := c.Pull(ctx, "k")
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, 3, v)
	}
	basic := newRemote()
	unavailable := newCache[int](t, nil, basic)
	_, err := unavailable.Touch(ctx, "k", time.Second)
	require.ErrorIs(t, err, ErrUnsupported)
	_, _, err = unavailable.Pull(ctx, "k")
	require.ErrorIs(t, err, ErrUnsupported)
	require.Zero(t, basic.reads.Load())
	_, err = c.Touch(ctx, "k", 0)
	require.ErrorIs(t, err, ErrInvalidTTL)
}

func TestLocalTouchUsesRequestedDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newCache[int](t, newLocal(), nil, WithLocalTTL(time.Second))
		require.NoError(t, v.Set(ctx, "k", 1))
		ok, err := v.Touch(ctx, "k", time.Minute)
		require.NoError(t, err)
		require.True(t, ok)
		time.Sleep(2 * time.Second)
		got, err := v.Get(ctx, "k")
		require.NoError(t, err)
		require.Equal(t, 1, got)
		time.Sleep(time.Minute)
		ok, err = v.Touch(ctx, "k", time.Minute)
		require.NoError(t, err)
		require.False(t, ok)
		_, ok, err = v.Pull(ctx, "k")
		require.NoError(t, err)
		require.False(t, ok)
	})
}

func TestTouchPreservesRefreshRegistrationUntilPull(t *testing.T) {
	c := newCache[string](t, newLocal(), nil, WithRefreshInterval(time.Hour))
	_, err := c.GetOrLoad(ctx, "k", func(context.Context, string) (string, error) { return "v", nil }, Refresh(true))
	require.NoError(t, err)
	require.Equal(t, 1, c.TaskSize())
	ok, err := c.Touch(ctx, "k", time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, 1, c.TaskSize())
	_, ok, err = c.Pull(ctx, "k")
	require.NoError(t, err)
	require.True(t, ok)
	require.Zero(t, c.TaskSize())
}

func TestJoinedMissErrorIsNotTreatedAsCleanMiss(t *testing.T) {
	r := NewMemoryCASForTest()
	r.get = func(context.Context, string) (Entry, error) {
		return Entry{}, errors.Join(ErrMiss, errBackend)
	}
	c := newCache[int](t, nil, r)
	_, err := c.Touch(ctx, "k", time.Minute)
	require.ErrorIs(t, err, errBackend)
	_, _, err = c.Pull(ctx, "k")
	require.ErrorIs(t, err, errBackend)
	_, err = c.Flexible(ctx, "k", time.Second, time.Minute, func(context.Context, string) (int, error) {
		t.Fatal("loader must not run on backend failure")
		return 0, nil
	})
	require.ErrorIs(t, err, errBackend)
}
