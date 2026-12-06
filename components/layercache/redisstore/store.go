// Package redisstore adapts an application-owned go-redis client to layercache.
// redisstore 把应用持有的 go-redis 客户端适配到 layercache。
package redisstore

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/apus-run/gala/components/layercache"
)

// Client is the subset used from redis.Client, ClusterClient or Ring. Configure
// the supplied client to honor context deadlines (ContextTimeoutEnabled) and use
// suitable network timeouts/retries. Store does not change or close the client.
// Client 是 redis.Client、ClusterClient 或 Ring 的子集。请把传入的客户端配置为
// 遵守 context 截止时间（ContextTimeoutEnabled）并使用合适的网络超时/重试。
// Store 不修改也不关闭客户端。
type Client interface {
	// Process must honor Cmder.NoRetry. Standard go-redis Client, ClusterClient
	// and Ring do; wrappers must preserve this per-command property.
	// Process 必须遵守 Cmder.NoRetry。标准 go-redis Client、ClusterClient 与 Ring
	// 均满足；包装器必须保留这条按命令生效的属性。
	Process(context.Context, redis.Cmder) error
}

// Store implements layercache.Store over an application-owned Redis client.
// Store 基于应用持有的 Redis 客户端实现 layercache.Store。
type Store struct{ client Client }

var _ layercache.Store = (*Store)(nil)

// New validates the client without opening connections or changing its options.
// New 校验客户端，不开连接、不改其选项。
func New(client Client) (*Store, error) {
	if client == nil {
		return nil, errors.New("layercache/redisstore: client is required")
	}
	// Client may be an application function adapter or another named nilable
	// type, not only a pointer to a go-redis client.
	// Client 可能是应用侧的函数适配器或其他具名可空类型，
	// 不只是指向 go-redis 客户端的指针。
	value := reflect.ValueOf(client)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		if value.IsNil() {
			return nil, errors.New("layercache/redisstore: client is required")
		}
	}
	return &Store{client: client}, nil
}

// One key also works with Redis Cluster. Pipeline GET + PTTL is not an atomic
// snapshot: another writer could change the value between those commands.
// 单 key 也兼容 Redis Cluster。管道化 GET + PTTL 不是原子快照：
// 两条命令之间其他写方可能改值。
const getScript = `local value = redis.call('GET', KEYS[1])
if not value then return {false, -2} end
return {value, redis.call('PTTL', KEYS[1])}`

// Get reads the value and TTL of one key as an atomic snapshot | Get 以一次快照读取单个 key 的值与 TTL.
func (s *Store) Get(ctx context.Context, key string) (layercache.Entry, error) {
	started := time.Now()
	result, err := s.eval(ctx, getScript, key, false)
	if err != nil {
		return layercache.Entry{}, err
	}
	entry, err := parseSnapshot(result, started)
	if errors.Is(err, layercache.ErrCorrupt) {
		return entry, fmt.Errorf("layercache/redisstore: get %q: %w", key, err)
	}
	return entry, err
}

func parseSnapshot(result any, started time.Time) (layercache.Entry, error) {
	var zero layercache.Entry
	parts, ok := result.([]any)
	if !ok || len(parts) != 2 {
		return zero, fmt.Errorf("malformed snapshot: %w", layercache.ErrCorrupt)
	}
	ms, ok := parts[1].(int64)
	if !ok {
		return zero, fmt.Errorf("malformed PTTL: %w", layercache.ErrCorrupt)
	}
	switch {
	case ms == -2:
		return zero, layercache.ErrMiss
	case ms == -1:
		return zero, layercache.ErrInvalidTTL
	case ms < -2 || ms > math.MaxInt64/int64(time.Millisecond):
		return zero, layercache.ErrInvalidTTL
	case ms <= 1:
		return zero, layercache.ErrMiss
	}
	var data []byte
	switch value := parts[0].(type) {
	case string:
		data = []byte(value)
	case []byte:
		data = value
	default:
		return zero, fmt.Errorf("malformed value: %w", layercache.ErrCorrupt)
	}
	// Use request start, retaining its monotonic clock. Subtract one millisecond
	// for Redis expiration precision and all response latency, never restarting TTL.
	// 以请求起点计算并保留其单调时钟。减去一毫秒以覆盖 Redis 过期精度与全部
	// 响应延迟，绝不重置 TTL。
	deadline := started.Add(time.Duration(ms-1) * time.Millisecond)
	if !time.Now().Before(deadline) {
		return zero, layercache.ErrMiss
	}
	return layercache.Entry{Data: data, ExpiresAt: deadline}, nil
}

// Set stores data with a TTL and returns the effective expiry deadline | Set 存储 data 与 TTL，并返回实际过期时间点.
func (s *Store) Set(ctx context.Context, key string, data []byte, ttl time.Duration) (time.Time, error) {
	ms := ttl / time.Millisecond
	if ms <= 0 {
		return time.Time{}, layercache.ErrInvalidTTL
	}
	// Redis stores expiration at millisecond precision. Subtract a millisecond
	// even for exact TTLs, and use request start so latency never renews L1 life.
	// Redis 以毫秒精度存储过期时间。即使 TTL 恰好为整毫秒也要减一毫秒，
	// 并以请求起点计算，让延迟绝不延长 L1 的生命期。
	deadline := time.Now().Add((ms - 1) * time.Millisecond)
	cmd := newSetCmd(ctx, key, data, ms)
	if err := s.process(ctx, cmd); err != nil {
		return time.Time{}, err
	}
	if cmd.Val() != "OK" {
		return time.Time{}, layercache.ErrCorrupt
	}
	return deadline, nil
}

func newSetCmd(ctx context.Context, key string, data []byte, ms time.Duration) *oneShotCmd {
	cmd := redis.NewCmd(ctx, "set", key, data, "px", int64(ms))
	cmd.SetFirstKeyPos(1)
	return &oneShotCmd{cmd}
}

// Delete removes one key without replaying after an ambiguous network failure.
// Delete 删除单个 key，网络结果不明时不自动重放。
func (s *Store) Delete(ctx context.Context, key string) error {
	cmd := redis.NewCmd(ctx, "del", key)
	cmd.SetFirstKeyPos(1)
	return s.process(ctx, &oneShotCmd{cmd})
}

const conditionalScript = `local result = redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2], ARGV[3])
if result then return 1 else return 0 end`

// SetIf stores data conditionally according to mode and reports whether it took effect | SetIf 按 mode 条件写入，并报告是否生效.
func (s *Store) SetIf(ctx context.Context, key string, data []byte, ttl time.Duration, mode layercache.SetMode) (time.Time, bool, error) {
	if mode == layercache.SetAlways {
		deadline, err := s.Set(ctx, key, data, ttl)
		return deadline, err == nil, err
	}
	flag := "NX"
	if mode == layercache.SetIfPresent {
		flag = "XX"
	} else if mode != layercache.SetIfAbsent {
		return time.Time{}, false, layercache.ErrInvalidOptions
	}
	ms := ttl / time.Millisecond
	if ms <= 0 {
		return time.Time{}, false, layercache.ErrInvalidTTL
	}
	deadline := time.Now().Add((ms - 1) * time.Millisecond)
	result, err := s.eval(ctx, conditionalScript, key, true, data, int64(ms), flag)
	if err != nil {
		return time.Time{}, false, err
	}
	return conditionalResult(result, deadline)
}

func conditionalResult(result any, deadline time.Time) (time.Time, bool, error) {
	n, ok := result.(int64)
	if !ok || (n != 0 && n != 1) {
		return time.Time{}, false, layercache.ErrCorrupt
	}
	if n == 0 {
		return time.Time{}, false, nil
	}
	return deadline, true, nil
}

// The presence flag distinguishes a missing key from a stored empty string.
const compareAndSwapScript = `local current = redis.call('GET', KEYS[1])
if ARGV[1] == 'absent' then
 if current then return 0 end
elseif current ~= ARGV[2] then return 0 end
if ARGV[4] == '0' then
 redis.call('DEL', KEYS[1])
else
 redis.call('SET', KEYS[1], ARGV[3], 'PX', ARGV[4])
end
return 1`

// CompareAndSwap compares bytes and publishes a replacement or deletion in a
// single Redis operation. A lost reply is reported without replaying the CAS.
func (s *Store) CompareAndSwap(ctx context.Context, key string, expected, replacement []byte, ttl time.Duration) (time.Time, bool, error) {
	ms := ttl / time.Millisecond
	var deadline time.Time
	if replacement == nil {
		if ttl != 0 {
			return time.Time{}, false, layercache.ErrInvalidTTL
		}
	} else {
		if ms <= 0 {
			return time.Time{}, false, layercache.ErrInvalidTTL
		}
		deadline = time.Now().Add((ms - 1) * time.Millisecond)
	}
	match := "value"
	if expected == nil {
		match = "absent"
	}
	result, err := s.eval(ctx, compareAndSwapScript, key, true, match, expected, replacement, int64(ms))
	if err != nil {
		return time.Time{}, false, err
	}
	return conditionalResult(result, deadline)
}

var _ layercache.CompareAndSwapStore = (*Store)(nil)

type pipeliner interface{ Pipeline() redis.Pipeliner }

// GetMany reads many keys, batching through a pipeline when available | GetMany 批量读取多个 key，可用时经 pipeline 批处理.
func (s *Store) GetMany(ctx context.Context, keys []string) (map[string]layercache.Entry, error) {
	out := make(map[string]layercache.Entry, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	client, ok := s.client.(pipeliner)
	if !ok {
		var errs error
		for _, key := range keys {
			v, err := s.Get(ctx, key)
			if err == nil {
				out[key] = v
			} else if !errors.Is(err, layercache.ErrMiss) {
				errs = errors.Join(errs, err)
			}
		}
		return out, errs
	}
	pipe := client.Pipeline()
	commands := make(map[string]*redis.Cmd, len(keys))
	started := time.Now()
	for _, key := range keys {
		commands[key] = pipe.Eval(ctx, getScript, []string{key})
	}
	_, errs := pipe.Exec(ctx)
	for key, cmd := range commands {
		result, err := cmd.Result()
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("layercache/redisstore: get %q: %w", key, err))
			// A canceled cluster retry can mark the entire pipeline failed
			// after healthy shards have already returned their snapshots.
			if result == nil || (!errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled)) {
				continue
			}
		}
		e, err := parseSnapshot(result, started)
		if err == nil {
			out[key] = e
		} else if !errors.Is(err, layercache.ErrMiss) {
			errs = errors.Join(errs, fmt.Errorf("layercache/redisstore: get %q: %w", key, err))
		}
	}
	return out, errs
}

// SetMany writes many keys with one shared TTL, batching when available | SetMany 以同一 TTL 批量写入多个 key，可用时经 pipeline 批处理.
func (s *Store) SetMany(ctx context.Context, values map[string][]byte, ttl time.Duration) (map[string]time.Time, error) {
	out := make(map[string]time.Time, len(values))
	if len(values) == 0 {
		return out, nil
	}
	ms := ttl / time.Millisecond
	if ms <= 0 {
		return out, layercache.ErrInvalidTTL
	}
	client, ok := s.client.(pipeliner)
	if !ok {
		var errs error
		for key, data := range values {
			deadline, err := s.Set(ctx, key, data, ttl)
			if err == nil {
				out[key] = deadline
			} else {
				errs = errors.Join(errs, err)
			}
		}
		return out, errs
	}
	pipe := client.Pipeline()
	commands := make(map[string]*redis.Cmd, len(values))
	deadline := time.Now().Add((ms - 1) * time.Millisecond)
	for key, data := range values {
		// Replaying a SET after a lost reply can replace a newer writer
		// and restart the TTL. Allow redirects, but never replay on EOF.
		cmd := newSetCmd(ctx, key, data, ms)
		commands[key] = cmd.Cmd
		if err := pipe.Process(ctx, cmd); err != nil {
			return out, err
		}
	}
	_, errs := pipe.Exec(ctx)
	for key, cmd := range commands {
		reply, err := cmd.Result()
		if reply == "OK" && (err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			out[key] = deadline
		} else if err == nil {
			err = fmt.Errorf("missing SET acknowledgement: %w", layercache.ErrCorrupt)
		}
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("layercache/redisstore: set %q: %w", key, err))
		}
	}
	return out, errs
}

var _ layercache.ConditionalStore = (*Store)(nil)
var _ layercache.BatchStore = (*Store)(nil)

const leaseScript = `local owner = redis.call('GET', KEYS[1])
if not owner or owner == ARGV[1] then
 redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
 return 1
end
return 0`

// AcquireLease allows the current owner to renew without waiting for expiry;
// otherwise request latency can make a healthy fixed-interval refresher skip ticks.
// AcquireLease 允许当前持有者无需等过期即可续租；否则请求延迟会让运行正常的
// 固定间隔刷新器跳拍。
func (s *Store) AcquireLease(ctx context.Context, key, owner string, ttl time.Duration) (time.Time, bool, error) {
	if owner == "" {
		return time.Time{}, false, layercache.ErrInvalidOptions
	}
	ms := ttl / time.Millisecond
	if ms <= 0 {
		return time.Time{}, false, layercache.ErrInvalidTTL
	}
	deadline := time.Now().Add((ms - 1) * time.Millisecond)
	value, err := s.eval(ctx, leaseScript, key, true, owner, int64(ms))
	if err != nil {
		return time.Time{}, false, err
	}
	return conditionalResult(value, deadline)
}

var _ layercache.LeaseStore = (*Store)(nil)

// oneShotCmd permits MOVED/ASK routing while disabling retries after an
// ambiguous network failure on conditional writes and batch publication.
type oneShotCmd struct{ *redis.Cmd }

// NoRetry forbids automatic retries of this ambiguous command | NoRetry 禁止对该结果不明的命令自动重试.
func (*oneShotCmd) NoRetry() bool { return true }

// Clone returns a copy that stays non-retryable | Clone 返回保持禁重试的副本.
func (c *oneShotCmd) Clone() redis.Cmder { return &oneShotCmd{c.Cmd.Clone().(*redis.Cmd)} }

var _ redis.Cmder = (*oneShotCmd)(nil)

func (s *Store) process(ctx context.Context, cmd redis.Cmder) error {
	if err := s.client.Process(ctx, cmd); err != nil {
		return err
	}
	return cmd.Err()
}
func (s *Store) eval(ctx context.Context, script, key string, oneShot bool, args ...any) (any, error) {
	argv := append([]any{"eval", script, 1, key}, args...)
	cmd := redis.NewCmd(ctx, argv...)
	cmd.SetFirstKeyPos(3)
	var dispatched redis.Cmder = cmd
	if oneShot {
		dispatched = &oneShotCmd{cmd}
	}
	if err := s.process(ctx, dispatched); err != nil {
		return nil, err
	}
	return cmd.Result()
}
