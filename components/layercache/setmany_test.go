package layercache

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOrderedFacadeSetManyCustomSeparator(t *testing.T) {
	base := newCache[string](t, newLocal(), nil, WithSeparator("/"))
	users := NewT[int, string](base.Cache)
	ids, err := users.SetMany(t.Context(), "users", map[int]string{2: "Alice", 10: "Bob"}, time.Minute)
	require.NoError(t, err)
	require.Equal(t, []int{2, 10}, ids)
	for key, want := range map[string]string{"users/2": "Alice", "users/10": "Bob"} {
		got, err := base.Get(t.Context(), key)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

func TestOrderedFacadeSetManyPartialSuccess(t *testing.T) {
	r := newFeatureRemote()
	base := newCache[string](t, nil, r)
	users := NewT[int, string](base.Cache)
	r.set = func(_ context.Context, key string, data []byte, ttl time.Duration) error {
		if key == base.prefix+"users:3" {
			return errBackend
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.data[key] = Entry{Data: data, ExpiresAt: time.Now().Add(ttl)}
		return nil
	}
	ids, err := users.SetMany(t.Context(), "users", map[int]string{2: "Alice", 3: "Bob", 10: "Carol"}, time.Minute)
	require.ErrorIs(t, err, errBackend)
	require.Equal(t, []int{2, 10}, ids)
	require.EqualValues(t, 1, r.batchWrites.Load())
}

type collidingID int

func (collidingID) String() string { return "same" }

func TestOrderedFacadeSetManyRejectsCollidingKeys(t *testing.T) {
	r := newFeatureRemote()
	users := NewT[collidingID, string](newCache[string](t, nil, r).Cache)
	ids, err := users.SetMany(t.Context(), "users", map[collidingID]string{1: "Alice", 2: "Bob"}, time.Minute)
	require.ErrorIs(t, err, ErrInvalidOptions)
	require.Empty(t, ids)
	require.Zero(t, r.batchWrites.Load())
}

func TestTypedSetManyPartialAndUnknown(t *testing.T) {
	for _, mode := range []string{"batch", "fallback"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newFeatureRemote()
				var backend Store = r
				if mode == "fallback" {
					backend = r.memRemote
				}
				events := make(chan Event, 1)
				c := newCache[string](t, newLocal(), backend, WithEventHandler(func(_ context.Context, e Event) error {
					if e.Type == EventBatch {
						events <- e
					}
					return nil
				}))
				scope := WithMemoScope(ctx)
				values := map[string]string{"confirmed": "new", "lost-reply": "applied", "failed": "never stored"}
				for key := range values {
					require.NoError(t, c.Set(scope, key, "old"))
					_, err := c.Get(scope, key) // warm L1 and request memo
					require.NoError(t, err)
				}
				r.set = func(_ context.Context, key string, data []byte, ttl time.Duration) error {
					if key == c.prefix+"failed" {
						return errBackend
					}
					r.mu.Lock()
					r.data[key] = Entry{Data: data, ExpiresAt: time.Now().Add(ttl)}
					r.mu.Unlock()
					if key == c.prefix+"lost-reply" {
						return errBackend
					}
					return nil
				}
				before := r.writes.Load()
				keys, err := c.SetMany(scope, values, time.Minute)
				require.ErrorIs(t, err, errBackend)
				require.Equal(t, []string{"confirmed"}, keys)
				require.EqualValues(t, 3, r.writes.Load()-before, "never replay unknown writes")
				if mode == "batch" {
					require.EqualValues(t, 1, r.batchWrites.Load())
				}
				synctest.Wait()
				require.Len(t, events, 1)
				require.Equal(t, keys, (<-events).Keys)
				for key, want := range map[string]string{"confirmed": "new", "lost-reply": "applied", "failed": "old"} {
					_, found := c.local.Get(c.prefix + key)
					require.Equal(t, key == "confirmed", found)
					got, err := c.Get(scope, key)
					require.NoError(t, err)
					require.Equal(t, want, got)
				}
				assertIdle(t, c)
			})
		})
	}
}

func TestTypedSetManyLocalAndEncodingErrors(t *testing.T) {
	c := newCache[batchRecord](t, newLocal(), nil, WithCodec(selectiveCodec{}))
	values := map[string]batchRecord{"bad": {"bad"}, "b": {"B"}, "a": {"A"}}
	keys, err := c.SetMany(ctx, values, 0)
	require.ErrorIs(t, err, ErrInvalidTTL)
	require.Empty(t, keys)
	keys, err = c.SetMany(ctx, nil, time.Minute)
	require.NoError(t, err)
	require.Empty(t, keys)
	keys, err = c.SetMany(ctx, values, time.Minute)
	require.ErrorIs(t, err, errBackend)
	require.Equal(t, []string{"a", "b"}, keys)
	for _, key := range keys {
		v, err := c.Get(ctx, key)
		require.NoError(t, err)
		require.Equal(t, values[key], v)
	}
	_, err = c.Get(ctx, "bad")
	require.ErrorIs(t, err, ErrMiss)
}

func TestTypedSetManyLateReceipts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &delayedBatchReceiptRemote{newFeatureRemote()}
		c := newCache[string](t, newLocal(), r, WithRemoteTimeout(20*time.Millisecond))
		keys, err := c.SetMany(ctx, map[string]string{"b": "B", "a": "A"}, time.Minute)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, []string{"a", "b"}, keys)
		for _, key := range keys {
			_, hit := c.local.Get(c.prefix + key)
			require.False(t, hit, "a late receipt confirms L2 only")
		}
	})
}

func TestTypedSetManyUnknownWriteFencesLocalLoader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFeatureRemote()
		c := newCache[string](t, newLocal(), r)
		started, release := make(chan struct{}), make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, err := c.GetOrLoad(ctx, "k", func(context.Context, string) (string, error) {
				close(started)
				<-release
				return "late", nil
			})
			done <- err
		}()
		<-started
		r.set = func(_ context.Context, key string, data []byte, ttl time.Duration) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.data[key] = Entry{Data: data, ExpiresAt: time.Now().Add(ttl)}
			return errBackend
		}
		keys, err := c.SetMany(ctx, map[string]string{"k": "winner"}, time.Minute)
		close(release)
		require.ErrorIs(t, err, errBackend)
		require.Empty(t, keys)
		require.ErrorIs(t, <-done, ErrInvalidated)
		v, err := c.Get(ctx, "k")
		require.NoError(t, err)
		require.Equal(t, "winner", v)
	})
}
