package safego

import (
	"context"
	"errors"
	"sync"
)

// NewPool creates a task pool that runs at most size functions concurrently.
// NewPool 创建最多同时运行 size 个任务的协程池。
func NewPool(size int) (*Pool, error) {
	if size <= 0 {
		return nil, errors.New("safego: pool size must be greater than 0")
	}
	return &Pool{size: size}, nil
}

// Pool runs batches of tasks. Each execution takes the pending tasks and
// waits for started tasks to finish. Add during execution queues the next batch.
// Concurrent executions on the same pool return an error.
// The zero value runs tasks sequentially. A Pool must not be copied after first use.
// Pool 的零值按顺序执行任务。首次使用后不可复制。
type Pool struct {
	size  int
	run   sync.Mutex
	mu    sync.Mutex
	tasks []func() error
}

// Add queues a task for the next batch.
func (p *Pool) Add(task func() error) {
	p.mu.Lock()
	p.tasks = append(p.tasks, task)
	p.mu.Unlock()
}

// Exec stops dispatching on the first error or cancellation.
func (p *Pool) Exec(ctx context.Context) error { return p.exec(ctx, false) }

// ExecAll continues after errors until cancellation and returns the first error.
func (p *Pool) ExecAll(ctx context.Context) error { return p.exec(ctx, true) }

func (p *Pool) exec(ctx context.Context, keepGoing bool) error {
	if !p.run.TryLock() {
		return errors.New("safego: pool already running")
	}
	defer p.run.Unlock()
	p.mu.Lock()
	pending := p.tasks
	p.tasks = nil
	p.mu.Unlock()

	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for range min(max(1, p.size), len(pending)) {
		wg.Go(func() {
			for {
				mu.Lock()
				if len(pending) == 0 || ctx.Err() != nil || (!keepGoing && firstErr != nil) {
					mu.Unlock()
					return
				}
				task := pending[0]
				pending = pending[1:]
				mu.Unlock()

				if err := RunE(task); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
				}
			}
		})
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}
