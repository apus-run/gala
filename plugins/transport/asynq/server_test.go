package asynq

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hibiken/asynq"
)

type fakeRunner struct {
	startErr      error
	startDelay    time.Duration
	shutdownBlock chan struct{}
	startCalls    atomic.Int32
	shutdownCalls atomic.Int32
	mu            sync.Mutex
	lastHandler   asynq.Handler
}

func (f *fakeRunner) Start(_ context.Context, h asynq.Handler) error {
	f.startCalls.Add(1)
	if f.startDelay > 0 {
		time.Sleep(f.startDelay)
	}
	if f.startErr != nil {
		return f.startErr
	}
	f.mu.Lock()
	f.lastHandler = h
	f.mu.Unlock()
	return nil
}

func (f *fakeRunner) Shutdown() {
	f.shutdownCalls.Add(1)
	if f.shutdownBlock != nil {
		<-f.shutdownBlock
	}
}

func TestServerLifecycleAndRestart(t *testing.T) {
	r := &fakeRunner{}
	srv := NewServer(
		WithRedisAddr("127.0.0.1:6379"),
		WithConcurrency(4),
		WithQueues(map[string]int{"critical": 6, "default": 3}),
		WithStrictPriority(true),
		WithShutdownTimeout(5*time.Second),
	)
	srv.runnerFactory = func(asynq.RedisConnOpt, asynq.Config, time.Duration) workerRunner { return r }

	if err := srv.HandleFunc("email:send", func(ctx context.Context, task *asynq.Task) error { return nil }); err != nil {
		t.Fatalf("HandleFunc failed: %v", err)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start(context.Background()) }()

	select {
	case <-srv.Ready():
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for Ready()")
	}
	if !srv.Health() {
		t.Fatal("expected Health() == true")
	}
	if err := srv.HandleFunc("late:task", func(context.Context, *asynq.Task) error { return nil }); !errors.Is(err, ErrServerStarted) {
		t.Fatalf("expected ErrServerStarted, got %v", err)
	}
	if err := srv.Stop(context.Background()); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
	if srv.Health() {
		t.Fatal("expected Health() == false after Stop")
	}

	go func() { errCh <- srv.Start(context.Background()) }()
	select {
	case <-srv.Ready():
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for Ready() on restart")
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("restarted Start returned error: %v", err)
	}
	if r.startCalls.Load() != 2 || r.shutdownCalls.Load() != 2 {
		t.Fatalf("unexpected calls: start=%d shutdown=%d", r.startCalls.Load(), r.shutdownCalls.Load())
	}
}

func TestStopTimeoutCancelsActiveTask(t *testing.T) {
	block := make(chan struct{})
	r := &fakeRunner{shutdownBlock: block}
	srv := NewServer(WithRedisAddr("127.0.0.1:6379"))
	srv.runnerFactory = func(asynq.RedisConnOpt, asynq.Config, time.Duration) workerRunner { return r }
	entered := make(chan context.Context, 1)
	if err := srv.HandleFunc("wait", func(ctx context.Context, _ *asynq.Task) error {
		entered <- ctx
		<-ctx.Done()
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	startDone := make(chan error, 1)
	go func() { startDone <- srv.Start(nil) }()
	<-srv.Ready()
	taskDone := make(chan error, 1)
	go func() { taskDone <- r.lastHandler.ProcessTask(t.Context(), asynq.NewTask("wait", nil)) }()
	work := <-entered

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if work.Err() != nil {
		t.Fatal("task canceled before shutdown")
	}
	if err := srv.Stop(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	select {
	case err := <-taskDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("task returned %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("task remained active after the shutdown deadline")
	}

	// Start while stopping must return ErrServerStopping.
	if err := srv.Start(context.Background()); !errors.Is(err, ErrServerStopping) {
		t.Fatalf("expected ErrServerStopping, got %v", err)
	}

	// Concurrent Stop while stopping with short timeout returns DeadlineExceeded.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel2()
	if err := srv.Stop(ctx2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded for concurrent Stop, got %v", err)
	}

	// Concurrent Stop waiting until shutdown completes returns nil.
	waitStop := make(chan error, 1)
	go func() { waitStop <- srv.Stop(nil) }()
	close(block)

	if err := <-waitStop; err != nil {
		t.Fatalf("expected nil from waiting Stop, got %v", err)
	}
	if err := <-startDone; err != nil {
		t.Fatalf("expected nil from Start, got %v", err)
	}
}

func TestServerOptionsAndValidationBranches(t *testing.T) {
	// defaultRunnerFactory smoke test (does not connect to Redis until Start).
	realRunner := defaultRunnerFactory(asynq.RedisClientOpt{Addr: "127.0.0.1:6379"}, asynq.Config{Concurrency: 1}, time.Second)
	if realRunner == nil {
		t.Fatal("expected non-nil defaultRunnerFactory result")
	}
	realRunner.Shutdown()

	var nilSrv *Server
	if err := nilSrv.Handle("a", asynq.HandlerFunc(func(context.Context, *asynq.Task) error { return nil })); !errors.Is(err, ErrNilServer) {
		t.Fatalf("expected ErrNilServer, got %v", err)
	}

	queues := map[string]int{"high": 9}
	srv := NewServer(
		nil,
		WithRedisConnOpt(asynq.RedisClientOpt{Addr: "127.0.0.1:6379"}),
		WithRedisURI("redis://127.0.0.1:6379/1"),
		WithConcurrency(6),
		WithQueues(queues),
		WithStrictPriority(true),
		WithShutdownTimeout(3*time.Second),
		WithAsynqConfig(asynq.Config{}),
	)
	if srv.opts.asynqConfig.Concurrency != 6 ||
		srv.opts.asynqConfig.Queues["high"] != 9 ||
		!srv.opts.asynqConfig.StrictPriority ||
		srv.opts.asynqConfig.ShutdownTimeout != 3*time.Second {
		t.Fatalf("WithAsynqConfig(zero) overwrote existing options: %+v", srv.opts.asynqConfig)
	}
	srv = NewServer(
		nil,
		WithRedisConnOpt(asynq.RedisClientOpt{Addr: "127.0.0.1:6379"}),
		WithRedisURI("redis://127.0.0.1:6379/1"),
		WithAsynqConfig(asynq.Config{Concurrency: 2, Queues: queues}),
		WithQueues(nil),
		WithCodec(nil),
	)
	if resolveCodec(srv.opts.codec, srv.opts.codecName) == nil {
		t.Fatal("expected default json codec preserved after WithCodec(nil)")
	}
	if err := srv.Handle("", asynq.HandlerFunc(func(context.Context, *asynq.Task) error { return nil })); !errors.Is(err, ErrEmptyPattern) {
		t.Fatalf("expected ErrEmptyPattern, got %v", err)
	}
	if err := srv.Handle("a", nil); !errors.Is(err, ErrNilHandler) {
		t.Fatalf("expected ErrNilHandler, got %v", err)
	}
	if err := srv.HandleFunc("a", nil); !errors.Is(err, ErrNilHandler) {
		t.Fatalf("expected ErrNilHandler from HandleFunc, got %v", err)
	}
	if err := srv.Stop(context.Background()); err != nil {
		t.Fatalf("Stop on stopped server should return nil, got %v", err)
	}

	// Nil task inside wrapHandler returns ErrNilTask.
	wrapped := srv.wrapHandler(asynq.HandlerFunc(func(context.Context, *asynq.Task) error { return nil }), nil)
	if err := wrapped.ProcessTask(context.Background(), nil); !errors.Is(err, ErrNilTask) {
		t.Fatalf("expected ErrNilTask, got %v", err)
	}

	// Missing redis conn.
	noRedis := NewServer()
	if err := noRedis.Start(context.Background()); !errors.Is(err, ErrMissingRedisConn) {
		t.Fatalf("expected ErrMissingRedisConn, got %v", err)
	}

	// Invalid Redis URI defers error to Start.
	badURI := NewServer(WithRedisURI("://invalid-uri"))
	if err := badURI.Start(context.Background()); err == nil {
		t.Fatal("expected error for invalid redis URI")
	}

	// Pre-canceled context returns ctx.Err().
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := srv.Start(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Runner Start error transitions back to stateStopped.
	boom := errors.New("start failed")
	failSrv := NewServer(WithRedisAddr("127.0.0.1:6379"))
	failSrv.runnerFactory = func(asynq.RedisConnOpt, asynq.Config, time.Duration) workerRunner {
		return &fakeRunner{startErr: boom}
	}
	if err := failSrv.Start(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("expected start boom, got %v", err)
	}
}

func TestAsynqConfigCanBeReused(t *testing.T) {
	shared := WithAsynqConfig(asynq.Config{})
	for i, queue := range []string{"orders", "mail"} {
		srv := NewServer(WithConcurrency(i+1), WithQueues(map[string]int{queue: 1}),
			WithStrictPriority(i == 0), WithShutdownTimeout(time.Duration(i+1)*time.Second), shared)
		cfg := srv.opts.asynqConfig
		if len(cfg.Queues) != 1 || cfg.Queues[queue] != 1 || cfg.Concurrency != i+1 ||
			cfg.StrictPriority != (i == 0) || cfg.ShutdownTimeout != time.Duration(i+1)*time.Second {
			t.Fatalf("config for %s inherited settings from another worker: %+v", queue, cfg)
		}
	}
}

func TestWorkerHealthTracksRedisAndForwardsChecks(t *testing.T) {
	var check func(error)
	var reported error
	srv := NewServer(WithRedisAddr("unused"), WithAsynqConfig(asynq.Config{
		HealthCheckFunc: func(err error) { reported = err },
	}))
	srv.runnerFactory = func(_ asynq.RedisConnOpt, cfg asynq.Config, _ time.Duration) workerRunner {
		check = cfg.HealthCheckFunc
		return &fakeRunner{}
	}
	done := make(chan error, 1)
	go func() { done <- srv.Start(t.Context()) }()
	<-srv.Ready()
	offline := errors.New("Redis offline")
	check(offline)
	if srv.Health() || reported != offline {
		t.Fatal("Redis failure was not reflected in Health and the configured callback")
	}
	check(nil)
	if !srv.Health() || reported != nil {
		t.Fatal("Redis recovery was not reflected in Health and the configured callback")
	}
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	check(nil)
	if srv.Health() {
		t.Fatal("late health check revived a stopped worker")
	}
}

func TestWorkerRequiresRedisBeforeReady(t *testing.T) {
	// A TCP listener that never speaks Redis must not make the worker ready.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	srv := NewServer(WithRedisAddr(lis.Addr().String()))
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	ready := srv.Ready()
	if err := srv.Start(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Start() = %v, want startup deadline", err)
	}
	if srv.Health() {
		t.Fatal("Redis probe failed but worker reported healthy")
	}
	select {
	case <-ready:
		t.Fatal("Redis probe failed but worker signaled ready")
	default:
	}
}

func TestStartIdempotentCtxCancelAndStopWhileStarting(t *testing.T) {
	// 1. Idempotent Start while running + ctx cancel triggers Stop.
	r1 := &fakeRunner{}
	srv1 := NewServer(WithRedisAddr("127.0.0.1:6379"))
	srv1.runnerFactory = func(asynq.RedisConnOpt, asynq.Config, time.Duration) workerRunner { return r1 }

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- srv1.Start(ctx) }()
	<-srv1.Ready()

	if err := srv1.Start(context.Background()); err != nil {
		t.Fatalf("idempotent Start while running should return nil, got %v", err)
	}

	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on ctx cancel, got %v", err)
	}

	// 2. Stop while stateStarting: timeout path + wait-for-startDone path.
	r2 := &fakeRunner{startDelay: 80 * time.Millisecond}
	srv2 := NewServer(WithRedisAddr("127.0.0.1:6379"))
	srv2.runnerFactory = func(asynq.RedisConnOpt, asynq.Config, time.Duration) workerRunner { return r2 }

	startCh := make(chan error, 1)
	go func() { startCh <- srv2.Start(context.Background()) }()

	time.Sleep(15 * time.Millisecond)
	// Idempotent Start while starting returns nil.
	if err := srv2.Start(context.Background()); err != nil {
		t.Fatalf("idempotent Start while starting should return nil, got %v", err)
	}

	// Short timeout Stop while starting returns DeadlineExceeded.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer shortCancel()
	if err := srv2.Stop(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded stopping while starting, got %v", err)
	}

	// Waiting Stop finishes after startDone closes and stopRequested triggers Stop.
	if err := srv2.Stop(context.Background()); err != nil {
		t.Fatalf("expected nil waiting Stop after starting, got %v", err)
	}
	if err := <-startCh; err != nil {
		t.Fatalf("expected nil from Start interrupted by stopRequested, got %v", err)
	}
}
