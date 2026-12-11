package asynq

import (
	"maps"
	"strings"
	"time"

	"github.com/hibiken/asynq"

	"github.com/apus-run/gala/pkg/encoding"
	_ "github.com/apus-run/gala/pkg/encoding/json"
	"github.com/apus-run/gala/server/middleware"
)

// ServerOption 配置 Asynq Worker Server。
type ServerOption func(*ServerOptions)

// ServerOptions 保存 Server 配置。
type ServerOptions struct {
	redisConnOpt       asynq.RedisConnOpt
	redisErr           error
	asynqConfig        asynq.Config
	codec              encoding.Codec
	codecName          string
	middlewares        []middleware.Middleware
	disableScope       bool
	retryOnDecodeError bool
	queueHealthTimeout time.Duration
}

func defaultServerOptions() ServerOptions {
	return ServerOptions{
		asynqConfig: asynq.Config{
			Concurrency: 10,
		},
		codecName:          "json",
		queueHealthTimeout: time.Second,
	}
}

func resolveCodec(explicit encoding.Codec, name string) encoding.Codec {
	if explicit != nil {
		return explicit
	}
	if name != "" {
		return encoding.GetCodec(name)
	}
	return nil
}

func normalizeRedisConnOpt(opt asynq.RedisConnOpt) asynq.RedisConnOpt {
	switch c := opt.(type) {
	case asynq.RedisClusterClientOpt:
		return RedisClusterConnOpt{RedisClusterClientOpt: c}
	case *asynq.RedisClusterClientOpt:
		if c == nil {
			return nil
		}
		return RedisClusterConnOpt{RedisClusterClientOpt: *c}
	default:
		return opt
	}
}

// WithRedisConnOpt 直接注入 asynq.RedisConnOpt（支持单机 / Cluster / Sentinel / Failover）。
func WithRedisConnOpt(opt asynq.RedisConnOpt) ServerOption {
	return func(o *ServerOptions) {
		o.redisConnOpt = normalizeRedisConnOpt(opt)
		o.redisErr = nil
	}
}

// WithQueueHealthCheckTimeout bounds a complete Cluster queue check (default 1s).
// The Redis user needs SET on asynq:{<queue>}:healthcheck for each queue.
// WithAsynqConfig's HealthCheckInterval controls how often it runs (Cluster default 1s).
// WithQueueHealthCheckTimeout 设置全部目标队列共享的探测超时，默认 1 秒。
func WithQueueHealthCheckTimeout(d time.Duration) ServerOption {
	return func(o *ServerOptions) {
		if d > 0 {
			o.queueHealthTimeout = d
		}
	}
}

// WithRedisAddr 快捷设置单机 Redis 地址。
func WithRedisAddr(addr string) ServerOption {
	return func(o *ServerOptions) {
		o.redisConnOpt = asynq.RedisClientOpt{Addr: addr}
		o.redisErr = nil
	}
}

// WithRedisURI 通过 Redis URI 解析连接配置，解析错误延迟到 Start 时返回。
func WithRedisURI(uri string) ServerOption {
	return func(o *ServerOptions) {
		opt, err := asynq.ParseRedisURI(uri)
		if err != nil {
			o.redisConnOpt = nil
			o.redisErr = err
			return
		}
		o.redisConnOpt = opt
		o.redisErr = nil
	}
}

// WithAsynqConfig 透传原生 asynq.Config；未在 cfg 中显式设置的并发、队列、优先级与停机超时会保留已有配置。
func WithAsynqConfig(config asynq.Config) ServerOption {
	return func(o *ServerOptions) {
		cfg := config
		if cfg.Concurrency <= 0 {
			cfg.Concurrency = o.asynqConfig.Concurrency
		}
		if cfg.Queues != nil {
			cfg.Queues = maps.Clone(cfg.Queues)
		} else {
			cfg.Queues = o.asynqConfig.Queues
		}
		if !cfg.StrictPriority {
			cfg.StrictPriority = o.asynqConfig.StrictPriority
		}
		if cfg.ShutdownTimeout == 0 {
			cfg.ShutdownTimeout = o.asynqConfig.ShutdownTimeout
		}
		o.asynqConfig = cfg
	}
}

// WithConcurrency 覆盖并发 Worker 数量（n > 0 生效）。
func WithConcurrency(n int) ServerOption {
	return func(o *ServerOptions) {
		if n > 0 {
			o.asynqConfig.Concurrency = n
		}
	}
}

// WithQueues 覆盖队列权重配置（深拷贝）。
func WithQueues(queues map[string]int) ServerOption {
	return func(o *ServerOptions) {
		if queues == nil {
			o.asynqConfig.Queues = nil
			return
		}
		o.asynqConfig.Queues = maps.Clone(queues)
	}
}

// WithStrictPriority 覆盖严格队列优先级开关。
func WithStrictPriority(strict bool) ServerOption {
	return func(o *ServerOptions) {
		o.asynqConfig.StrictPriority = strict
	}
}

// WithShutdownTimeout 覆盖原生 ShutdownTimeout。
func WithShutdownTimeout(d time.Duration) ServerOption {
	return func(o *ServerOptions) {
		o.asynqConfig.ShutdownTimeout = d
	}
}

// WithCodec 设置默认编解码器（nil 忽略）。
func WithCodec(c encoding.Codec) ServerOption {
	return func(o *ServerOptions) {
		if c == nil {
			return
		}
		o.codec = c
		o.codecName = ""
	}
}

// WithCodecName 按注册名设置默认编解码器（默认 "json"）。
func WithCodecName(name string) ServerOption {
	return func(o *ServerOptions) {
		o.codec = nil
		o.codecName = strings.ToLower(strings.TrimSpace(name))
	}
}

// WithMiddlewares 追加 Server 级中间件（按传入顺序由外向内执行）。
func WithMiddlewares(mws ...middleware.Middleware) ServerOption {
	return func(o *ServerOptions) {
		for _, mw := range mws {
			if mw != nil {
				o.middlewares = append(o.middlewares, mw)
			}
		}
	}
}

// WithDisableScope 禁用单次任务执行的 scope.New(ctx) 隔离（默认开启）。
func WithDisableScope(disable bool) ServerOption {
	return func(o *ServerOptions) {
		o.disableScope = disable
	}
}

// WithRetryOnDecodeError 控制载荷反序列化失败时是否允许重试（默认 false，自动包装 asynq.SkipRetry）。
func WithRetryOnDecodeError(retry bool) ServerOption {
	return func(o *ServerOptions) {
		o.retryOnDecodeError = retry
	}
}

// TaskOption 配置单条任务处理器。
type TaskOption func(*taskOptions)

type taskOptions struct {
	codec       encoding.Codec
	codecName   string
	middlewares []middleware.Middleware
}

func applyTaskOptions(opts ...TaskOption) taskOptions {
	var o taskOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return o
}

// WithTaskCodec 覆盖单条任务的编解码器（nil 忽略）。
func WithTaskCodec(c encoding.Codec) TaskOption {
	return func(o *taskOptions) {
		if c == nil {
			return
		}
		o.codec = c
		o.codecName = ""
	}
}

// WithTaskCodecName 按注册名覆盖单条任务的编解码器。
func WithTaskCodecName(name string) TaskOption {
	return func(o *taskOptions) {
		o.codec = nil
		o.codecName = strings.ToLower(strings.TrimSpace(name))
	}
}

// WithTaskMiddlewares 追加单条任务级中间件（位于 Server 级中间件内层）。
func WithTaskMiddlewares(mws ...middleware.Middleware) TaskOption {
	return func(o *taskOptions) {
		for _, mw := range mws {
			if mw != nil {
				o.middlewares = append(o.middlewares, mw)
			}
		}
	}
}
