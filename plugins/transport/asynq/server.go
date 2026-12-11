package asynq

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"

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
	ErrNilServer        = errors.New("asynq transport: server is nil")
	ErrNilClient        = errors.New("asynq transport: client is nil")
	ErrMissingRedisConn = errors.New("asynq transport: redis connection option is required")
	ErrEmptyPattern     = errors.New("asynq transport: task pattern is empty")
	ErrNilHandler       = errors.New("asynq transport: handler is nil")
	ErrNilCodec         = errors.New("asynq transport: codec is nil")
	ErrNilTask          = errors.New("asynq transport: task is nil")
	ErrServerStarted    = errors.New("asynq transport: cannot register handler after start")
	ErrServerStopping   = errors.New("asynq transport: server is stopping")
)

type serverState uint8

const (
	stateStopped serverState = iota
	stateStarting
	stateRunning
	stateStopping
)

// workerRunner 解耦底层 *asynq.Server，支持离线单测与状态机属性测试。
type workerRunner interface {
	Start(context.Context, asynq.Handler) error
	Shutdown()
}

type runnerFactory func(asynq.RedisConnOpt, asynq.Config, time.Duration) workerRunner

func defaultRunnerFactory(opt asynq.RedisConnOpt, cfg asynq.Config, queueHealthTimeout time.Duration) workerRunner {
	client := opt.MakeRedisClient().(redis.UniversalClient)
	if cluster, ok := client.(*redis.ClusterClient); ok {
		if cfg.HealthCheckInterval <= 0 {
			cfg.HealthCheckInterval = time.Second
		}
		client = &queueHealthClient{ClusterClient: cluster, keys: queueProbeKeys(cfg.Queues), timeout: queueHealthTimeout}
	}
	return &redisWorker{Server: asynq.NewServerFromRedisClient(client, cfg), client: client}
}

// Probe the same pool the worker will use before it can dequeue a task.
type redisWorker struct {
	*asynq.Server
	client redis.UniversalClient
}

func (w *redisWorker) Start(ctx context.Context, handler asynq.Handler) error {
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- w.client.Ping(probe).Err() }()
	select {
	case err := <-result:
		if err != nil {
			return fmt.Errorf("asynq: Redis ping: %w", err)
		}
	case <-probe.Done():
		return probe.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return w.Server.Start(handler)
}

func (w *redisWorker) Shutdown() {
	w.Server.Shutdown()
	_ = w.client.Close()
}

// Server 将 hibiken/asynq Worker 适配为 gala server.Server。
type Server struct {
	opts          ServerOptions
	mux           *asynq.ServeMux
	runnerFactory runnerFactory

	mu            sync.Mutex
	state         serverState
	healthy       bool
	runner        workerRunner
	stopCh        chan struct{}
	startDone     chan struct{}
	stoppingDone  chan struct{}
	stopRequested bool
	cancelStartup context.CancelFunc
	cancelTasks   context.CancelFunc
	ready         chan struct{}
}

// NewServer 创建 Asynq Worker Server。
func NewServer(opts ...ServerOption) *Server {
	o := defaultServerOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return &Server{
		opts:          o,
		mux:           asynq.NewServeMux(),
		runnerFactory: defaultRunnerFactory,
		state:         stateStopped,
		ready:         make(chan struct{}),
	}
}

// Handle 注册原始 asynq.Handler，仅允许在未启动状态调用。
func (s *Server) Handle(pattern string, handler asynq.Handler, opts ...TaskOption) error {
	return s.handle(pattern, handler, applyTaskOptions(opts...).middlewares)
}

func (s *Server) handle(pattern string, handler asynq.Handler, taskMws []middleware.Middleware) error {
	if s == nil {
		return ErrNilServer
	}
	if pattern == "" {
		return ErrEmptyPattern
	}
	if handler == nil {
		return ErrNilHandler
	}

	wrapped := s.wrapHandler(handler, taskMws)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != stateStopped {
		return ErrServerStarted
	}
	s.mux.Handle(pattern, wrapped)
	return nil
}

// HandleFunc 注册原始任务处理函数。
func (s *Server) HandleFunc(pattern string, handler func(context.Context, *asynq.Task) error, opts ...TaskOption) error {
	if handler == nil {
		return ErrNilHandler
	}
	return s.Handle(pattern, asynq.HandlerFunc(handler), opts...)
}

func (s *Server) wrapHandler(next asynq.Handler, taskMws []middleware.Middleware) asynq.Handler {
	disableScope := s.opts.disableScope
	if n := len(s.opts.middlewares) + len(taskMws); n == 0 {
		return asynq.HandlerFunc(func(ctx context.Context, task *asynq.Task) error {
			if task == nil {
				return ErrNilTask
			}
			if !disableScope {
				ctx = scope.New(ctx)
			}
			return next.ProcessTask(ctx, task)
		})
	}

	allMws := make([]middleware.Middleware, 0, len(s.opts.middlewares)+len(taskMws))
	allMws = append(allMws, s.opts.middlewares...)
	allMws = append(allMws, taskMws...)
	endpoint := middleware.Chain(allMws[0], allMws[1:]...)(func(ctx context.Context, req any) (any, error) {
		task, ok := req.(*asynq.Task)
		if !ok || task == nil {
			return nil, ErrNilTask
		}
		return nil, next.ProcessTask(ctx, task)
	})

	return asynq.HandlerFunc(func(ctx context.Context, task *asynq.Task) error {
		if !disableScope {
			ctx = scope.New(ctx)
		}
		_, err := endpoint(ctx, task)
		return err
	})
}

// Each run has a separate cancellation signal. Keep Asynq's task context,
// including its deadline, metadata and any caller-supplied BaseContext.
func (s *Server) taskHandler() (asynq.Handler, context.CancelFunc) {
	tasks, cancelTasks := context.WithCancel(context.Background())
	handler := asynq.HandlerFunc(func(ctx context.Context, task *asynq.Task) error {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(tasks, cancel)
		defer stop()
		if err := tasks.Err(); err != nil {
			return err
		}
		if err := s.mux.ProcessTask(ctx, task); err != nil {
			return err
		}
		return ctx.Err()
	})
	return handler, cancelTasks
}

// Start 启动 Asynq Worker 并阻塞，直到 Stop 被调用或 ctx 取消。
func (s *Server) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	switch s.state {
	case stateRunning, stateStarting:
		s.mu.Unlock()
		return nil
	case stateStopping:
		s.mu.Unlock()
		return ErrServerStopping
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	if s.opts.redisErr != nil {
		err := s.opts.redisErr
		s.mu.Unlock()
		return err
	}
	if s.opts.redisConnOpt == nil {
		s.mu.Unlock()
		return ErrMissingRedisConn
	}

	s.state = stateStarting
	s.stopRequested = false
	startDone := make(chan struct{})
	stopCh := make(chan struct{})
	s.startDone = startDone
	s.stopCh = stopCh
	startup, cancelStartup := context.WithCancel(ctx)
	s.cancelStartup = cancelStartup
	cfg := s.opts.asynqConfig
	onHealth := cfg.HealthCheckFunc
	cfg.HealthCheckFunc = func(err error) {
		s.mu.Lock()
		if s.stopCh == stopCh && s.state == stateRunning {
			s.healthy = err == nil
		}
		s.mu.Unlock()
		if onHealth != nil {
			onHealth(err)
		}
	}
	s.mu.Unlock()

	runner := s.runnerFactory(s.opts.redisConnOpt, cfg, s.opts.queueHealthTimeout)
	handler, cancelTasks := s.taskHandler()
	err := runner.Start(startup, handler)
	cancelStartup()
	if err != nil {
		cancelTasks()
		runner.Shutdown()
	}

	s.mu.Lock()
	close(startDone)
	s.startDone = nil
	s.cancelStartup = nil
	if err != nil {
		s.state = stateStopped
		s.stopCh = nil
		s.mu.Unlock()
		return err
	}

	s.runner = runner
	s.cancelTasks = cancelTasks
	s.state = stateRunning
	if s.stopRequested {
		s.mu.Unlock()
		return s.Stop(context.Background())
	}

	s.healthy = true
	close(s.ready)
	s.mu.Unlock()

	base := server.RequestBaseContext(ctx)
	select {
	case <-stopCh:
		return nil
	case <-base.Done():
		cancelTasks()
		_ = s.Stop(context.Background())
		return base.Err()
	}
}

// Stop 优雅停止 Worker，超过调用方的停机期限时取消在途任务。
func (s *Server) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	for {
		s.mu.Lock()
		switch s.state {
		case stateStopped:
			s.mu.Unlock()
			return nil

		case stateStarting:
			s.stopRequested = true
			s.cancelStartup()
			ch := s.startDone
			s.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}

		case stateStopping:
			done := s.stoppingDone
			s.mu.Unlock()
			select {
			case <-done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}

		case stateRunning:
			s.state = stateStopping
			s.healthy = false
			stopCh := s.stopCh
			s.stopCh = nil
			runner := s.runner
			s.runner = nil
			cancelTasks := s.cancelTasks
			s.cancelTasks = nil
			done := make(chan struct{})
			s.stoppingDone = done
			s.mu.Unlock()

			if stopCh != nil {
				close(stopCh)
			}

			go func() {
				runner.Shutdown()
				cancelTasks()
				s.mu.Lock()
				s.state = stateStopped
				s.stoppingDone = nil
				s.ready = make(chan struct{})
				s.mu.Unlock()
				close(done)
			}()

			select {
			case <-done:
				return nil
			case <-ctx.Done():
				cancelTasks()
				return ctx.Err()
			}
		}
	}
}

// Close 实现 io.Closer。
func (s *Server) Close() error {
	return s.Stop(context.Background())
}

// Health 返回 Worker 当前是否健康运行。
func (s *Server) Health() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.healthy
}

// Ready 实现 server.Readier，Worker 就绪后关闭返回通道。
func (s *Server) Ready() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ready
}
