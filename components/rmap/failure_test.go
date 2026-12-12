package rmap

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// Use the client's hook API to control the result of a single Redis command.
type commandHook func(context.Context, redis.Cmder) error

func (h commandHook) DialHook(next redis.DialHook) redis.DialHook     { return next }
func (h commandHook) ProcessHook(redis.ProcessHook) redis.ProcessHook { return redis.ProcessHook(h) }
func (h commandHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func redisWithHook(t *testing.T, h commandHook) *redis.Client {
	t.Helper()
	c := redis.NewClient(&redis.Options{
		MaxRetries: -1, DialerRetries: 1,
		Dialer: func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("dial refused") },
	})
	c.AddHook(h)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestJoinRejectsUnavailableRedis(t *testing.T) {
	failure := errors.New("script load refused")
	for _, tc := range []struct {
		name      string
		loadError error
		want      string
	}{
		{"load", failure, "failed to load Lua scripts"},
		{"subscribe", nil, "failed to join"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rdb := redisWithHook(t, func(_ context.Context, cmd redis.Cmder) error {
				require.Equal(t, "script", cmd.Name())
				// Script.Load caches Redis's response on the shared Script.
				if tc.loadError == nil {
					cmd.(*redis.StringCmd).SetVal(redis.NewScript(cmd.Args()[2].(string)).Hash())
				}
				return tc.loadError
			})
			m, err := Join(t.Context(), "startup", rdb)
			require.Nil(t, m)
			require.ErrorContains(t, err, tc.want)
			if tc.loadError != nil {
				require.ErrorIs(t, err, failure)
			}
		})
	}
}

func TestInterruptedSetAndWait(t *testing.T) {
	for _, mode := range []string{"stopped", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			m := &Map{done: make(chan struct{}), setScript: luaSet}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			m.rdb = redisWithHook(t, func(_ context.Context, cmd redis.Cmder) error {
				require.Equal(t, "evalsha", cmd.Name())
				switch mode {
				case "stopped":
					m.Close()
				case "canceled":
					cancel()
				}
				return redis.Nil
			})
			_, err := m.SetAndWait(ctx, "order", "new")
			switch mode {
			case "stopped":
				require.ErrorContains(t, err, "stopped")
			case "canceled":
				require.ErrorIs(t, err, context.Canceled)
			}
			require.Empty(t, m.waiters)
		})
	}
}

func TestUnexpectedScriptResults(t *testing.T) {
	m := &Map{incrScript: luaIncr, appendScript: luaAppend, appendUniqueScript: luaAppendUnique}
	m.rdb = redisWithHook(t, func(_ context.Context, cmd redis.Cmder) error {
		if cmd.Args()[1] == luaIncr.Hash() {
			cmd.(*redis.Cmd).SetVal("not-an-integer")
			return nil
		}
		return redis.Nil
	})
	_, err := m.Inc(t.Context(), "units", 1)
	require.ErrorContains(t, err, "units")
	for _, appendItems := range []func(context.Context, string, ...string) ([]string, error){m.AppendValues, m.AppendUniqueValues} {
		v, err := appendItems(t.Context(), "tags", "a")
		require.NoError(t, err)
		require.Nil(t, v)
	}
}

func TestCloseInterruptsReconnectBackoff(t *testing.T) {
	m := disconnectedMap(t)
	var attempts atomic.Int32
	m.appendScript = luaAppend
	m.rdb = redisWithHook(t, func(context.Context, redis.Cmder) error {
		attempts.Add(1)
		return errors.New("service unavailable")
	})
	synctest.Test(t, func(t *testing.T) {
		lost := make(chan any)
		close(lost)
		m.msgch = lost
		m.done = make(chan struct{})
		m.wait.Add(1)
		go m.run()
		synctest.Wait()
		require.EqualValues(t, 1, attempts.Load())
		time.Sleep(7 * time.Second)
		synctest.Wait()
		require.Greater(t, attempts.Load(), int32(1))
		now := time.Now()
		m.Close()
		require.Equal(t, now, time.Now())
		require.False(t, m.reconnect())
	})
}
