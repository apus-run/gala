// Package wasm runs isolated WASI Preview 1 commands with a JSON protocol.
// Each invocation gets a fresh anonymous instance. Only compiled code is shared.
package wasm

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/apus-run/gala/pkg/ssrf"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

var (
	// ErrClosed means shutdown has begun.
	ErrClosed = errors.New("wasm: runtime closed")
	// ErrModule indicates invalid bytecode or a missing WASI command entry point.
	ErrModule = errors.New("wasm: invalid module")
	// ErrExecution indicates an instantiation failure, nonzero exit or trap.
	ErrExecution = errors.New("wasm: execution failed")
	// ErrProtocol indicates invalid JSON or an invalid message sequence.
	ErrProtocol = errors.New("wasm: invalid protocol")
	// ErrLimit indicates an I/O quota was exceeded.
	ErrLimit = errors.New("wasm: limit exceeded")
	// ErrFetch means a network operation was unavailable, blocked or failed.
	ErrFetch = errors.New("wasm: fetch failed")
)

// Config sets runtime-wide limits. Zero selects the documented default.
type Config struct {
	MemoryLimitPages uint32         // 1024 pages (64 MiB) per instance
	Timeout          time.Duration  // 10 seconds per invocation
	MaxOutputBytes   int64          // 1 MiB across all stdout frames
	CacheSize        int            // 32 distinct modules
	FetchHosts       []string       // HTTPS allowlist for RunWithFetch only
	BlockedPrefixes  []netip.Prefix // additional denied networks
}

// Runtime owns the WASI environment and bounded compilation cache.
// Construct with New, reuse concurrently and call Close during shutdown.
type Runtime struct {
	engine    wazero.Runtime
	cache     moduleCache
	timeout   time.Duration
	maxOutput int64
	client    *http.Client

	mu       sync.Mutex
	stop     context.Context
	cancel   context.CancelFunc
	calls    sync.WaitGroup
	done     chan struct{}
	closeErr error
}

// New creates an isolated runtime. File mounts, environment variables,
// network sockets and host credentials are not exposed to guests.
func New(ctx context.Context, cfg Config) (*Runtime, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg.MemoryLimitPages = cmp.Or(cfg.MemoryLimitPages, 1024)
	cfg.Timeout = cmp.Or(cfg.Timeout, 10*time.Second)
	cfg.MaxOutputBytes = cmp.Or(cfg.MaxOutputBytes, 1<<20)
	cfg.CacheSize = cmp.Or(cfg.CacheSize, 32)
	if cfg.MemoryLimitPages > 65536 || cfg.Timeout < 0 || cfg.MaxOutputBytes < 0 || cfg.CacheSize < 0 {
		return nil, errors.New("wasm: invalid runtime limits")
	}
	var client *http.Client
	if len(cfg.FetchHosts) > 0 {
		guard, err := ssrf.New(ssrf.WithAllowedHosts(cfg.FetchHosts...), ssrf.WithBlockedPrefixes(cfg.BlockedPrefixes...), ssrf.WithMaxRedirects(0))
		if err != nil {
			return nil, err
		}
		client = guard.Client()
	}
	engine := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfig().WithMemoryLimitPages(cfg.MemoryLimitPages).WithCloseOnContextDone(true))
	return initializeRuntime(ctx, engine, cfg, client)
}

// initializeRuntime takes ownership of the engine, including on WASI setup failure.
func initializeRuntime(ctx context.Context, engine wazero.Runtime, cfg Config, client *http.Client) (*Runtime, error) {
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, engine); err != nil {
		engine.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	stop, cancel := context.WithCancel(context.Background())
	return &Runtime{
		engine:    engine,
		cache:     newModuleCache(cfg.CacheSize, stop),
		timeout:   cfg.Timeout,
		maxOutput: cfg.MaxOutputBytes,
		client:    client,
		stop:      stop,
		cancel:    cancel,
		done:      make(chan struct{}),
	}, nil
}

// Run writes one JSON input to stdin and returns one JSON value from stdout.
// It never interprets output as a network request, even with FetchHosts set.
func (r *Runtime) Run(ctx context.Context, code []byte, input json.RawMessage) (json.RawMessage, error) {
	return r.run(ctx, code, input, nil)
}

// RunWithFetch explicitly enables the line-delimited host_fetch protocol.
// It requires nonempty FetchHosts and issues only guarded HTTPS GET requests.
func (r *Runtime) RunWithFetch(ctx context.Context, code []byte, input json.RawMessage) (json.RawMessage, error) {
	if r.client == nil {
		return nil, ErrFetch
	}
	return r.run(ctx, code, input, r.client)
}

func (r *Runtime) run(parent context.Context, code []byte, input json.RawMessage, client *http.Client) (json.RawMessage, error) {
	r.mu.Lock()
	if r.stop.Err() != nil {
		r.mu.Unlock()
		return nil, ErrClosed
	}
	r.calls.Add(1)
	r.mu.Unlock()
	defer r.calls.Done()
	ctx, cancel := context.WithTimeout(parent, r.timeout)
	defer cancel()
	stop := context.AfterFunc(r.stop, cancel)
	defer stop()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !jsontext.Value(input).IsValid() {
		return nil, ErrProtocol
	}
	entry, err := r.cache.acquire(ctx, r.engine, code)
	if err != nil {
		return nil, err
	}
	defer r.cache.release(entry)
	return r.runCompiled(ctx, cancel, entry.module, input, client)
}

// runCompiled owns the per-call instance. The shared compilation can finish
// just as the caller cancels, before any guest code has started.
func (r *Runtime) runCompiled(ctx context.Context, cancel context.CancelFunc, module wazero.CompiledModule, input json.RawMessage, client *http.Client) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	streams := newStreams(ctx, cancel, input, r.maxOutput, client)
	cfg := wazero.NewModuleConfig().WithName("").WithStdin(&streams.in).WithStdout(streams).WithStderr(stderr{streams})
	instance, err := r.engine.InstantiateModule(ctx, module, cfg)
	if instance != nil {
		defer instance.Close(context.WithoutCancel(ctx))
	}
	if streams.err != nil {
		return nil, streams.err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, ErrExecution
	}
	return streams.result()
}

// Close rejects new calls, cancels active calls and waits for resources to be
// released. A timeout only ends this wait. Another Close can wait again.
func (r *Runtime) Close(ctx context.Context) error {
	r.mu.Lock()
	if r.stop.Err() == nil {
		r.cancel()
		go r.drain(context.WithoutCancel(ctx))
	}
	r.mu.Unlock()
	select {
	case <-r.done:
		return r.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Runtime) drain(ctx context.Context) {
	defer close(r.done)
	r.calls.Wait()
	if r.client != nil {
		r.client.CloseIdleConnections()
	}
	r.closeErr = errors.Join(r.cache.close(ctx), r.engine.Close(ctx))
}
