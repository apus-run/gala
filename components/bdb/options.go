package bdb

import (
	"context"
	"log/slog"
	"time"
)

// Logger is the minimal structured logging interface used by bdb.
// *slog.Logger implements this interface directly.
type Logger interface {
	Log(ctx context.Context, level slog.Level, msg string, args ...any)
}

// OpenOption configures the pools created by NewDB.
type OpenOption func(*openOptions)

type openOptions struct {
	replicaDSNs                      []string
	maxOpenConns, maxIdleConns       int
	connMaxLifetime, connMaxIdleTime time.Duration
	hooks                            []QueryHook
}

const (
	defaultMaxOpen  = 25
	defaultMaxIdle  = 5
	defaultLifetime = 30 * time.Minute
	defaultIdleTime = 5 * time.Minute
)

func newOpenOptions(opts []OpenOption) *openOptions {
	o := &openOptions{
		maxOpenConns:    defaultMaxOpen,
		maxIdleConns:    defaultMaxIdle,
		connMaxLifetime: defaultLifetime,
		connMaxIdleTime: defaultIdleTime,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}
	return o
}

// WithReplicas appends one or more read-only replica DSNs.
func WithReplicas(dsns ...string) OpenOption {
	return func(o *openOptions) {
		for _, dsn := range dsns {
			if dsn != "" {
				o.replicaDSNs = append(o.replicaDSNs, dsn)
			}
		}
	}
}

// WithPool configures connection pool limits for primary (non-SQLite) and replicas.
func WithPool(maxOpen, maxIdle int, maxLifetime, maxIdleTime time.Duration) OpenOption {
	return func(o *openOptions) {
		o.maxOpenConns = maxOpen
		o.maxIdleConns = maxIdle
		o.connMaxLifetime = maxLifetime
		o.connMaxIdleTime = maxIdleTime
	}
}

// WithMaxOpenConns sets the maximum number of open connections.
func WithMaxOpenConns(n int) OpenOption {
	return func(o *openOptions) { o.maxOpenConns = n }
}

// WithMaxIdleConns sets the maximum number of idle connections.
func WithMaxIdleConns(n int) OpenOption {
	return func(o *openOptions) { o.maxIdleConns = n }
}

// WithConnMaxLifetime sets the maximum connection reuse lifetime.
func WithConnMaxLifetime(d time.Duration) OpenOption {
	return func(o *openOptions) { o.connMaxLifetime = d }
}

// WithConnMaxIdleTime sets the maximum idle time before a connection is closed.
func WithConnMaxIdleTime(d time.Duration) OpenOption {
	return func(o *openOptions) { o.connMaxIdleTime = d }
}

// WithHooks registers one or more driver-level QueryHooks (covering both Bun and sqlc).
// Use NewLogHook for structured error/slow-query logging, or plug in custom OTel/metrics hooks.
func WithHooks(hooks ...QueryHook) OpenOption {
	return func(o *openOptions) {
		for _, h := range hooks {
			if h != nil {
				o.hooks = append(o.hooks, h)
			}
		}
	}
}
