package webhooks

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

// ErrStopped means a service was stopped or its single Start call returned.
var ErrStopped = errors.New("webhooks: engine stopped")

// Only one entry point may own the engine's slots. Stop cancels claims
// separately from workers so that the latter can finish writing receipts.
type lifecycle struct {
	mu        sync.Mutex
	stopped   bool
	current   *engineRun
	ready     chan struct{}
	readyOnce sync.Once
	healthy   atomic.Bool
	receiving atomic.Bool
}

// One invocation owns the worker slots, result buffer and both cancel
// functions. Only the scheduling goroutine changes free.
type engineRun struct {
	engine      *Engine
	poll, work  context.Context
	stop, abort context.CancelFunc
	done        chan struct{}
	graceful    bool
	workers     sync.WaitGroup
	results     chan error
	free        int
	drainErr    error
}

func (e *Engine) begin(ctx context.Context, graceful bool) (*engineRun, error) {
	l := &e.life
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped {
		return nil, ErrStopped
	}
	if l.current != nil {
		return nil, ErrRunning
	}
	r := &engineRun{engine: e, graceful: graceful, done: make(chan struct{}),
		free: e.cfg.Concurrency, results: make(chan error, e.cfg.Concurrency)}
	r.poll, r.stop = context.WithCancel(ctx)
	if graceful {
		ctx = context.WithoutCancel(ctx)
	}
	r.work, r.abort = context.WithCancel(ctx)
	l.current = r
	return r, nil
}

func (r *engineRun) finish(result *error) {
	l := &r.engine.life
	l.receiving.Store(false)
	l.healthy.Store(false)
	r.stop()
	r.workers.Wait()
	close(r.results)
	for err := range r.results {
		if err != nil {
			r.workerError(err)
		}
	}
	if r.drainErr != nil {
		*result = errors.Join(*result, r.drainErr)
	}
	r.abort()

	l.mu.Lock()
	defer l.mu.Unlock()
	l.stopped = l.stopped || r.graceful
	l.current = nil
	close(r.done)
}

// Start implements Gala's server lifecycle. It runs once, waking immediately
// on local publication. Cancellation stops claims and drains in-flight work.
// Use Run for restartable loops that should propagate cancellation to sends.
func (e *Engine) Start(ctx context.Context) (err error) {
	r, err := e.begin(ctx, true)
	if err != nil {
		return err
	}
	defer r.finish(&err)
	if n, ok := e.store.(PublishNotifier); ok {
		n.OnPublish(func(ids []string) {
			e.Wake()
			e.publishHints(ids)
		})
	}
	return r.loop()
}

// Stop permanently stops claims. If ctx expires it interrupts workers and
// returns ctx.Err(). Start returns once cleanup and all workers have finished.
func (e *Engine) Stop(ctx context.Context) error {
	l := &e.life
	l.mu.Lock()
	l.stopped = true
	r := l.current
	l.mu.Unlock()
	if r == nil {
		return nil
	}
	r.stop()
	select {
	case <-r.done:
		return r.drainErr
	case <-ctx.Done():
		r.abort()
		return ctx.Err()
	}
}

// Ready closes after the first poll of the first continuous run.
func (e *Engine) Ready() <-chan struct{} { return e.life.ready }

// Health reports whether the scheduler is running and its last claim succeeded.
func (e *Engine) Health() bool { return e.life.healthy.Load() }

// Wake requests a poll without waiting for the scheduler or holding a lease.
func (e *Engine) Wake() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}
