// Package rdb carries lossy webhook hints in a bounded Redis sorted
// set. Multiple consumers may share a key. The application owns the Gala Redis provider.
package rdb

import (
	"context"
	"embed"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apus-run/gala/components/rdb"
	"github.com/apus-run/gala/components/rdb/script"
	"github.com/apus-run/gala/components/webhooks"
	"github.com/apus-run/gala/pkg/lang/value"
)

//go:embed lua/*.lua
var luaFiles embed.FS

const (
	enqueueFile = "lua/enqueue.lua"
	dequeueFile = "lua/dequeue.lua"
)

// These small scripts use EVAL directly. No cache probe or fallback can
// consume a second batch after a post-write hook error.
var scripts, scriptsErr = script.ReadFS(luaFiles, enqueueFile, dequeueFile)

// Provider is a Redis wake-up queue, independent of the durable outbox.
type Provider struct {
	db       rdb.Provider
	key      string
	interval time.Duration
	mu       sync.Mutex
	handler  webhooks.Handler
	running  atomic.Bool
}

var _ webhooks.Provider = (*Provider)(nil)

// New borrows a Gala Redis provider and a dedicated sorted-set key. A zero poll interval
// selects 100 ms. Use a separate key for each logical outbox.
// DB must return a native client supported by [script.NoRetry]. Use MaxRedirects: -1
// for Redis Cluster or MaxRetries: -1 for Sentinel in cluster mode.
// Include any tenant prefix in key.
func New(db rdb.Provider, key string, interval time.Duration) (*Provider, error) {
	if value.IsNil(db) || strings.TrimSpace(key) == "" || interval < 0 {
		return nil, errors.New("rdb: invalid provider, key or interval")
	}
	if scriptsErr != nil {
		return nil, scriptsErr
	}
	if interval == 0 {
		interval = 100 * time.Millisecond
	}
	return &Provider{db: db, key: key, interval: interval}, nil
}

// Subscribe installs one callback before Run starts.
func (p *Provider) Subscribe(h webhooks.Handler) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.handler != nil {
		return webhooks.ErrAlreadySubscribed
	}
	if h == nil {
		return errors.New("rdb: nil handler")
	}
	p.handler = h
	return nil
}

// Push keeps the earliest wake-up per ID, rounded up to a millisecond.
// The farthest future hints are discarded first when the queue is full.
func (p *Provider) Push(ctx context.Context, id string, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id == "" {
		return nil
	}
	when := at.UnixMilli()
	if at.Nanosecond()%int(time.Millisecond) != 0 {
		when++
	}
	return script.NoRetry(p.db.DB(ctx)).Eval(ctx, scripts[enqueueFile], []string{p.key}, when, id).Err()
}

const batchSize = 64

// Run consumes until canceled or a Redis call fails. It returns only after
// the current callback exits. The owner may restart it after an error.
func (p *Provider) Run(ctx context.Context) error {
	if !p.running.CompareAndSwap(false, true) {
		return webhooks.ErrRunning
	}
	defer p.running.Store(false)
	p.mu.Lock()
	h := p.handler
	p.mu.Unlock()
	if h == nil {
		return errors.New("rdb: subscribe before Run")
	}
	client := script.NoRetry(p.db.DB(ctx))
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		ids, err := client.Eval(ctx, scripts[dequeueFile], []string{p.key}, time.Now().UnixMilli(), batchSize).StringSlice()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		for _, id := range ids {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if id != "" {
				invoke(ctx, h, id)
			}
		}
		if len(ids) < batchSize {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
			}
		}
	}
	return ctx.Err()
}

func invoke(ctx context.Context, h webhooks.Handler, id string) {
	defer func() { _ = recover() }()
	h(ctx, id)
}
