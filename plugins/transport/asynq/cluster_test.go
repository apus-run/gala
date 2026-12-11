package asynq

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
)

func TestClusterOptions(t *testing.T) {
	native := asynq.RedisClusterClientOpt{Addrs: []string{"127.0.0.1:7001"}, MaxRedirects: 4}
	custom := RedisClusterConnOpt{RedisClusterClientOpt: native, ClusterStateReloadInterval: 5 * time.Second}
	custom.DialTimeout = 500 * time.Millisecond
	for _, tc := range []struct {
		opt  asynq.RedisConnOpt
		want time.Duration
		dial time.Duration
	}{
		{native, 2 * time.Second, time.Second},
		{&native, 2 * time.Second, time.Second},
		{custom, 5 * time.Second, 500 * time.Millisecond},
	} {
		s := NewServer(WithRedisConnOpt(tc.opt), WithQueueHealthCheckTimeout(350*time.Millisecond),
			WithQueues(map[string]int{"orders": 1, "disabled": 0, " ": 1}))
		w := defaultRunnerFactory(s.opts.redisConnOpt, s.opts.asynqConfig, s.opts.queueHealthTimeout).(*redisWorker)
		c := w.client.(*queueHealthClient)
		if got := c.Options(); got.ClusterStateReloadInterval != tc.want || got.MaxRedirects != 4 ||
			got.DialerRetries != 1 || got.DialTimeout != tc.dial ||
			!slices.Equal(got.Addrs, native.Addrs) || !got.ContextTimeoutEnabled {
			t.Fatal("cluster client lost its connection settings or refresh interval")
		}
		if c.timeout != 350*time.Millisecond || !slices.Equal(c.keys, []string{"asynq:{orders}:healthcheck"}) {
			t.Fatalf("probe keys = %v, timeout = %v", c.keys, c.timeout)
		}
		w.Shutdown()
	}
	for _, queues := range []map[string]int{nil, {"disabled": 0, "other": -1}} {
		if got := queueProbeKeys(queues); !slices.Equal(got, []string{"asynq:{default}:healthcheck"}) {
			t.Fatalf("fallback queue keys = %v", got)
		}
	}
}

// Use the real go-redis slot router, intercepting only the final node command.
type probeHook struct{ probe redis.ProcessHook }

func (h probeHook) DialHook(next redis.DialHook) redis.DialHook     { return next }
func (h probeHook) ProcessHook(redis.ProcessHook) redis.ProcessHook { return h.probe }
func (h probeHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func TestClusterProbeUsesEveryTargetPrimary(t *testing.T) {
	const healthy, offline = "primary-a.test:6379", "primary-b.test:6379"
	cluster := redis.NewClusterClient(&redis.ClusterOptions{
		ClusterSlots: func(context.Context) ([]redis.ClusterSlot, error) {
			return []redis.ClusterSlot{
				{Start: 0, End: 8191, Nodes: []redis.ClusterNode{{Addr: healthy}}},
				{Start: 8192, End: 16383, Nodes: []redis.ClusterNode{{Addr: offline}}},
			}, nil
		},
	})
	defer cluster.Close()
	writeRejected := errors.New("NOREPLICAS Not enough good replicas to write")
	cluster.OnNewNode(func(node *redis.Client) {
		node.AddHook(probeHook{probe: func(ctx context.Context, cmd redis.Cmder) error {
			if _, ok := ctx.Deadline(); !ok {
				t.Error("probe has no deadline")
			}
			args := cmd.Args()
			if len(args) != 5 || args[0] != "set" || args[2] != "ok" || args[3] != "ex" || args[4] != int64(30) {
				t.Errorf("expected an expiring write probe, got %v", args)
				return nil // Reads still succeed even on the unwritable primary.
			}
			if node.Options().Addr == offline {
				return writeRejected
			}
			return nil
		}})
	})
	c := &queueHealthClient{ClusterClient: cluster, timeout: time.Second}
	c.keys = queueProbeKeys(map[string]int{"orders": 1, "events": 0})
	if err := c.Ping(t.Context()).Err(); err != nil {
		t.Fatalf("unrelated shard affected health: %v", err)
	}
	c.keys = append(c.keys, "asynq:{events}:healthcheck")
	if err := c.Ping(t.Context()).Err(); !errors.Is(err, writeRejected) || !strings.Contains(err.Error(), "events") {
		t.Fatalf("expected the failed queue in the probe error, got %v", err)
	}
}
