package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/apus-run/gala/components/rdb"
	"github.com/apus-run/gala/components/rdb/script"
)

// TestRedis runs the same scenarios against a disposable, socket-only Redis.
func TestRedis(t *testing.T) {
	if os.Getenv("GALA_RDB_REAL") != "1" {
		t.Skip("set GALA_RDB_REAL=1 with redis-server on PATH")
	}
	dir := t.TempDir()
	socket := filepath.Join(dir, "r.sock")
	acl := filepath.Join(dir, "users.acl")
	deployPassword, runPassword := rand.Text(), rand.Text()
	users := fmt.Sprintf("user default off\n"+
		"user deploy reset on >%s +ping +script|load\n"+
		"user runtime reset on >%s ~demo:* +ping +evalsha +zadd +zremrangebyrank +zrangebyscore +zrem +hget +hset\n",
		deployPassword, runPassword)
	require.NoError(t, os.WriteFile(acl, []byte(users), 0o600))

	cmd := exec.Command("redis-server", "--port", "0", "--unixsocket", socket, "--unixsocketperm", "700",
		"--dir", dir, "--aclfile", acl, "--save", "", "--appendonly", "no", "--daemonize", "no", "--loglevel", "warning")
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	require.Eventually(t, func() bool {
		_, err := os.Stat(socket)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)

	login := func(user, password string) *rdb.Options {
		opt := options(socket)
		opt.Network, opt.Username, opt.Password = "unix", user, password
		return opt
	}
	deploy := connect(t, login("deploy", deployPassword))
	runtime := connect(t, login("runtime", runPassword))

	t.Run("Permissions", func(t *testing.T) {
		ctx := t.Context()
		s, err := script.LoadFS(files, reserve)
		require.NoError(t, err)
		sc, ok := s.Lookup(reserve)
		require.True(t, ok)
		key := []string{"demo:cold"}
		require.ErrorContains(t, sc.EvalSha(ctx, runtime.DB(ctx), key, "A", 1).Err(), "NOSCRIPT")
		require.ErrorContains(t, sc.Eval(ctx, runtime.DB(ctx), key, "A", 1).Err(), "NOPERM")
		_, err = prepare(ctx, runtime, s, reserve)
		require.ErrorContains(t, err, "NOPERM")
		_, err = prepare(ctx, deploy, s, reserve)
		require.NoError(t, err)
		require.ErrorContains(t, sc.EvalSha(ctx, deploy.DB(ctx), key, "A", 1).Err(), "NOPERM")
		require.ErrorContains(t, sc.EvalSha(ctx, runtime.DB(ctx), []string{"other:key"}, "A", 1).Err(), "NOPERM")
		got, err := sc.EvalSha(ctx, runtime.DB(ctx), key, "A", 1).Text()
		require.NoError(t, err)
		require.Equal(t, "insufficient", got)
	})

	t.Run("LostReply", func(t *testing.T) {
		ctx, db := t.Context(), runtime.DB(t.Context())
		key := []string{"demo:disconnect"}
		require.NoError(t, db.HSet(ctx, key[0], "available", 2).Err())
		s, err := script.LoadFS(files, reserve)
		require.NoError(t, err)
		book, err := prepare(ctx, deploy, s, reserve)
		require.NoError(t, err)

		opt := login("runtime", runPassword)
		var drop atomic.Bool
		opt.Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := new(net.Dialer).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &disconnect{c, &drop}, nil
		}
		first := connect(t, opt)
		drop.Store(true) // Authentication and PING have already completed.
		err = book.EvalSha(ctx, first.DB(ctx), key, "A", 1).Err()
		require.True(t, errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed), "unexpected write result: %v", err)
		require.False(t, drop.Load(), "the connection did not receive the write reply")
		charged, err := db.HGet(ctx, key[0], "order:A").Int()
		require.NoError(t, err)
		require.Equal(t, 1, charged)

		// A different connection can retry the same order without charging twice.
		got, err := book.EvalSha(ctx, db, key, "A", 1).Text()
		require.NoError(t, err)
		require.Equal(t, "duplicate", got)
		left, err := db.HGet(ctx, key[0], "available").Int()
		require.NoError(t, err)
		require.Equal(t, 1, left)
	})

	t.Run("QueueCapacity", func(t *testing.T) {
		ctx, db := t.Context(), runtime.DB(t.Context())
		key := "demo:capacity"
		s, err := script.LoadFS(files, enqueue)
		require.NoError(t, err)
		push, err := prepare(ctx, deploy, s, enqueue)
		require.NoError(t, err)
		// Fill the queue in one command, then add an earlier wake-up.
		items := make([]redis.Z, 65536)
		for i := range items {
			items[i] = redis.Z{Score: float64(i + 1), Member: fmt.Sprint(i + 1)}
		}
		require.NoError(t, db.ZAdd(ctx, key, items...).Err())
		require.NoError(t, push.EvalSha(ctx, db, []string{key}, 0, "now").Err())
		head, err := db.ZRangeByScore(ctx, key, &redis.ZRangeBy{Min: "-inf", Max: "0"}).Result()
		require.NoError(t, err)
		require.Equal(t, []string{"now"}, head)
		tail, err := db.ZRangeByScore(ctx, key, &redis.ZRangeBy{Min: "65535", Max: "+inf"}).Result()
		require.NoError(t, err)
		require.Equal(t, []string{"65535"}, tail)
	})
	exercise(t, deploy, runtime)
}

type disconnect struct {
	net.Conn
	drop *atomic.Bool
}

func (c *disconnect) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.drop.Swap(false) {
		_ = c.Close()
		return 0, io.ErrUnexpectedEOF
	}
	return n, err
}
