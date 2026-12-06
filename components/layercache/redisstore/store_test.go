package redisstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"math"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/apus-run/gala/components/ecache"
	"github.com/apus-run/gala/components/layercache"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestStoreRoundTrip(t *testing.T) {
	for _, protocol := range []int{2, 3} {
		t.Run(string(rune('0'+protocol)), func(t *testing.T) {
			server := miniredis.RunT(t)
			client := redis.NewClient(&redis.Options{Addr: server.Addr(), Protocol: protocol, ContextTimeoutEnabled: true, MaxRetries: -1})
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			store, err := New(client)
			require.NoError(t, err)
			ctx := context.Background()
			_, err = store.Get(ctx, "absent")
			require.ErrorIs(t, err, layercache.ErrMiss)
			writeDeadline, err := store.Set(ctx, "key", []byte("value"), time.Second+999*time.Microsecond)
			require.NoError(t, err)
			require.True(t, writeDeadline.Before(time.Now().Add(time.Second)))
			require.Equal(t, time.Second, server.TTL("key"), "Redis TTL must be rounded down")
			entry, err := store.Get(ctx, "key")
			require.NoError(t, err)
			require.Equal(t, []byte("value"), entry.Data)
			require.True(t, entry.ExpiresAt.Before(time.Now().Add(time.Second)))
			require.Positive(t, time.Until(entry.ExpiresAt))
			server.FastForward(time.Second)
			_, err = store.Get(ctx, "key")
			require.ErrorIs(t, err, layercache.ErrMiss)
			require.NoError(t, server.Set("persistent", "external"))
			_, err = store.Get(ctx, "persistent")
			require.ErrorIs(t, err, layercache.ErrInvalidTTL)
			for _, ttl := range []time.Duration{0, -time.Second, time.Millisecond - 1} {
				_, err := store.Set(ctx, "invalid", nil, ttl)
				require.ErrorIs(t, err, layercache.ErrInvalidTTL)
				require.False(t, server.Exists("invalid"))
			}
			require.NoError(t, store.Delete(ctx, "persistent"))
			require.False(t, server.Exists("persistent"))
			require.NoError(t, store.Delete(ctx, "absent"))
			// GET against a different Redis type is a backend error, never a miss.
			_, err = server.Lpush("list", "x")
			require.NoError(t, err)
			_, err = store.Get(ctx, "list")
			require.Error(t, err)
			require.NotErrorIs(t, err, layercache.ErrMiss)
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			_, err = store.Set(cancelled, "cancelled", nil, time.Second)
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestLayercacheIntegration(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), ContextTimeoutEnabled: true, MaxRetries: -1})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	store, err := New(client)
	require.NoError(t, err)
	local := ecache.New[string, layercache.Entry](ecache.WithMaxKeys(10))
	base, err := layercache.New(layercache.WithLocal(local), layercache.WithStore(store), layercache.WithNamespace("users:v1"), layercache.WithNotFoundTTL(time.Second))
	c := layercache.NewTyped[string](base)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	ctx := context.Background()
	calls := 0
	load := func(context.Context, string) (string, error) { calls++; return "alice", nil }
	got, err := c.GetOrLoad(ctx, "user:1", load)
	require.NoError(t, err)
	require.Equal(t, "alice", got)
	require.NoError(t, c.InvalidateLocal(ctx, "user:1"))
	got, err = c.GetOrLoad(ctx, "user:1", load)
	require.NoError(t, err)
	require.Equal(t, "alice", got)
	require.Equal(t, 1, calls)
	_, err = c.GetOrLoad(ctx, "user:404", func(context.Context, string) (string, error) { return "", layercache.ErrNotFound })
	require.ErrorIs(t, err, layercache.ErrNotFound)
	require.NoError(t, c.InvalidateLocal(ctx, "user:404"))
	_, err = c.Get(ctx, "user:404")
	require.ErrorIs(t, err, layercache.ErrNotFound)
	require.NoError(t, c.Delete(ctx, "user:1"))
	_, err = c.Get(ctx, "user:1")
	require.ErrorIs(t, err, layercache.ErrMiss)
	require.NoError(t, c.Close())
	// Coordinator closure must neither purge Redis nor close the application client.
	require.NoError(t, client.Ping(ctx).Err())
	require.Len(t, server.Keys(), 1)
}

func TestParseSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response any
		want     error
	}{
		{"missing", []any{nil, int64(-2)}, layercache.ErrMiss},
		{"persistent", []any{"v", int64(-1)}, layercache.ErrInvalidTTL},
		{"zero", []any{"v", int64(0)}, layercache.ErrMiss},
		{"precision boundary", []any{"v", int64(1)}, layercache.ErrMiss},
		{"invalid negative", []any{"v", int64(-3)}, layercache.ErrInvalidTTL},
		{"overflow", []any{"v", int64(math.MaxInt64)}, layercache.ErrInvalidTTL},
		{"wrong shape", nil, layercache.ErrCorrupt},
		{"wrong length", []any{"v"}, layercache.ErrCorrupt},
		{"wrong PTTL", []any{"v", "100"}, layercache.ErrCorrupt},
		{"wrong value", []any{false, int64(100)}, layercache.ErrCorrupt},
	} {
		t.Run(tc.name, func(t *testing.T) { _, err := parseSnapshot(tc.response, time.Now()); require.ErrorIs(t, err, tc.want) })
	}
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		time.Sleep(20 * time.Millisecond)
		entry, err := parseSnapshot([]any{[]byte("v"), int64(100)}, started)
		require.NoError(t, err)
		require.Equal(t, 79*time.Millisecond, time.Until(entry.ExpiresAt))
		time.Sleep(79 * time.Millisecond)
		_, err = parseSnapshot([]any{"v", int64(100)}, started)
		require.ErrorIs(t, err, layercache.ErrMiss)
	})
	var client *redis.Client
	_, err := New(client)
	require.Error(t, err)
	_, err = New(nil)
	require.Error(t, err)
}

// The fake makes both request precision and response latency observable without
// relying on the real scheduler between two separate time.Now calls.
type delayedSetClient struct {
	Client
	ttl time.Duration
}

func (c *delayedSetClient) Process(_ context.Context, cmd redis.Cmder) error {
	c.ttl = time.Duration(cmd.Args()[4].(int64)) * time.Millisecond
	time.Sleep(20 * time.Millisecond)
	cmd.(*oneShotCmd).SetVal("OK")
	return nil
}

func TestWriteReceiptArithmetic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &delayedSetClient{}
		store, err := New(client)
		require.NoError(t, err)
		start := time.Now()
		deadline, err := store.Set(context.Background(), "key", nil, time.Second+999*time.Microsecond)
		require.NoError(t, err)
		require.Equal(t, time.Second, client.ttl)
		require.Equal(t, start.Add(999*time.Millisecond), deadline)
		require.Equal(t, 979*time.Millisecond, time.Until(deadline))
	})
}

// A cluster retry can expire after one shard replied. go-redis keeps that
// command's decoded value while setting the context error on every command.
type expiredPipelineRetry struct{}

func (expiredPipelineRetry) DialHook(next redis.DialHook) redis.DialHook          { return next }
func (expiredPipelineRetry) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }
func (expiredPipelineRetry) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if err := next(ctx, cmds[:1]); err != nil {
			return err
		}
		for _, cmd := range cmds {
			cmd.SetErr(context.DeadlineExceeded)
		}
		return context.DeadlineExceeded
	}
}

func TestGetManyKeepsConfirmedSnapshotOnRetryDeadline(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	store, err := New(client)
	require.NoError(t, err)
	for _, key := range []string{"replied", "unconfirmed"} {
		_, err := store.Set(t.Context(), key, []byte(key), time.Minute)
		require.NoError(t, err)
	}
	client.AddHook(expiredPipelineRetry{})
	entries, err := store.GetMany(t.Context(), []string{"replied", "unconfirmed"})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Len(t, entries, 1)
	require.Equal(t, []byte("replied"), entries["replied"].Data)
}

func TestTypedSetManyKeepsRedisAcknowledgementOnDeadline(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	store, err := New(client)
	require.NoError(t, err)
	view := layercache.NewTyped[string](newRedisIntegrationCache(t, store, "receipts"))
	require.NoError(t, client.Ping(t.Context()).Err())
	client.AddHook(expiredPipelineRetry{})
	keys, err := view.SetMany(t.Context(), map[string]string{"a": "A", "b": "B"}, time.Minute)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Len(t, keys, 1)
	require.Equal(t, []string{redisIntegrationKey("receipts", keys[0])}, server.Keys())
}

func TestTypedSetManyLostRedisReply(t *testing.T) {
	server := miniredis.RunT(t)
	const value = "applied-but-reply-lost"
	client, attempts := lostReplyClient(t, server.Addr(), value, 2)
	store, err := New(client)
	require.NoError(t, err)
	view := layercache.NewTyped[string](newRedisIntegrationCache(t, store, "batch"))
	keys, err := view.SetMany(t.Context(), map[string]string{"k": value}, time.Minute)
	require.ErrorIs(t, err, io.EOF)
	require.Empty(t, keys)
	require.EqualValues(t, 1, attempts.Load())
	got, err := view.Get(t.Context(), "k")
	require.NoError(t, err)
	require.Equal(t, value, got)
}

func TestConditionalAndBatchPipeline(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), ContextTimeoutEnabled: true, MaxRetries: -1})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	store, err := New(client)
	require.NoError(t, err)
	ctx := context.Background()
	_, stored, err := store.SetIf(ctx, "key", []byte("old"), time.Minute, layercache.SetIfAbsent)
	require.NoError(t, err)
	require.True(t, stored)
	_, stored, err = store.SetIf(ctx, "key", []byte("bad"), time.Minute, layercache.SetIfAbsent)
	require.NoError(t, err)
	require.False(t, stored)
	value, err := server.Get("key")
	require.NoError(t, err)
	require.Equal(t, "old", value)
	_, stored, err = store.SetIf(ctx, "key", []byte("new"), time.Minute, layercache.SetIfPresent)
	require.NoError(t, err)
	require.True(t, stored)
	_, stored, err = store.SetIf(ctx, "absent", nil, time.Minute, layercache.SetIfPresent)
	require.NoError(t, err)
	require.False(t, stored)
	deadlines, err := store.SetMany(ctx, map[string][]byte{"a": []byte("A"), "b": []byte("B")}, time.Minute)
	require.NoError(t, err)
	require.Len(t, deadlines, 2)
	entries, err := store.GetMany(ctx, []string{"a", "b", "missing"})
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.Equal(t, []byte("A"), entries["a"].Data)
	require.NoError(t, server.Set("persistent", "bad"))
	entries, err = store.GetMany(ctx, []string{"a", "persistent"})
	require.ErrorIs(t, err, layercache.ErrInvalidTTL)
	require.Contains(t, entries, "a")
}

func TestTypedBatchThroughRealAdapter(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), ContextTimeoutEnabled: true, MaxRetries: -1})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	remote, err := New(client)
	require.NoError(t, err)
	base, err := layercache.New(layercache.WithLocal(nil), layercache.WithStore(remote), layercache.WithNamespace("batch"), layercache.WithNotFoundTTL(time.Minute))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, base.Close()) })
	c := layercache.NewT[int, string](base)
	calls := 0
	load := func(_ context.Context, ids []int) (map[int]string, error) {
		calls++
		return map[int]string{1: "A", 2: "B"}, nil
	}
	for range 2 {
		got, err := c.MGet(context.Background(), "user", []int{3, 2, 1, 2}, load)
		require.NoError(t, err)
		require.Equal(t, map[int]string{1: "A", 2: "B"}, got)
	}
	require.Equal(t, 1, calls)
}

func TestLeaseOwnershipRenewalAndExpiry(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), ContextTimeoutEnabled: true, MaxRetries: -1})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	store, err := New(client)
	require.NoError(t, err)
	ctx := context.Background()
	_, ok, err := store.AcquireLease(ctx, "lease", "owner-a", time.Second)
	require.NoError(t, err)
	require.True(t, ok)
	_, ok, err = store.AcquireLease(ctx, "lease", "owner-b", time.Second)
	require.NoError(t, err)
	require.False(t, ok)
	server.FastForward(500 * time.Millisecond)
	_, ok, err = store.AcquireLease(ctx, "lease", "owner-a", time.Second)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, time.Second, server.TTL("lease"))
	server.FastForward(time.Second)
	_, ok, err = store.AcquireLease(ctx, "lease", "owner-b", time.Second)
	require.NoError(t, err)
	require.True(t, ok)
	owner, err := server.Get("lease")
	require.NoError(t, err)
	require.Equal(t, "owner-b", owner)
	_, _, err = store.AcquireLease(ctx, "lease", "", time.Second)
	require.ErrorIs(t, err, layercache.ErrInvalidOptions)
}

// Consume a successful conditional response and report EOF instead. With a
// retry-enabled client, an ordinary Cmd would retry NX and return 0 on attempt 2.
type lostReplyConn struct {
	net.Conn
	dropped  chan<- string
	script   string
	armed    atomic.Bool
	injected *atomic.Bool
	attempts *atomic.Int64
}

func (c *lostReplyConn) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte(c.script)) {
		c.attempts.Add(1)
		if c.injected.CompareAndSwap(false, true) {
			c.armed.Store(true)
		}
	}
	return c.Conn.Write(b)
}
func (c *lostReplyConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if c.armed.Swap(false) && err == nil && n > 0 {
		if c.dropped != nil {
			c.dropped <- string(b[:n])
		}
		_ = c.Conn.Close()
		return 0, io.EOF
	}
	return n, err
}
func lostReplyClient(t *testing.T, addr, script string, protocol int) (*redis.Client, *atomic.Int64) {
	t.Helper()
	var injected atomic.Bool
	attempts := new(atomic.Int64)
	client := redis.NewClient(&redis.Options{Addr: addr, Protocol: protocol, ContextTimeoutEnabled: true, MaxRetries: 3, MinRetryBackoff: time.Millisecond, MaxRetryBackoff: time.Millisecond, Dialer: func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &lostReplyConn{Conn: conn, injected: &injected, attempts: attempts, script: script}, nil
	}})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	return client, attempts
}

func TestLostConditionalReplyIsNotRetriedIntoRejection(t *testing.T) {
	server := miniredis.RunT(t)
	client, attempts := lostReplyClient(t, server.Addr(), conditionalScript, 2)
	remote, err := New(client)
	require.NoError(t, err)
	base, err := layercache.New(layercache.WithLocal(nil), layercache.WithStore(remote), layercache.WithNamespace("retry"), layercache.WithLoadTimeout(5*time.Second), layercache.WithRemoteTimeout(time.Second))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, base.Close()) })
	typed := layercache.NewTyped[string](base)
	entered, release := make(chan struct{}), make(chan struct{})
	old := make(chan error, 1)
	go func() {
		_, err := typed.GetOrLoad(context.Background(), "key", func(context.Context, string) (string, error) { close(entered); <-release; return "old", nil })
		old <- err
	}()
	<-entered
	setErr := base.Set(context.Background(), "key", layercache.Value("new"), layercache.SetNX(true))
	stored, readErr := server.Get("5:retry:key")
	close(release)
	oldErr := <-old
	require.EqualValues(t, 1, attempts.Load(), "[ablation:conditional_no_retry]")
	require.Error(t, setErr)
	require.NotErrorIs(t, setErr, layercache.ErrNotStored)
	require.NoError(t, readErr)
	require.Contains(t, stored, "new")
	require.ErrorIs(t, oldErr, layercache.ErrInvalidated)
	value, err := typed.Get(context.Background(), "key")
	require.NoError(t, err)
	require.Equal(t, "new", value)
	require.Equal(t, 3, client.Options().MaxRetries, "application client options must remain unchanged")
}

// Function adapters are valid Client implementations, including a typed nil.
type processFunc func(context.Context, redis.Cmder) error

func (f processFunc) Process(ctx context.Context, cmd redis.Cmder) error { return f(ctx, cmd) }

type processValue struct{ processFunc }

func TestNewRejectsTypedNilFunctionClient(t *testing.T) {
	var fn processFunc
	store, err := New(fn)
	require.Error(t, err, "a nil function client must fail construction rather than panic on first use")
	require.Nil(t, store)
}

func TestNewAcceptsFunctionAndValueClients(t *testing.T) {
	called := 0
	fn := processFunc(func(_ context.Context, cmd redis.Cmder) error {
		called++
		cmd.(*oneShotCmd).SetVal("OK")
		return nil
	})
	for _, client := range []Client{fn, processValue{fn}} {
		store, err := New(client)
		require.NoError(t, err)
		_, err = store.Set(context.Background(), "key", []byte("value"), time.Second)
		require.NoError(t, err)
	}
	require.Equal(t, 2, called)
}

func TestFlexibleRedisWinner(t *testing.T) {
	server := miniredis.RunT(t)
	server.SetTime(time.Now())
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	testFlexibleWinner(t, client, "winner-"+rand.Text())
}

// Both Redis topologies and the protocol emulator run this same two-cache
// race. PEXPIRETIME observes Redis's absolute millisecond deadline directly.
func testFlexibleWinner(t *testing.T, client redis.UniversalClient, namespace string) {
	for _, tc := range []struct {
		name        string
		negativeTTL time.Duration
		sourceErr   error
	}{
		{"positive", 0, nil},
		{"negative", time.Minute, layercache.ErrNotFound},
		{"delete", 0, layercache.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testSlowRefresh(t, client, namespace+"-"+tc.name, tc.negativeTTL, tc.sourceErr, "set")
		})
	}
	t.Run("set_many", func(t *testing.T) {
		testSlowRefresh(t, client, namespace+"-set-many", 0, nil, "set_many")
	})
	t.Run("touch", func(t *testing.T) {
		testSlowRefresh(t, client, namespace+"-touch", 0, nil, "touch")
	})
}

type observedCAS struct {
	*Store
	settled chan bool
}

func (s observedCAS) CompareAndSwap(ctx context.Context, key string, old, next []byte, ttl time.Duration) (time.Time, bool, error) {
	deadline, swapped, err := s.Store.CompareAndSwap(ctx, key, old, next, ttl)
	if old != nil {
		s.settled <- swapped
	}
	return deadline, swapped, err
}

func testSlowRefresh(t *testing.T, client redis.UniversalClient, namespace string, negativeTTL time.Duration, sourceErr error, mutation string) {
	store, err := New(client)
	require.NoError(t, err)
	observed := observedCAS{store, make(chan bool, 1)}
	a := layercache.NewTyped[string](newRedisIntegrationCache(t, observed, namespace, layercache.WithLocalTTL(time.Hour), layercache.WithNotFoundTTL(negativeTTL)))
	b := layercache.NewTyped[string](newRedisIntegrationCache(t, store, namespace))
	ctx := t.Context()
	const key = "ranking"
	physical := redisIntegrationKey(namespace, key)
	_, err = a.Flexible(ctx, key, 0, time.Hour, func(context.Context, string) (string, error) { return "old", nil })
	require.NoError(t, err)
	started, release := make(chan struct{}), make(chan struct{})
	value, err := a.Flexible(ctx, key, 0, time.Hour, func(task context.Context, _ string) (string, error) {
		close(started)
		select {
		case <-release:
			return "late", sourceErr
		case <-task.Done():
			return "", task.Err()
		}
	})
	require.NoError(t, err)
	require.Equal(t, "old", value)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("refresh never started")
	}
	want := "winner"
	switch mutation {
	case "set_many":
		keys, err := b.SetMany(ctx, map[string]string{key: "winner", "other": "value"}, 10*time.Minute)
		require.NoError(t, err)
		require.Equal(t, []string{"other", key}, keys)
	case "touch":
		want = "old"
		ok, err := b.Touch(ctx, key, 10*time.Minute)
		require.NoError(t, err)
		require.True(t, ok)
	default:
		require.NoError(t, b.Set(ctx, key, "winner", layercache.TTL(10*time.Minute)))
	}
	before, err := client.Get(ctx, physical).Bytes()
	require.NoError(t, err)
	deadline, err := client.Do(ctx, "PEXPIRETIME", physical).Int64()
	require.NoError(t, err)
	require.Positive(t, deadline)
	remaining, err := client.PTTL(ctx, physical).Result()
	require.NoError(t, err)
	require.Greater(t, remaining, 9*time.Minute)
	require.LessOrEqual(t, remaining, 10*time.Minute)
	close(release)
	select {
	case swapped := <-observed.settled:
		require.False(t, swapped, "the slow refresh must lose the comparison")
	case <-time.After(2 * time.Second):
		t.Fatal("refresh never submitted its CAS")
	}
	require.Eventually(t, func() bool {
		v, err := a.Get(ctx, key)
		return err == nil && v == want
	}, 2*time.Second, time.Millisecond)
	after, err := client.Get(ctx, physical).Bytes()
	require.NoError(t, err)
	require.Equal(t, before, after)
	finalDeadline, err := client.Do(ctx, "PEXPIRETIME", physical).Int64()
	require.NoError(t, err)
	require.Equal(t, deadline, finalDeadline)
}

func TestFlexibleLostRedisReply(t *testing.T) {
	testLostCASReply(t, miniredis.RunT(t).Addr(), 2)
}

func testLostCASReply(t *testing.T, addr string, protocol int) {
	client, attempts := lostReplyClient(t, addr, compareAndSwapScript, protocol)
	store, err := New(client)
	require.NoError(t, err)
	namespace := "lost-cas-" + rand.Text()
	key := redisIntegrationKey(namespace, "key")
	defer client.Del(context.Background(), key)
	local := ecache.New[string, layercache.Entry](ecache.WithMaxKeys(8))
	view := layercache.NewTyped[string](newRedisIntegrationCache(t, store, namespace, layercache.WithLocal(local)))
	_, err = view.Flexible(t.Context(), "key", time.Second, time.Minute, func(context.Context, string) (string, error) { return "applied", nil })
	// RESP3 may surface the bounded operation timeout after losing the reply.
	require.True(t, errors.Is(err, io.EOF) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, net.ErrClosed), "lost response: %v", err)
	require.NotErrorIs(t, err, layercache.ErrNotStored)
	require.EqualValues(t, 1, attempts.Load())
	_, found := local.Get(key)
	require.False(t, found)
	value, err := view.Get(t.Context(), "key")
	require.NoError(t, err)
	require.Equal(t, "applied", value)
}
