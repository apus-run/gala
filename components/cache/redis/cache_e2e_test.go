//go:build e2e

package redis_test

import (
	"context"
	"crypto/rand"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/apus-run/gala/components/cache/internal/errs"
	r "github.com/apus-run/gala/components/cache/redis"
)

func TestRedisRoundTrip(t *testing.T) {
	addr := os.Getenv("GALA_CACHE_REDIS_ADDR")
	if addr == "" {
		addr = "localhost:6379"
	}
	client := redis.NewClient(&redis.Options{Addr: addr})
	defer client.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c := r.New(client)
	key := "gala-cache-test:" + rand.Text()
	other := key + ":raw"
	require.NoError(t, c.Set(ctx, key, "foo", time.Minute))
	raw, err := client.Get(ctx, key).Result()
	require.NoError(t, err)
	require.Equal(t, "foo", raw)
	ttl, err := client.PTTL(ctx, key).Result()
	require.NoError(t, err)
	require.Positive(t, ttl)

	require.NoError(t, client.Set(ctx, other, "bar", time.Minute).Err())
	got := c.GetAny(ctx, other)
	require.NoError(t, got.Error)
	require.Equal(t, "bar", got.Value)

	expired, stop := context.WithTimeout(ctx, 0)
	defer stop()
	_, err = c.Deletes(expired, key, other)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	deleted, err := c.Deletes(ctx, key, other, key+":absent")
	require.NoError(t, err)
	require.EqualValues(t, 2, deleted)
	require.ErrorIs(t, c.GetAny(ctx, key).Error, errs.ErrKeyNotExist)
	deleted, err = c.Deletes(ctx, key, other)
	require.NoError(t, err)
	require.Zero(t, deleted)
}
