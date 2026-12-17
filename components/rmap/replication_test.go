package rmap

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func joinTestMap(t *testing.T, client *redis.Client, name string) *Map {
	t.Helper()
	m, err := Join(t.Context(), name, client)
	require.NoError(t, err)
	t.Cleanup(func() { cleanup(t, m) })
	return m
}

func TestConditionalResetRejectsMalformedPairs(t *testing.T) {
	ctx := t.Context()
	rdb := redisClient(t)
	m := joinTestMap(t, rdb, "reset-guards")
	for _, tc := range []struct{ keys, values []string }{
		{[]string{"balance"}, nil},
		{nil, []string{"7"}},
		{[]string{"balance", "version"}, []string{"7"}},
		{[]string{""}, []string{"7"}},
		{[]string{"bad=key"}, []string{"7"}},
	} {
		_, err := m.SetAndWait(ctx, "balance", "7")
		require.NoError(t, err)
		reset, err := m.TestAndReset(ctx, tc.keys, tc.values)
		if err == nil || reset {
			t.Errorf("keys=%q tests=%q: reset=%t err=%v", tc.keys, tc.values, reset, err)
		}
		v, err := rdb.HGet(ctx, m.hashkey, "balance").Result()
		if err != nil || v != "7" {
			t.Errorf("lost balance on invalid condition: %q, %v", v, err)
		}
	}
}

func TestUniqueWithinEachAppend(t *testing.T) {
	m := joinTestMap(t, redisClient(t), "batch-unique")
	ctx := t.Context()
	values, ok := m.GetValues("roles")
	require.False(t, ok)
	require.Nil(t, values)
	values, err := m.AppendUniqueValues(ctx, "roles", "reader", "reader", "editor")
	require.NoError(t, err)
	require.Equal(t, []string{"reader", "editor"}, values)
	values, err = m.AppendUniqueValues(ctx, "roles", "editor", "owner", "owner")
	require.NoError(t, err)
	want := []string{"reader", "editor", "owner"}
	require.Equal(t, want, values)
	require.Eventually(t, func() bool { v, ok := m.GetValues("roles"); return ok && slices.Equal(v, want) }, wf, tck)
	values, _ = m.GetValues("roles")
	values[0] = "changed"
	got, _ := m.GetValues("roles")
	require.Equal(t, want, got)
}

func TestConcurrentClaimsAcrossReplicas(t *testing.T) {
	ctx := t.Context()
	a := joinTestMap(t, redisClient(t), "concurrent-claims")
	b := joinTestMap(t, redisClient(t), "concurrent-claims")
	replicas := []*Map{a, b}
	var wg sync.WaitGroup
	var winners atomic.Int32
	var owner string
	start := make(chan struct{})
	for i := range 32 {
		wg.Go(func() {
			<-start
			worker := fmt.Sprintf("worker-%d", i)
			won, err := replicas[i%2].SetIfNotExists(ctx, "order-42", worker)
			if err != nil {
				t.Error(err)
				return
			}
			if won && winners.Add(1) == 1 {
				owner = worker
			}
		})
	}
	close(start)
	wg.Wait()
	require.EqualValues(t, 1, winners.Load())
	for _, m := range replicas {
		require.Eventually(t, func() bool { v, ok := m.Get("order-42"); return ok && v == owner }, wf, tck)
	}
}

func TestConditionalWritesAndMissingKeys(t *testing.T) {
	m := joinTestMap(t, redisClient(t), "write-guards")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ok, err := m.SetIfNotExists(ctx, "", "x")
	require.Error(t, err)
	require.False(t, ok)
	prev, err := m.TestAndSet(ctx, "absent", "old", "new")
	require.NoError(t, err)
	require.Empty(t, prev)
	_, err = m.TestAndSet(ctx, "bad=key", "a", "b")
	require.Error(t, err)
	prev, err = m.Delete(ctx, "missing")
	require.NoError(t, err)
	require.Empty(t, prev)
	_, err = m.Set(ctx, "balance", "invalid")
	require.NoError(t, err)
	_, err = m.Inc(ctx, "balance", 1)
	require.Error(t, err)
	m.Close()
	ok, err = m.TestAndReset(ctx, []string{"balance"}, []string{"invalid"})
	require.Error(t, err)
	require.False(t, ok)
}

func TestFailedSnapshotReleasesSubscription(t *testing.T) {
	rdb := redisClient(t)
	ctx := t.Context()
	name := "snapshot-wrong-type"
	key := "map:" + name + ":content"
	channel := "map:" + name + ":updates"
	require.NoError(t, rdb.Set(ctx, key, "unexpected", time.Minute).Err())
	defer rdb.Del(ctx, key)
	m, err := Join(ctx, name, rdb)
	require.ErrorContains(t, err, "initial content")
	require.Nil(t, m)
	require.Eventually(t, func() bool {
		subs, err := rdb.PubSubNumSub(ctx, channel).Result()
		return err == nil && subs[channel] == 0
	}, wf, tck)
}

func TestReconnectReplacesStaleSnapshot(t *testing.T) {
	rdb := redisClient(t)
	m := joinTestMap(t, rdb, "refresh-after-disconnect")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := m.SetAndWait(ctx, "deleted", "old")
	require.NoError(t, err)
	// Simulate writes whose notifications were missed, without racing a reconnect.
	require.NoError(t, rdb.HDel(ctx, m.hashkey, "deleted").Err())
	require.NoError(t, rdb.HSet(ctx, m.hashkey, "added", "new").Err())
	require.Equal(t, map[string]string{"deleted": "old"}, m.Map())
	require.NoError(t, m.sub.Close())
	require.Eventually(t, func() bool {
		state := m.Map()
		return len(state) == 1 && state["added"] == "new"
	}, 3*time.Second, tck)
	_, err = m.SetAndWait(ctx, "added", "newer")
	require.NoError(t, err)
	require.Equal(t, map[string]string{"added": "newer"}, m.Map())
}

// Close only connections owned by this test client. go-redis reconnects the
// PubSub transport without closing the application-facing message channel.
func TestTransportReconnectWakesSnapshotWaiter(t *testing.T) {
	settings := redisClient(t).Options()
	opts := redis.Options{Addr: settings.Addr, Password: settings.Password}
	var mu sync.Mutex
	var conns []net.Conn
	dial := new(net.Dialer).DialContext
	opts.Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err == nil {
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
		}
		return conn, err
	}
	rdb := redis.NewClient(&opts)
	t.Cleanup(func() { _ = rdb.Close() })
	m := joinTestMap(t, rdb, "transport-reconnect")
	events := m.Subscribe()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// Reproduce a successful Redis write whose Pub/Sub notification was lost.
	silent := redis.NewScript(`redis.call("HSET",KEYS[1],ARGV[1],ARGV[2]); return false`)
	require.NoError(t, silent.Load(ctx, rdb).Err())
	m.scripts = maps.Clone(mapScripts)
	m.scripts["set"] = silent
	finished := make(chan error, 1)
	go func() { _, err := m.SetAndWait(ctx, "order", "paid"); finished <- err }()
	require.Eventually(t, func() bool { return rdb.HGet(ctx, m.hashkey, "order").Val() == "paid" }, time.Second, tck)
	require.Empty(t, m.Map())
	mu.Lock()
	active := slices.Clone(conns)
	mu.Unlock()
	require.NotEmpty(t, active)
	for _, conn := range active {
		_ = conn.Close()
	}
	select {
	case kind := <-events:
		require.Equal(t, EventChange, kind)
	case <-ctx.Done():
		t.Fatal("resubscription did not publish refreshed content")
	}
	require.NoError(t, <-finished)
	require.Equal(t, "paid", m.Map()["order"])
}
