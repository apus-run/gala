package layercache

import (
	"context"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apus-run/gala/components/ecache"
	"github.com/stretchr/testify/require"
)

func TestLocalCounterHonorsOriginalExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCache[int](t, newLocal(), nil)
		require.NoError(t, c.SetCounter(ctx, "k", math.MaxInt64, time.Minute))
		time.Sleep(30 * time.Second)
		_, _, err := c.Increment(ctx, "k", 1)
		require.ErrorIs(t, err, ErrCounterOverflow)
		v, ok, err := c.Increment(ctx, "k", math.MinInt64)
		require.NoError(t, err)
		require.True(t, ok)
		require.EqualValues(t, -1, v)
		time.Sleep(30 * time.Second)
		_, ok, err = c.Increment(ctx, "k", 1)
		require.NoError(t, err)
		require.False(t, ok)
		require.NoError(t, c.SetCounter(ctx, "k", math.MinInt64, time.Minute))
		_, _, err = c.Increment(ctx, "k", -1)
		require.ErrorIs(t, err, ErrCounterOverflow)
		require.Zero(t, c.Stats().LocalHits)
		require.Zero(t, c.Stats().LocalMisses)
	})
}

func TestLocalIncrementOrAdd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCache[int](t, newLocal(), nil)
		ctx := WithMemoScope(t.Context())
		for _, ttl := range []time.Duration{0, -time.Second} {
			_, err := c.IncrementOrAdd(ctx, "k", 1, ttl)
			require.ErrorIs(t, err, ErrInvalidTTL)
		}
		_, found, err := c.Increment(ctx, "k", 0)
		require.NoError(t, err)
		require.False(t, found)

		total, err := c.IncrementOrAdd(ctx, "k", 0, time.Minute)
		require.NoError(t, err)
		require.Zero(t, total)
		time.Sleep(30 * time.Second)
		total, err = c.IncrementOrAdd(ctx, "k", math.MinInt64, time.Hour)
		require.NoError(t, err)
		require.EqualValues(t, math.MinInt64, total)
		_, err = c.IncrementOrAdd(ctx, "k", -1, time.Hour)
		require.ErrorIs(t, err, ErrCounterOverflow)
		_, err = c.IncrementOrAdd(ctx, "k", 1, 0)
		require.ErrorIs(t, err, ErrInvalidTTL)
		total, found, err = c.Increment(ctx, "k", 0)
		require.NoError(t, err)
		require.True(t, found)
		require.EqualValues(t, math.MinInt64, total)

		time.Sleep(30 * time.Second)
		total, err = c.IncrementOrAdd(ctx, "k", -3, time.Hour)
		require.NoError(t, err)
		require.EqualValues(t, -3, total)
		time.Sleep(time.Hour)
		_, found, err = c.Increment(ctx, "k", 0)
		require.NoError(t, err)
		require.False(t, found)
	})
}

type missingCounter struct {
	*memRemote
	increments int
}

func (r *missingCounter) Increment(context.Context, string, int64) (int64, bool, error) {
	r.increments++
	return 0, false, nil
}

type contendedCounter struct{ *missingCounter }

func (r contendedCounter) SetIf(ctx context.Context, _ string, _ []byte, _ time.Duration, _ SetMode) (time.Time, bool, error) {
	select {
	case <-time.After(10 * time.Millisecond):
		return time.Time{}, false, nil
	case <-ctx.Done():
		return time.Time{}, false, ctx.Err()
	}
}

func TestIncrementOrAddRemoteBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		missing := &missingCounter{memRemote: newRemote()}
		c := newCache[int](t, nil, contendedCounter{missing}, WithRemoteTimeout(25*time.Millisecond))
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		_, err := c.IncrementOrAdd(ctx, "k", 1, time.Minute)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 25*time.Millisecond, time.Since(start))
		require.Equal(t, 3, missing.increments)
	})
}

type manualPruner struct {
	*memRemote
	err error
}

func (r *manualPruner) Prune(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, e := range r.data {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !time.Now().Before(e.ExpiresAt) {
			delete(r.data, key)
		}
	}
	return r.err
}

func TestPrunePhysicallyRemovesExpiredEntries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		local := ecache.New[string, Entry](ecache.WithMaxKeys(10))
		r := &manualPruner{memRemote: newRemote()}
		c := newCache[string](t, local, r)
		require.NoError(t, c.Set(ctx, "expired", "old", TTL(time.Second)))
		require.NoError(t, c.Set(ctx, "renewed", "old", TTL(time.Second)))
		time.Sleep(500 * time.Millisecond)
		require.NoError(t, c.Set(ctx, "renewed", "live", TTL(time.Minute)))
		time.Sleep(time.Second)
		require.Equal(t, 2, local.Len())
		ran, err := c.Prune(ctx)
		require.NoError(t, err)
		require.True(t, ran)
		require.Equal(t, 1, local.Len())
		require.Len(t, r.data, 1)
		require.Contains(t, r.data, c.prefix+"renewed")
		r.err = errBackend
		ran, err = c.Prune(ctx)
		require.True(t, ran)
		require.ErrorIs(t, err, errBackend)
	})
}

func TestMissingOptionalCapabilities(t *testing.T) {
	c := newCache[string](t, nil, newRemote())
	require.ErrorIs(t, c.SetCounter(ctx, "x", 0, time.Minute), ErrUnsupported)
	_, _, err := c.Increment(ctx, "x", 1)
	require.ErrorIs(t, err, ErrUnsupported)
	_, err = c.IncrementOrAdd(ctx, "x", 1, time.Minute)
	require.ErrorIs(t, err, ErrUnsupported)
	counterOnly := &missingCounter{memRemote: newRemote()}
	_, err = newCache[int](t, nil, counterOnly).IncrementOrAdd(ctx, "x", 1, time.Minute)
	require.ErrorIs(t, err, ErrUnsupported)
	require.Zero(t, counterOnly.increments)
	ran, err := c.Prune(ctx)
	require.NoError(t, err)
	require.False(t, ran)
}

func TestInvalidateLocalRejectsLateRemoteRead(t *testing.T) {
	remote := newRemote()
	view := newCache[string](t, newLocal(), remote)
	visible, err := view.encode("stale", false)
	require.NoError(t, err)
	started, release := make(chan struct{}), make(chan struct{})
	remote.get = func(ctx context.Context, key string) (Entry, error) {
		close(started)
		select {
		case <-ctx.Done():
			return Entry{}, ctx.Err()
		case <-release:
			return Entry{Data: visible, ExpiresAt: time.Now().Add(time.Minute)}, nil
		}
	}
	scoped := WithMemoScope(t.Context())
	observed := make(chan error, 1)
	go func() { _, err := view.Get(scoped, "k"); observed <- err }()
	<-started
	require.NoError(t, view.InvalidateLocal(scoped, "k"))
	close(release)
	require.ErrorIs(t, <-observed, ErrInvalidated)
	remote.get = nil
	_, ok, err := view.Lookup(scoped, "k")
	require.NoError(t, err)
	require.False(t, ok)
}
