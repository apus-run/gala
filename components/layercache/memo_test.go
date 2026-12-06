package layercache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// The writer reads back the stored bytes before its Set reply times out.
type timeoutAfterSet struct{ *memRemote }

func (r timeoutAfterSet) Set(ctx context.Context, key string, data []byte, ttl time.Duration) (time.Time, error) {
	if _, err := r.memRemote.Set(ctx, key, data, ttl); err != nil {
		return time.Time{}, err
	}
	stored, err := r.memRemote.Get(ctx, key)
	if err != nil {
		return time.Time{}, err
	}
	if !bytes.Equal(stored.Data, data) {
		return time.Time{}, fmt.Errorf("read back %q for %q, wrote %q", stored.Data, key, data)
	}
	return time.Time{}, context.DeadlineExceeded
}

func seedLocalAndRemote(t *testing.T, ctx context.Context, c *Cache, remote *memRemote, key, value string) []byte {
	t.Helper()
	data, err := c.encode(value, false)
	require.NoError(t, err)
	fullKey := c.prefix + key
	expires, err := remote.Set(ctx, fullKey, data, time.Hour)
	require.NoError(t, err)
	c.local.Set(fullKey, Entry{Data: data, ExpiresAt: expires}, time.Hour)
	return data
}

type memoBarrierLocal struct {
	Local
	first        sync.Once
	beforeRemove chan struct{}
	published    chan struct{}
	abort        chan struct{}
}

func (l *memoBarrierLocal) Remove(key string) bool {
	l.first.Do(func() {
		close(l.beforeRemove)
		select {
		case <-l.published:
		case <-l.abort:
		}
	})
	return l.Local.Remove(key)
}

func TestMemoSetTimeoutAfterRemoteWrite(t *testing.T)    { testMemoDuringSet(t, true) }
func TestMemoSuccessfulSetAfterPublication(t *testing.T) { testMemoDuringSet(t, false) }

func testMemoDuringSet(t *testing.T, timeout bool) {
	synctest.Test(t, func(t *testing.T) {
		const key = "K"
		remote := newRemote()
		local := &memoBarrierLocal{
			Local:        newLocal(),
			beforeRemove: make(chan struct{}),
			published:    make(chan struct{}),
			abort:        make(chan struct{}),
		}
		var store Store = remote
		if timeout {
			store = timeoutAfterSet{remote}
		}
		cache := newCache[string](t, local, store).Cache
		writer, reader := NewTyped[string](cache), NewTyped[string](cache)
		ctx := WithMemoScope(t.Context())
		scope := memoFrom(ctx)
		mk := memoKey{cache, key}

		v1 := seedLocalAndRemote(t, ctx, cache, remote, key, "V1")
		_, hit := scope.lookup(mk)
		require.False(t, hit)

		defer close(local.abort) // Release the writer during failed-test cleanup.
		setDone := make(chan error, 1)
		go func() { setDone <- writer.Set(ctx, key, "V2") }()
		select {
		case <-local.beforeRemove:
		case <-time.After(time.Second):
			t.Fatal("Set did not reach the first L1 removal")
		}

		go func() {
			readsBeforeGet := remote.reads.Load()
			value, err := reader.Get(ctx, key)
			if delta := remote.reads.Load() - readsBeforeGet; delta != 0 {
				t.Errorf("Get while Set is blocked made %d remote reads, want 0", delta)
			}
			if err != nil || value != "V1" {
				t.Errorf("Get while Set is blocked = (%q, %v), want (V1, nil)", value, err)
				return
			}
			// Only the published bytes in this scope and cache can open the gate.
			if entry, ok := scope.lookup(mk); ok && bytes.Equal(entry.Data, v1) {
				close(local.published)
			}
		}()
		select {
		case <-local.published:
		case <-time.After(time.Second):
			t.Fatal("V1 was not published to the scoped memo before L1 removal")
		}
		select {
		case err := <-setDone:
			if timeout {
				require.ErrorIs(t, err, context.DeadlineExceeded)
			} else {
				require.NoError(t, err)
			}
		case <-time.After(time.Second):
			t.Fatal("Set did not return after memo publication")
		}
		require.NoError(t, ctx.Err())
		readsAfterSet := remote.reads.Load()
		got, err := reader.Get(ctx, key)
		require.NoError(t, err)
		if timeout {
			if delta := remote.reads.Load() - readsAfterSet; got != "V2" || delta != 1 {
				t.Fatalf("first Get after Set timeout: value=%q remote reads=%d, want V2 and 1 remote read", got, delta)
			}
		} else {
			require.Equal(t, "V2", got)
		}
	})
}

type pausedL1Read struct {
	Local
	paused   atomic.Bool
	snapshot chan Entry
	resume   chan struct{}
}

func (l *pausedL1Read) Get(key string) (Entry, bool) {
	entry, hit := l.Local.Get(key)
	if hit && l.paused.CompareAndSwap(false, true) {
		l.snapshot <- entry
		<-l.resume
	}
	return entry, hit
}

func TestMemoSetTimeoutDiscardsLateFill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const key = "K"
		remote := newRemote()
		local := &pausedL1Read{
			Local:    newLocal(),
			snapshot: make(chan Entry, 1),
			resume:   make(chan struct{}),
		}
		reader := newCache[string](t, local, timeoutAfterSet{remote})
		writer := NewTyped[string](reader.Cache)
		ctx := WithMemoScope(t.Context())
		v1 := seedLocalAndRemote(t, ctx, reader.Cache, remote, key, "V1")

		resume := sync.OnceFunc(func() { close(local.resume) })
		defer resume()
		readDone := make(chan result, 1)
		go func() {
			value, err := reader.Get(ctx, key)
			readDone <- result{value, err}
		}()
		select {
		case snapshot := <-local.snapshot:
			require.Equal(t, v1, snapshot.Data)
		case <-time.After(time.Second):
			t.Fatal("Get did not capture V1 from L1")
		}

		setDone := make(chan error, 1)
		go func() { setDone <- writer.Set(ctx, key, "V2") }()
		select {
		case err := <-setDone:
			require.ErrorIs(t, err, context.DeadlineExceeded)
		case <-time.After(time.Second):
			t.Fatal("Set did not return while the L1 reader was paused")
		}
		require.NoError(t, ctx.Err())
		resume()
		old := <-readDone
		require.NoError(t, old.err)
		require.Equal(t, "V1", old.value)

		reads := remote.reads.Load()
		got, err := reader.Get(ctx, key)
		require.NoError(t, err)
		if delta := remote.reads.Load() - reads; got != "V2" || delta != 1 {
			t.Fatalf("first Get after the old read finished: value=%q remote reads=%d, want V2 and 1 remote read", got, delta)
		}
	})
}

func TestMemoScopeAndCacheIdentity(t *testing.T) {
	r := newRemote()
	c := newCache[map[string][]int](t, nil, r)
	require.NoError(t, c.Set(t.Context(), "K", map[string][]int{"numbers": {1}}))
	a, b := WithMemoScope(t.Context()), WithMemoScope(t.Context())
	first, err := c.Get(a, "K")
	require.NoError(t, err)
	require.EqualValues(t, 1, r.reads.Load())
	first["numbers"][0] = 2
	alias := NewTyped[map[string][]int](c.Cache)
	got, err := alias.Get(a, "K")
	require.NoError(t, err)
	require.Equal(t, 1, got["numbers"][0])
	require.EqualValues(t, 1, r.reads.Load())
	_, err = c.Get(b, "K")
	require.NoError(t, err)
	require.EqualValues(t, 2, r.reads.Load())
	other := newCache[string](t, nil, newRemote())
	require.NoError(t, other.Set(a, "K", "other"))
	value, err := other.Get(a, "K")
	require.NoError(t, err)
	require.Equal(t, "other", value)
	r.reads.Store(0)
	for range 2 {
		_, err = c.Get(t.Context(), "K")
		require.NoError(t, err)
	}
	require.EqualValues(t, 2, r.reads.Load())
	cancelled, cancel := context.WithCancel(a)
	cancel()
	_, err = c.Get(cancelled, "K")
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, c.Close())
	_, err = c.Get(a, "K")
	require.ErrorIs(t, err, ErrClosed)
}

func TestMemoReadOptions(t *testing.T) {
	for _, mode := range []string{"skip get", "skip loader", "refresh", "refresh and skip", "disabled refresh", "invalid TTL", "invalid destination"} {
		t.Run(mode, func(t *testing.T) {
			r := newFeatureRemote()
			var opts []Option
			if mode == "refresh" || mode == "refresh and skip" {
				opts = []Option{WithRefreshInterval(time.Hour)}
			}
			c := newCache[string](t, newLocal(), r, opts...)
			ctx := WithMemoScope(t.Context())
			seedLocalAndRemote(t, ctx, c.Cache, r.memRemote, "K", "V1")
			got, err := c.Get(ctx, "K")
			require.NoError(t, err)
			require.Equal(t, "V1", got)
			data, err := c.encode("V2", false)
			require.NoError(t, err)
			_, err = r.Set(ctx, c.prefix+"K", data, time.Hour)
			require.NoError(t, err)
			load := func(context.Context, string) (string, error) { return "", errors.New("unexpected loader call") }
			require.Zero(t, c.TaskSize())
			switch mode {
			case "skip get":
				got, err = c.GetSkippingLocal(ctx, "K")
			case "skip loader":
				got, err = c.GetOrLoad(ctx, "K", load, SkipLocal(true))
			case "refresh":
				got, err = c.GetOrLoad(ctx, "K", load, Refresh(true))
			case "refresh and skip":
				got, err = c.GetOrLoad(ctx, "K", load, Refresh(true), SkipLocal(true))
			case "disabled refresh":
				_, err = c.GetOrLoad(ctx, "K", load, Refresh(true))
				require.ErrorIs(t, err, ErrInvalidOptions)
				return
			case "invalid TTL":
				_, err = c.GetOrLoad(ctx, "K", load, TTL(0))
				require.ErrorIs(t, err, ErrInvalidTTL)
				return
			case "invalid destination":
				require.ErrorIs(t, c.Once(ctx, "K", Value("wrong")), ErrInvalidOptions)
				return
			}
			require.NoError(t, err)
			if mode == "refresh" || mode == "refresh and skip" {
				require.Equal(t, 1, c.TaskSize())
			}
			if mode == "refresh" {
				require.Equal(t, "V1", got)
				require.Zero(t, r.reads.Load())
			} else {
				require.Equal(t, "V2", got)
				require.EqualValues(t, 1, r.reads.Load())
			}
		})
	}
}

func TestMemoBatchPartialRetry(t *testing.T) {
	ctx := WithMemoScope(t.Context())
	r := newFeatureRemote()
	c := newCache[string](t, nil, r)
	require.NoError(t, c.Set(ctx, "A", "a"))
	_, err := c.Get(ctx, "A")
	require.NoError(t, err)
	_, err = c.Get(ctx, "B")
	require.ErrorIs(t, err, ErrMiss)
	reads := r.reads.Load()
	_, err = c.Get(ctx, "B")
	require.ErrorIs(t, err, ErrMiss)
	require.Equal(t, reads, r.reads.Load())
	partial := errors.New("C unavailable")
	var requests [][]string
	load := func(_ context.Context, keys []string) (map[string]string, error) {
		requests = append(requests, slices.Clone(keys))
		if len(requests) == 1 {
			return map[string]string{"B": "b"}, partial
		}
		return map[string]string{"C": "c"}, nil
	}
	keys := []string{"A", "B", "C", "C"}
	got, err := c.MGet(ctx, keys, load)
	require.ErrorIs(t, err, partial)
	require.Equal(t, map[string]string{"A": "a", "B": "b"}, got)
	// Remove B remotely so that a successful retry proves the partial B was memoized.
	require.NoError(t, r.Delete(ctx, c.prefix+"B"))
	got, err = c.MGet(ctx, keys, load)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "a", "B": "b", "C": "c"}, got)
	require.Equal(t, [][]string{{"B", "C"}, {"C"}}, requests)
	require.NoError(t, c.Set(ctx, "B", "new"))
	v, err := c.Get(ctx, "B")
	require.NoError(t, err)
	require.Equal(t, "new", v)
}

func TestMemoWaitersOwnTheirResults(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprintf("batch=%t", batch), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newRemote()
				c := newCache[string](t, nil, r)
				a, b := WithMemoScope(t.Context()), WithMemoScope(t.Context())
				wait, cancel := context.WithCancel(a)
				defer cancel()
				started, release := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				var calls atomic.Int32
				load := func(context.Context, string) (string, error) {
					if calls.Add(1) == 1 {
						close(started)
					}
					<-release
					return "V1", nil
				}
				read := func(ctx context.Context) result {
					if batch {
						m, err := c.MGet(ctx, []string{"K"}, func(ctx context.Context, keys []string) (map[string]string, error) {
							v, err := load(ctx, keys[0])
							return map[string]string{"K": v}, err
						})
						return result{m["K"], err}
					}
					v, err := c.GetOrLoad(ctx, "K", load)
					return result{v, err}
				}
				left, right := make(chan result, 1), make(chan result, 1)
				go func() { left <- read(wait) }()
				<-started
				go func() { right <- read(b) }()
				synctest.Wait()
				cancel()
				require.ErrorIs(t, (<-left).err, context.Canceled)
				unblock()
				got := <-right
				require.NoError(t, got.err)
				require.Equal(t, "V1", got.value)
				require.EqualValues(t, 1, calls.Load())
				require.NoError(t, c.Set(t.Context(), "K", "V2"))
				n := r.reads.Load()
				v, err := c.Get(b, "K")
				require.NoError(t, err)
				require.Equal(t, "V1", v)
				require.Equal(t, n, r.reads.Load())
				v, err = c.Get(a, "K")
				require.NoError(t, err)
				require.Equal(t, "V2", v)
				require.Equal(t, n+1, r.reads.Load())
			})
		})
	}
}

// publish checks the caller's context under the memo lock after comparing
// versions. Pause that check without adding a production test hook.
type pausedPublishContext struct {
	context.Context
	compared, resume chan struct{}
}

func (p pausedPublishContext) Err() error { close(p.compared); <-p.resume; return p.Context.Err() }

type notifyMemoLookup struct {
	context.Context
	reached chan struct{}
}

func (n notifyMemoLookup) Value(key any) any {
	if _, ok := key.(memoScopeKey); ok {
		close(n.reached)
	}
	return n.Context.Value(key)
}

func TestMemoPublishAndInvalidateShareCriticalSection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRemote()
		c := newCache[string](t, nil, r)
		ctx := WithMemoScope(t.Context())
		require.NoError(t, c.Set(ctx, "K", "V1"))
		scope := memoFrom(ctx)
		k := memoKey{c.Cache, "K"}
		before, _ := scope.lookup(k)
		v1, err := c.getEntry(ctx, c.prefix+"K", false)
		require.NoError(t, err)
		barrier := pausedPublishContext{ctx, make(chan struct{}), make(chan struct{})}
		open := sync.OnceFunc(func() { close(barrier.resume) })
		defer open()
		read := make(chan error, 1)
		go func() { read <- scope.publish(barrier, k, before.version, v1) }()
		<-barrier.compared
		writer := NewTyped[string](c.Cache)
		set := make(chan error, 1)
		atFence := notifyMemoLookup{ctx, make(chan struct{})}
		go func() { set <- writer.Set(atFence, "K", "V2") }()
		<-atFence.reached
		if scope.mu.TryLock() {
			scope.mu.Unlock()
			t.Fatal("version comparison and publication did not hold the memo lock")
		}
		v2, err := r.Get(ctx, c.prefix+"K")
		require.NoError(t, err)
		var got string
		require.NoError(t, c.decode(v2.Data, &got))
		require.Equal(t, "V2", got)
		select {
		case <-set:
			t.Fatal("Set returned before the in-flight publication released the memo lock")
		default:
		}
		open()
		require.NoError(t, <-read)
		require.NoError(t, <-set)
		got, err = c.Get(ctx, "K")
		require.NoError(t, err)
		require.Equal(t, "V2", got)
	})
}

func TestMemoRetryDecodeAndRespectExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRemote()
		c := newCache[int](t, nil, r, WithNotFoundTTL(time.Second), WithRemoteTTL(time.Second))
		ctx := WithMemoScope(t.Context())
		_, err := c.GetOrLoad(ctx, "absent", func(context.Context, string) (int, error) { return 0, ErrNotFound })
		require.ErrorIs(t, err, ErrNotFound)
		reads := r.reads.Load()
		_, err = c.Get(ctx, "absent")
		require.ErrorIs(t, err, ErrNotFound)
		require.Equal(t, reads, r.reads.Load())
		v, err := c.GetOrLoad(ctx, "number", func(context.Context, string) (int, error) { return 42, nil })
		require.NoError(t, err)
		require.Equal(t, 42, v)
		values, err := c.MGet(ctx, []string{"batch"}, func(context.Context, []string) (map[string]int, error) { return map[string]int{"batch": 24}, nil })
		require.NoError(t, err)
		require.Equal(t, 24, values["batch"])
		time.Sleep(time.Second)
		for _, key := range []string{"number", "absent", "batch"} {
			_, err := c.Get(ctx, key)
			require.ErrorIs(t, err, ErrMiss)
		}
		text := NewTyped[string](c.Cache)
		require.NoError(t, text.Set(t.Context(), "bad", "invalid integer"))
		_, err = c.MGet(ctx, []string{"bad"}, nil)
		require.ErrorIs(t, err, ErrCorrupt)
		require.NoError(t, c.Set(t.Context(), "bad", 9))
		v, err = c.Get(ctx, "bad")
		require.NoError(t, err)
		require.Equal(t, 9, v)
	})
}

func TestMemoRetriesAmbiguousMissAndEmptyEnvelope(t *testing.T) {
	r := newRemote()
	c := newCache[string](t, newLocal(), r)
	ctx := WithMemoScope(t.Context())
	require.NoError(t, c.Set(ctx, "K", "valid"))
	c.local.Set(c.prefix+"K", Entry{ExpiresAt: time.Now().Add(time.Hour)}, time.Hour)
	_, err := c.Get(ctx, "K")
	require.ErrorIs(t, err, ErrCorrupt)
	c.local.Remove(c.prefix + "K")
	r.get = func(context.Context, string) (Entry, error) {
		return Entry{}, errors.Join(ErrMiss, context.DeadlineExceeded)
	}
	_, err = c.Get(ctx, "K")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, err = c.GetOrLoad(ctx, "K", func(context.Context, string) (string, error) { return "", errors.New("unexpected loader") })
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, hit, err := c.Lookup(ctx, "K")
	require.False(t, hit)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	exists, err := c.Exists(ctx, "K")
	require.False(t, exists)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	r.get = nil
	v, err := c.Get(ctx, "K")
	require.NoError(t, err)
	require.Equal(t, "valid", v)
}

func TestMemoLocalOnlyReceiptExpiresWithL1(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCache[string](t, newLocal(), nil, WithLocalTTL(time.Second), WithNotFoundTTL(time.Hour))
		ctx := WithMemoScope(t.Context())
		_, err := c.GetOrLoad(ctx, "positive", func(context.Context, string) (string, error) { return "v1", nil }, TTL(time.Hour))
		require.NoError(t, err)
		_, err = c.MGet(ctx, []string{"negative"}, func(context.Context, []string) (map[string]string, error) { return nil, nil })
		require.NoError(t, err)
		for _, key := range []string{"positive", "negative"} {
			entry, hit := memoFrom(ctx).lookup(memoKey{c.Cache, key})
			require.True(t, hit)
			local, ok := c.local.Get(c.prefix + key)
			require.True(t, ok)
			require.Equal(t, local.ExpiresAt, entry.ExpiresAt)
		}
		time.Sleep(time.Second)
		for _, key := range []string{"positive", "negative"} {
			_, err := c.Get(ctx, key)
			require.ErrorIs(t, err, ErrMiss)
		}
	})
}

func TestMemoRetriesMixedOriginError(t *testing.T) {
	custom := errors.New("unknown record")
	for _, sentinel := range []error{ErrNotFound, custom} {
		t.Run(sentinel.Error(), func(t *testing.T) {
			r := newRemote()
			c := newCache[string](t, nil, r, WithNotFoundTTL(time.Minute), WithErrNotFound(custom))
			ctx := WithMemoScope(t.Context())
			calls := 0
			load := func(context.Context, string) (string, error) {
				calls++
				if calls == 1 {
					return "", fmt.Errorf("origin: %w", errors.Join(sentinel, context.DeadlineExceeded))
				}
				return "recovered", nil
			}
			_, err := c.GetOrLoad(ctx, "K", load)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.ErrorIs(t, err, sentinel)
			require.Zero(t, r.writes.Load())
			_, hit := memoFrom(ctx).lookup(memoKey{c.Cache, "K"})
			require.False(t, hit)
			got, err := c.GetOrLoad(ctx, "K", load)
			require.NoError(t, err)
			require.Equal(t, "recovered", got)
			require.Equal(t, 2, calls)
		})
	}
}
