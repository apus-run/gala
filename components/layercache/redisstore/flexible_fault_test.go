package redisstore

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apus-run/gala/components/layercache"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// Hold A's loader across a real primary crash. B seeds A's snapshot, then
// publishes the newer record. The caller waits for replication and election
// before invoking the returned verification.
func holdFlexibleRefresh(t *testing.T, ctx context.Context, fleet *faultFleet, cluster *redis.ClusterClient, protocol int, namespace, tag, replica, write string, loseReply bool) func() {
	t.Helper()
	writer, err := New(cluster)
	require.NoError(t, err)
	b := layercache.NewTyped[string](newRedisIntegrationCache(t, writer, namespace))
	key := tag + ":flexible:" + write
	reader := cluster
	var attempts atomic.Int64
	var injected atomic.Bool
	dropped := make(chan string, 1)
	if loseReply {
		key += ":lost-reply"
		opts := *cluster.Options()
		opts.MaxRetries = 3
		opts.Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := fleet.dial(ctx, network, addr)
			if err != nil || fleet.hosts[addr] != fleet.hosts[replica] {
				return conn, err
			}
			return &lostReplyConn{Conn: conn, script: compareAndSwapScript, attempts: &attempts, injected: &injected, dropped: dropped}, nil
		}
		reader = redis.NewClusterClient(&opts)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
	}
	store, err := New(reader)
	require.NoError(t, err)
	failed := make(chan error, 1)
	observed := observedCAS{store, make(chan bool, 1)}
	a := layercache.NewTyped[string](newRedisIntegrationCache(t, observed, namespace,
		layercache.WithLocalTTL(time.Hour), layercache.WithLoadTimeout(time.Minute),
		layercache.WithErrorHandler(func(err error) { failed <- err })))
	_, err = b.Flexible(ctx, key, 0, time.Hour, func(context.Context, string) (string, error) { return "old", nil })
	require.NoError(t, err)
	started, release := make(chan struct{}), make(chan struct{})
	got, err := a.Flexible(ctx, key, 0, time.Hour, func(task context.Context, _ string) (string, error) {
		close(started)
		select {
		case <-release:
			return "late", nil
		case <-task.Done():
			return "", task.Err()
		}
	})
	require.NoError(t, err)
	require.Equal(t, "old", got)
	waitFaultSignal(t, ctx, started)
	want := "winner"
	switch write {
	case "touch":
		want = "old"
		ok, err := b.Touch(ctx, key, 10*time.Minute)
		require.NoError(t, err)
		require.True(t, ok)
	case "set_many":
		keys, err := b.SetMany(ctx, map[string]string{key: want, key + ":peer": "peer"}, 10*time.Minute)
		require.NoError(t, err)
		require.Equal(t, []string{key, key + ":peer"}, keys)
	case "set":
		require.NoError(t, b.Set(ctx, key, want, layercache.TTL(10*time.Minute)))
	default:
		t.Fatalf("unknown winner operation %q", write)
	}

	physical := redisIntegrationKey(namespace, key)
	packet, err := cluster.Get(ctx, physical).Bytes()
	require.NoError(t, err)
	deadline, err := cluster.Do(ctx, "PEXPIRETIME", physical).Int64()
	require.NoError(t, err)
	require.Greater(t, time.Until(time.UnixMilli(deadline)), 9*time.Minute)

	return func() {
		t.Helper()
		owner := fleet.direct(t, replica, protocol)
		checkWinner := func() {
			t.Helper()
			raw, err := owner.Get(ctx, physical).Bytes()
			require.NoError(t, err)
			require.Equal(t, packet, raw)
			expiry, err := owner.Do(ctx, "PEXPIRETIME", physical).Int64()
			require.NoError(t, err)
			require.Equal(t, deadline, expiry)
		}
		checkWinner()
		reader.ReloadState(ctx)
		require.Eventually(t, func() bool {
			return reader.Get(ctx, physical).Err() == nil
		}, 5*time.Second, 50*time.Millisecond)
		close(release)
		select {
		case swapped := <-observed.settled:
			require.False(t, swapped)
		case <-time.After(5 * time.Second):
			t.Fatal("slow refresh did not submit its CAS")
		}
		if loseReply {
			select {
			case reply := <-dropped:
				require.Equal(t, ":0", strings.TrimSpace(reply), "drop the promoted primary's actual CAS rejection")
			case <-time.After(5 * time.Second):
				t.Fatal("promoted primary CAS response was not intercepted")
			}
			select {
			case err := <-failed:
				require.Error(t, err)
				require.NotErrorIs(t, err, layercache.ErrNotStored)
			case <-time.After(5 * time.Second):
				t.Fatal("lost CAS reply did not reach error handler")
			}
		}
		require.Eventually(t, func() bool {
			v, err := a.Get(ctx, key)
			return err == nil && v == want
		}, 5*time.Second, 10*time.Millisecond)
		require.NoError(t, a.Close())
		if loseReply {
			require.EqualValues(t, 1, attempts.Load())
		} else {
			require.Empty(t, failed)
		}
		checkWinner()
		t.Logf("promoted=%s write=%s lost_reply=%t winner bytes and PEXPIRETIME=%d preserved", replica, write, loseReply, deadline)
	}
}
