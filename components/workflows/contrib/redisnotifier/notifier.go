// Package redisnotifier delivers best-effort workflow wakeups through Redis.
package redisnotifier

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/apus-run/gala/components/rdb/script"
	"github.com/apus-run/gala/components/workflows"
	"github.com/redis/go-redis/v9"
)

var _ workflows.Notifier = (*Notifier)(nil)

//go:embed lua/*.lua
var luaFiles embed.FS

const (
	addEarliestFile = "lua/add_earliest.lua"
	promoteDueFile  = "lua/promote_due.lua"
)

var (
	scripts, scriptsErr = script.LoadFS(luaFiles, addEarliestFile, promoteDueFile)
	addEarliest, _      = scripts.Lookup(addEarliestFile)
	promoteDue, _       = scripts.Lookup(promoteDueFile)
)

type Notifier struct {
	redis        redis.UniversalClient
	prefix       string
	queues       []string
	maxDelay     time.Duration
	keyTTL       time.Duration
	pollInterval time.Duration
	blockTimeout time.Duration
	concurrency  int
	now          func() time.Time
	logger       *slog.Logger
}

type Option func(*Notifier)

func WithKeyPrefix(prefix string) Option {
	return func(n *Notifier) {
		if prefix != "" {
			n.prefix = prefix
		}
	}
}

func WithQueues(queues ...string) Option {
	queues = slices.Clone(queues)
	return func(n *Notifier) {
		unique := make([]string, 0, len(queues))
		for _, queue := range queues {
			if queue != "" && !slices.Contains(unique, queue) {
				unique = append(unique, queue)
			}
		}
		if len(unique) != 0 {
			n.queues = unique
		}
	}
}

// WithMaxDelay bounds how far ahead Redis holds delayed wakeups.
// A nonpositive duration leaves delayed wakeups to the due scan.
func WithMaxDelay(d time.Duration) Option {
	return func(n *Notifier) { n.maxDelay = d }
}

func WithKeyTTL(d time.Duration) Option {
	return func(n *Notifier) {
		if d > 0 {
			n.keyTTL = d
		}
	}
}

func WithPollInterval(d time.Duration) Option {
	return func(n *Notifier) {
		if d > 0 {
			n.pollInterval = d
		}
	}
}

func WithBlockTimeout(d time.Duration) Option {
	return func(n *Notifier) {
		if d > 0 {
			n.blockTimeout = max(d, time.Second)
		}
	}
}

// WithConcurrency bounds this consumer's pending Advance calls. The Worker
// enforces the shared execution limit once a call enters Advance.
func WithConcurrency(limit int) Option {
	return func(n *Notifier) {
		if limit > 0 {
			n.concurrency = limit
		}
	}
}

func WithClock(now func() time.Time) Option {
	return func(n *Notifier) {
		if now != nil {
			n.now = now
		}
	}
}

func WithLogger(logger *slog.Logger) Option {
	return func(n *Notifier) {
		if logger != nil {
			n.logger = logger
		}
	}
}

func New(client redis.UniversalClient, opts ...Option) *Notifier {
	n := &Notifier{
		redis: client, prefix: "wf:v2:", queues: []string{"default"},
		maxDelay: 5 * time.Minute, keyTTL: time.Hour, pollInterval: 500 * time.Millisecond,
		blockTimeout: time.Second, concurrency: 16, now: time.Now, logger: slog.Default(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(n)
		}
	}
	return n
}

func (n *Notifier) key(queue, suffix string) string {
	return n.prefix + "{" + url.PathEscape(queue) + "}:" + suffix
}

func (n *Notifier) Notify(ctx context.Context, wakeup workflows.Wakeup) error {
	if wakeup.RunID == "" || wakeup.Queue == "" || n.redis == nil {
		return fmt.Errorf("redis notifier: client, run ID and queue are required")
	}
	delay := wakeup.At.Sub(n.now())
	if delay <= 0 {
		key := n.key(wakeup.Queue, "ready")
		_, err := n.redis.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.RPush(ctx, key, string(wakeup.RunID))
			pipe.Expire(ctx, key, n.keyTTL)
			return nil
		})
		return err
	}
	if delay > n.maxDelay {
		return nil
	}
	atMillis := wakeup.At.UnixMilli()
	if wakeup.At.Nanosecond()%int(time.Millisecond) != 0 {
		atMillis++
	}
	if scriptsErr != nil {
		return fmt.Errorf("redis notifier: load scripts: %w", scriptsErr)
	}
	// Every write to the queue must preserve other pending delayed hints.
	delayTTL := max(n.keyTTL, n.maxDelay)
	return addEarliest.Run(ctx, n.redis, []string{n.key(wakeup.Queue, "delay")},
		string(wakeup.RunID), atMillis, int64(delayTTL/time.Second)+1).Err()
}

type hint struct {
	id    workflows.RunID
	queue string
}

// Run consumes hints until ctx is cancelled. Run the Worker due scan alongside
// this consumer so committed work survives lost, duplicate and early hints.
func (n *Notifier) Run(ctx context.Context, worker *workflows.Worker) error {
	if worker == nil || n.redis == nil {
		return fmt.Errorf("redis notifier: client and worker are required")
	}
	if n.maxDelay > 0 && scriptsErr != nil {
		return fmt.Errorf("redis notifier: load scripts: %w", scriptsErr)
	}
	var goroutines sync.WaitGroup
	hints := make(chan hint, n.concurrency)
	for _, queue := range n.queues {
		goroutines.Go(func() { n.readQueue(ctx, queue, hints) })
	}
	for range n.concurrency {
		goroutines.Go(func() {
			for ctx.Err() == nil {
				select {
				case <-ctx.Done():
					return
				case hint := <-hints:
					if _, err := worker.Advance(ctx, hint.id); err != nil && ctx.Err() == nil {
						n.logger.WarnContext(ctx, "workflow advance from Redis hint failed",
							"run_id", hint.id, "queue", hint.queue, "error", err)
					}
				}
			}
		})
	}
	if n.maxDelay > 0 {
		goroutines.Go(func() { n.promote(ctx) })
	}
	goroutines.Wait()
	return ctx.Err()
}

func (n *Notifier) readQueue(ctx context.Context, queue string, hints chan<- hint) {
	for ctx.Err() == nil {
		items, err := n.redis.BLPop(ctx, n.blockTimeout, n.key(queue, "ready")).Result()
		switch {
		case errors.Is(err, redis.Nil):
			continue
		case err != nil:
			if ctx.Err() == nil {
				n.logger.WarnContext(ctx, "Redis wakeup read failed", "queue", queue, "error", err)
				select {
				case <-time.After(time.Second):
				case <-ctx.Done():
				}
			}
		case len(items) == 2 && items[1] != "":
			select {
			case hints <- hint{id: workflows.RunID(items[1]), queue: queue}:
			case <-ctx.Done():
			}
		}
	}
}

func (n *Notifier) promote(ctx context.Context) {
	const batchSize = 100
	ticker := time.NewTicker(n.pollInterval)
	defer ticker.Stop()
	pending := make([]string, 0, len(n.queues))
	for ctx.Err() == nil {
		cutoff := n.now().UnixMilli()
		pending = append(pending[:0], n.queues...)
		// Give every queue a turn before returning to queues with a full batch.
		for len(pending) > 0 {
			next := pending[:0]
			for _, queue := range pending {
				if ctx.Err() != nil {
					return
				}
				keys := []string{n.key(queue, "delay"), n.key(queue, "ready")}
				moved, err := promoteDue.Run(ctx, n.redis, keys, cutoff, batchSize, int64(n.keyTTL/time.Second)+1).Int()
				switch {
				case err != nil && ctx.Err() == nil:
					n.logger.WarnContext(ctx, "Redis wakeup promotion failed", "queue", queue, "error", err)
				case moved == batchSize:
					next = append(next, queue)
				}
			}
			pending = next
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
