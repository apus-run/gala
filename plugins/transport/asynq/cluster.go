package asynq

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
)

// RedisClusterConnOpt can be shared by WithRedisConnOpt, asynq.NewClient
// and asynq.NewInspector. Each gets its own connection pool. The default
// dial timeout is one second. Cluster redirects handle connection retries.
// RedisClusterConnOpt 可供 Worker、投递客户端和 Inspector 共用，各自持有连接池。
type RedisClusterConnOpt struct {
	asynq.RedisClusterClientOpt
	// ClusterStateReloadInterval defaults to two seconds.
	ClusterStateReloadInterval time.Duration
}

func (o RedisClusterConnOpt) MakeRedisClient() any {
	interval := o.ClusterStateReloadInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	dialTimeout := o.DialTimeout
	if dialTimeout == 0 {
		dialTimeout = time.Second
	}
	return redis.NewClusterClient(&redis.ClusterOptions{
		Addrs:                      slices.Clone(o.Addrs),
		MaxRedirects:               o.MaxRedirects,
		Username:                   o.Username,
		Password:                   o.Password,
		DialTimeout:                dialTimeout,
		DialerRetries:              1, // Retry via the slot router instead of repeatedly dialing a failed primary.
		ReadTimeout:                o.ReadTimeout,
		WriteTimeout:               o.WriteTimeout,
		TLSConfig:                  o.TLSConfig,
		ContextTimeoutEnabled:      true,
		ClusterStateReloadInterval: interval,
	})
}

// Match Asynq's queue selection, including its fallback when all weights
// are disabled. Each probe key shares a hash slot with its queue's tasks.
func queueProbeKeys(queues map[string]int) []string {
	keys := make([]string, 0, len(queues))
	for queue, weight := range queues {
		if weight > 0 && strings.TrimSpace(queue) != "" {
			keys = append(keys, "asynq:{"+queue+"}:healthcheck")
		}
	}
	if len(keys) == 0 {
		return []string{"asynq:{default}:healthcheck"}
	}
	return keys
}

// Both startup and Asynq's periodic health checker call Ping. A keyless PING
// can succeed on a healthy node while a queue's primary is unreachable.
type queueHealthClient struct {
	*redis.ClusterClient
	keys    []string
	timeout time.Duration
}

func (c *queueHealthClient) Ping(ctx context.Context) *redis.StatusCmd {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	if err := probeQueueWrites(ctx, c.ClusterClient, c.keys); err != nil {
		return redis.NewStatusResult("", err)
	}
	return redis.NewStatusResult("PONG", nil)
}

// Use separate expiring keys in each target slot. Reads can still succeed
// when Redis rejects writes with NOREPLICAS or READONLY.
func probeQueueWrites(ctx context.Context, client redis.UniversalClient, keys []string) error {
	cluster, _ := client.(*redis.ClusterClient)
	for _, key := range keys {
		target := client
		var err error
		if cluster != nil {
			target, err = cluster.MasterForKey(ctx, key)
		}
		if err == nil {
			err = target.Set(ctx, key, "ok", 30*time.Second).Err()
		}
		if err != nil {
			if cluster != nil {
				cluster.ReloadState(ctx)
			}
			return fmt.Errorf("asynq: probe %s: %w", key, err)
		}
	}
	return nil
}
