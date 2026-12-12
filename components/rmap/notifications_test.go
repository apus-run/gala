package rmap

import (
	"context"
	"encoding/binary"
	"testing"
	"testing/synctest"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func updatePayload(op string, fields ...string) string {
	data := []byte(op + ":")
	for _, field := range fields {
		data = binary.LittleEndian.AppendUint32(data, uint32(len(field)))
		data = append(data, field...)
	}
	return string(data)
}

// Control the incoming stream without relying on network timing. A closed
// subscription also exercises shutdown after the transport has gone away.
func disconnectedMap(t *testing.T) *Map {
	t.Helper()
	client := redis.NewClient(&redis.Options{})
	sub := client.Subscribe(t.Context())
	require.NoError(t, sub.Close())
	require.NoError(t, client.Close())
	return &Map{content: make(map[string]string), sub: sub}
}

func TestSubscriptionLifecycle(t *testing.T) {
	m := disconnectedMap(t)
	synctest.Test(t, func(t *testing.T) {
		m.done = make(chan struct{})
		messages := make(chan any)
		m.msgch = messages
		m.wait.Add(1)
		go m.run()
		defer m.Close()
		fast, slow := m.Subscribe(), m.Subscribe()
		send := func(payload string) {
			messages <- &redis.Message{Payload: payload}
			synctest.Wait()
		}
		for _, bad := range []string{"broken", "unknown:field", "del:\x01", "set:\xff\xff\xff\xff", updatePayload("set", "key")} {
			send(bad)
			require.Empty(t, m.Map())
			require.Zero(t, len(fast), "unexpected event for %q", bad)
		}
		send(updatePayload("set", "城市", "上海:浦东"))
		require.Equal(t, EventChange, <-fast)
		require.Equal(t, map[string]string{"城市": "上海:浦东"}, m.Map())
		send(updatePayload("del", "城市"))
		require.Equal(t, EventDelete, <-fast)
		require.Empty(t, m.Map())
		require.Equal(t, 1, len(slow), "coalesce notifications to slow readers")
		m.Unsubscribe(slow)
		m.Unsubscribe(slow)
		require.Equal(t, EventChange, <-slow)
		_, open := <-slow
		require.False(t, open)
		send("reset:*")
		require.Equal(t, EventReset, <-fast)
		m.Close()
		_, open = <-fast
		require.False(t, open)
		require.Nil(t, m.Subscribe())
		m.Unsubscribe(fast)
	})
}

func TestWaitersMatchKeyAndValue(t *testing.T) {
	m := disconnectedMap(t)
	m.setScript = luaSet
	m.rdb = redisWithHook(t, func(context.Context, redis.Cmder) error { return redis.Nil })
	synctest.Test(t, func(t *testing.T) {
		m.done = make(chan struct{})
		messages := make(chan any)
		m.msgch = messages
		m.wait.Add(1)
		go m.run()
		defer m.Close()
		results := make(chan error, 2)
		for range 2 {
			go func() { _, err := m.SetAndWait(t.Context(), "order", "paid"); results <- err }()
		}
		synctest.Wait()
		messages <- &redis.Message{Payload: updatePayload("set", "another", "paid")}
		messages <- &redis.Message{Payload: updatePayload("set", "order", "open")}
		synctest.Wait()
		require.Zero(t, len(results))
		messages <- &redis.Message{Payload: updatePayload("set", "order", "paid")}
		for range 2 {
			require.NoError(t, <-results)
		}
		messages <- &redis.Message{Payload: updatePayload("set", "order", "paid")}
		synctest.Wait()
		require.Empty(t, m.waiters)
	})
}
