package rmap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/apus-run/gala/components/rdb/script"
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

func (m *Map) useHook(t *testing.T, h commandHook) {
	t.Helper()
	m.rdb = redisWithHook(t, h)
	m.writes = script.NoRetry(m.rdb)
}

func TestJoinRejectsWrongDigest(t *testing.T) {
	original := mapScripts["append"].Hash()
	client := redisWithHook(t, func(_ context.Context, cmd redis.Cmder) error {
		require.Equal(t, "script", cmd.Name())
		cmd.(*redis.StringCmd).SetVal(mapScripts["reset"].Hash())
		return nil
	})
	m, err := Join(t.Context(), "bad-digest", client)
	require.ErrorIs(t, err, script.ErrDigest)
	require.Nil(t, m)
	require.Equal(t, original, mapScripts["append"].Hash())
}

// A business classification around a miss must survive without triggering I/O.
type permissionDenied struct{ cause error }

func (e *permissionDenied) Error() string      { return "permission denied: " + e.cause.Error() }
func (e *permissionDenied) Unwrap() error      { return e.cause }
func (*permissionDenied) Is(target error) bool { return target == fs.ErrPermission }

// An Unwrap-only error can carry business policy, just like workflows.Fatal.
type wrappedMiss struct{ error }

func (e *wrappedMiss) Unwrap() error { return e.error }

func TestMutationRecovery(t *testing.T) {
	hash := mapScripts["incr"].Hash()
	for _, tc := range []struct {
		name      string
		failure   error
		want      error
		reload    bool
		badDigest bool
	}{
		{"cache miss", redis.ErrNoScript, script.ErrNoScript, true, false},
		{"direct diagnostic", script.ErrNoScript, script.ErrNoScript, true, false},
		{"wrapped miss", fmt.Errorf("trace: %w", redis.ErrNoScript), script.ErrNoScript, false, false},
		{"joined miss", errors.Join(redis.ErrNoScript, nil), script.ErrNoScript, false, false},
		{"nested trace", fmt.Errorf("trace: %w", errors.Join(redis.ErrNoScript, nil)), script.ErrNoScript, false, false},
		{"plain business wrapper", &wrappedMiss{redis.ErrNoScript}, script.ErrNoScript, false, false},
		{"wrapped diagnostic", fmt.Errorf("trace: %w", script.ErrNoScript), script.ErrNoScript, false, false},
		{"joined diagnostic", errors.Join(script.ErrNoScript, nil), script.ErrNoScript, false, false},
		{"permission", &permissionDenied{redis.ErrNoScript}, fs.ErrPermission, false, false},
		{"wrapped permission", fmt.Errorf("trace: %w", &permissionDenied{redis.ErrNoScript}), fs.ErrPermission, false, false},
		{"network wrapper", &net.OpError{Op: "read", Net: "tcp", Err: redis.ErrNoScript}, script.ErrNoScript, false, false},
		{"mixed EOF", errors.Join(redis.ErrNoScript, io.EOF), io.EOF, false, false},
		{"wrapped timeout", fmt.Errorf("trace: %w", errors.Join(context.DeadlineExceeded, redis.ErrNoScript)), context.DeadlineExceeded, false, false},
		{"typed nil", errors.Join(redis.ErrNoScript, (*net.OpError)(nil)), script.ErrNoScript, false, false},
		{"invalid receipt", redis.ErrNoScript, script.ErrNoScript, true, true},
		{"lost response", io.EOF, io.EOF, false, false},
		{"timeout", context.DeadlineExceeded, context.DeadlineExceeded, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes, loads int
			m := &Map{scripts: mapScripts}
			m.useHook(t, func(_ context.Context, cmd redis.Cmder) error {
				if cmd.Name() == "script" {
					loads++
					require.Equal(t, "load", cmd.Args()[1])
					require.Equal(t, hash, redis.NewScript(cmd.Args()[2].(string)).Hash())
					if !tc.badDigest {
						cmd.(*redis.StringCmd).SetVal(hash)
					}
					return nil
				}
				require.Equal(t, "evalsha", cmd.Name())
				require.True(t, cmd.NoRetry())
				require.Equal(t, hash, cmd.Args()[1])
				writes++
				if writes == 1 {
					return tc.failure
				}
				cmd.(interface{ SetVal(any) }).SetVal("1")
				return nil
			})
			_, err := m.Inc(t.Context(), "count", 1)
			require.ErrorIs(t, err, tc.want)
			require.NotErrorIs(t, err, redis.ErrNoScript)
			require.Equal(t, 1, writes)
			if !tc.reload {
				require.Zero(t, loads)
				return
			}
			require.Equal(t, 1, loads)
			if tc.badDigest {
				require.ErrorIs(t, err, script.ErrDigest)
				return
			}
			// A separate mutation may use the freshly loaded script.
			n, err := m.Inc(t.Context(), "another", 1)
			require.NoError(t, err)
			require.Equal(t, 1, n)
			require.Equal(t, 2, writes)
			require.Equal(t, 1, loads)
		})
	}
}

func TestMutationSkipsReload(t *testing.T) {
	for _, mode := range []string{"canceled", "has result"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			m := &Map{scripts: mapScripts}
			var calls int
			m.useHook(t, func(_ context.Context, cmd redis.Cmder) error {
				calls++
				require.Equal(t, "evalsha", cmd.Name())
				if mode == "canceled" {
					cancel()
				} else {
					cmd.(interface{ SetVal(any) }).SetVal("1")
				}
				return redis.ErrNoScript
			})
			_, err := m.Inc(ctx, "count", 1)
			require.ErrorIs(t, err, script.ErrNoScript)
			require.NotErrorIs(t, err, context.Canceled, "the canceled context must not start a refresh")
			require.Equal(t, 1, calls)
		})
	}
}

// The command completed before the hook's secondary operation failed.
type afterIncrement struct{ commandHook }

func (afterIncrement) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if err == nil && cmd.Name() == "evalsha" && cmd.Args()[1] == mapScripts["incr"].Hash() {
			return redis.ErrNoScript
		}
		return err
	}
}

func TestIncrementPostWriteFailure(t *testing.T) {
	ctx, c := t.Context(), redisClient(t)
	c.AddHook(afterIncrement{})
	m, err := Join(ctx, t.Name(), c)
	require.NoError(t, err)
	defer cleanup(t, m)
	_, err = m.Inc(ctx, "items", 1)
	require.ErrorIs(t, err, script.ErrNoScript)
	require.NotErrorIs(t, err, redis.ErrNoScript)
	got, err := c.HGet(ctx, m.hashkey, "items").Int()
	require.NoError(t, err)
	require.Equal(t, 1, got)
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
				// Preload checks the reply before opening the subscription.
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
			m := &Map{done: make(chan struct{}), scripts: mapScripts}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			m.useHook(t, func(_ context.Context, cmd redis.Cmder) error {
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
	m := &Map{scripts: mapScripts}
	m.useHook(t, func(_ context.Context, cmd redis.Cmder) error {
		if cmd.Args()[1] == mapScripts["incr"].Hash() {
			cmd.(interface{ SetVal(any) }).SetVal("not-an-integer")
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
	m.useHook(t, func(context.Context, redis.Cmder) error {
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
