// Package cron adapts components/task/cron to Gala's server.Server lifecycle |
// cron 包将 components/task/cron 适配为 Gala 的 server.Server 生命周期。
package cron

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/apus-run/gala/components/task/cron"
	"github.com/apus-run/gala/pkg/scope"
	"github.com/apus-run/gala/server"
	"github.com/apus-run/gala/server/middleware"
)

var (
	_ server.Server  = (*Server)(nil)
	_ server.Readier = (*Server)(nil)
	_ io.Closer      = (*Server)(nil)
)

// 哨兵错误。
var (
	ErrNilServer      = errors.New("cron transport: server is nil")
	ErrEmptyJobID     = errors.New("cron transport: job id is empty")
	ErrNilHandler     = errors.New("cron transport: handler is nil")
	ErrServerStopping = errors.New("cron transport: server is stopping")
)

// JobFunc 是受生命周期上下文与中间件保护的定时任务执行函数。
type JobFunc func(ctx context.Context) error

type serverState uint8

const (
	stateStopped serverState = iota
	stateRunning
	stateStopping
)

type cronEngine interface {
	Start()
	Shutdown(ctx context.Context) error
	Add(jobID, cronExpr string, run func(), opts ...cron.JobOption) error
	Remove(jobID string)
	RemoveAll()
	Jobs() []cron.JobInfo
	Total() int
}

// Server 将 components/task/cron 适配为 gala server.Server。
type Server struct {
	opts   ServerOptions
	cron   *cron.Cron
	engine cronEngine

	mu         sync.Mutex
	state      serverState
	healthy    bool
	baseCtx    context.Context
	baseCancel context.CancelFunc
	stopCh     chan struct{}
	shutdown   *shutdownCycle
	ready      chan struct{}
}

// Each caller observes the result of the shutdown it joined, even if a
// later Stop has already retried a failed lease release.
type shutdownCycle struct {
	done chan struct{}
	err  error
}

// NewServer 创建 Cron 传输服务。
func NewServer(opts ...ServerOption) *Server {
	o := ServerOptions{
		errorHandler: defaultErrorHandler,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	c := o.cron
	if c == nil {
		c = cron.New(o.cronOpts...)
	}

	return &Server{
		opts:    o,
		cron:    c,
		engine:  c,
		state:   stateStopped,
		baseCtx: context.Background(),
		ready:   make(chan struct{}),
	}
}

// Cron 返回底层 *cron.Cron 实例（s 为 nil 时返回 nil）。
func (s *Server) Cron() *cron.Cron {
	if s == nil {
		return nil
	}
	return s.cron
}

// Add 注册定时任务；支持在启动前或运行期动态添加/替换。
func (s *Server) Add(jobID, expr string, fn JobFunc, opts ...JobOption) error {
	if s == nil {
		return ErrNilServer
	}
	if jobID == "" {
		return ErrEmptyJobID
	}
	if fn == nil {
		return ErrNilHandler
	}

	jo := applyJobOptions(opts...)
	wrapped := s.wrapJob(jobID, fn, jo.middlewares)
	return s.engine.Add(jobID, expr, wrapped, jo.cronOpts...)
}

// Remove 按 ID 移除单个定时任务。
func (s *Server) Remove(jobID string) {
	if s == nil || jobID == "" {
		return
	}
	s.engine.Remove(jobID)
}

// RemoveAll 移除全部定时任务。
func (s *Server) RemoveAll() {
	if s == nil {
		return
	}
	s.engine.RemoveAll()
}

// Jobs 返回已注册任务的快照。
func (s *Server) Jobs() []cron.JobInfo {
	if s == nil {
		return nil
	}
	return s.engine.Jobs()
}

// Total 返回已注册任务总数。
func (s *Server) Total() int {
	if s == nil {
		return 0
	}
	return s.engine.Total()
}

func (s *Server) wrapJob(jobID string, fn JobFunc, jobMws []middleware.Middleware) func() {
	disableScope := s.opts.disableScope
	errHandler := s.opts.errorHandler

	var run func(context.Context) error
	if n := len(s.opts.middlewares) + len(jobMws); n == 0 {
		run = fn
	} else {
		allMws := make([]middleware.Middleware, 0, n)
		allMws = append(allMws, s.opts.middlewares...)
		allMws = append(allMws, jobMws...)
		endpoint := middleware.Chain(allMws[0], allMws[1:]...)(func(ctx context.Context, _ any) (any, error) {
			return nil, fn(ctx)
		})
		run = func(ctx context.Context) error {
			_, err := endpoint(ctx, jobID)
			return err
		}
	}

	return func() {
		ctx := s.currentBaseCtx()
		if !disableScope {
			ctx = scope.New(ctx)
		}
		if err := run(ctx); err != nil && errHandler != nil {
			errHandler(jobID, err)
		}
	}
}

func (s *Server) currentBaseCtx() context.Context {
	s.mu.Lock()
	ctx := s.baseCtx
	s.mu.Unlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// Start 启动 Cron 调度器并阻塞，直到 Stop、Close 被调用或 ctx 取消。
func (s *Server) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	switch s.state {
	case stateRunning:
		s.mu.Unlock()
		return nil
	case stateStopping:
		s.mu.Unlock()
		return ErrServerStopping
	}
	if s.shutdown != nil && s.shutdown.err != nil {
		err := s.shutdown.err
		s.mu.Unlock()
		return err
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}

	base := server.RequestBaseContext(ctx)
	baseCtx, baseCancel := context.WithCancel(base)
	stopCh := make(chan struct{})
	s.baseCtx = baseCtx
	s.baseCancel = baseCancel
	s.stopCh = stopCh
	s.shutdown = nil
	s.state = stateRunning
	s.healthy = true
	s.engine.Start()
	close(s.ready)
	s.mu.Unlock()

	select {
	case <-stopCh:
		return nil
	case <-base.Done():
		return errors.Join(base.Err(), s.stop(context.Background(), stopCh))
	}
}

// Stop 优雅停止调度器：取消任务上下文、停止新触发并等待在途任务排空与租约释放。
func (s *Server) Stop(ctx context.Context) error {
	return s.stop(ctx, nil)
}

func (s *Server) stop(ctx context.Context, run chan struct{}) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	// Cancellation from an older Start must never stop a restarted server.
	if run != nil && s.stopCh != run {
		s.mu.Unlock()
		return nil
	}
	cycle := s.shutdown
	if s.state != stateStopping {
		if s.state == stateStopped && (cycle == nil || cycle.err == nil) {
			s.mu.Unlock()
			return nil
		}
		// A failed Shutdown retains the lease in the engine. Retry just the
		// drain/release step, without closing the same channels twice.
		if s.state == stateRunning {
			s.healthy = false
			s.baseCancel()
			s.baseCancel = nil
			close(s.stopCh)
			s.ready = make(chan struct{})
		}
		s.state = stateStopping
		cycle = &shutdownCycle{done: make(chan struct{})}
		s.shutdown = cycle
		go func() {
			err := s.engine.Shutdown(context.Background())
			s.mu.Lock()
			cycle.err = err
			s.state = stateStopped
			s.baseCtx = context.Background()
			close(cycle.done)
			s.mu.Unlock()
		}()
	}
	s.mu.Unlock()
	select {
	case <-cycle.done:
		return cycle.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close 实现 io.Closer。
func (s *Server) Close() error {
	return s.Stop(context.Background())
}

// Health 返回调度器当前是否健康运行。
func (s *Server) Health() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.healthy
}

// Ready 实现 server.Readier，调度器就绪后关闭返回通道。
func (s *Server) Ready() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ready
}
