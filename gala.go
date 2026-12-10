// Package gala is the framework entry point: a Service that starts servers,
// registers the instance, and shuts everything down on signal | 框架入口：
// Service 启动各服务器、注册实例并在收到信号时优雅停止.
//
// # Usage | HTTP 服务与周期任务
//
// 用 [WithServers] 注册 HTTP 服务，用 [WithTasks] 注册 [Tick]，由 [Service.Run] 管理两者的启停。
// 下例按实例统计访问次数。每次上报完成后，随机等待 1.8 至 2.2 秒再执行下一次。
//
//	package main
//
//	import (
//		"context"
//		"log"
//		"net/http"
//		"sync/atomic"
//		"time"
//
//		"github.com/apus-run/gala"
//		galahttp "github.com/apus-run/gala/server/http"
//	)
//
//	func main() {
//		var pending atomic.Int64
//		mux := http.NewServeMux()
//		mux.HandleFunc("POST /visit", func(w http.ResponseWriter, _ *http.Request) {
//			pending.Add(1)
//			w.WriteHeader(http.StatusAccepted)
//		})
//		report := func(ctx context.Context) error {
//			if err := ctx.Err(); err != nil {
//				return err
//			}
//			if n := pending.Swap(0); n > 0 {
//				log.Printf("本轮访问 %d 次", n)
//			}
//			return nil
//		}
//
//		srv := galahttp.NewServer(galahttp.WithAddress("127.0.0.1:8080"), galahttp.WithHandler(mux))
//		const stopTimeout = 5 * time.Second
//		app := gala.New(
//			gala.WithName("visits"),
//			gala.WithServers(srv),
//			gala.WithStopTimeout(stopTimeout),
//			gala.WithTasks(&gala.Tick{
//				Name:          "report-visits",
//				Every:         2 * time.Second,
//				Jitter:        200 * time.Millisecond,
//				Run:           report,
//				RunOnShutdown: true,
//			}),
//			gala.AfterStop(func(ctx context.Context) error {
//				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
//				defer cancel()
//				return report(cleanup)
//			}),
//		)
//		if err := app.Run(); err != nil {
//			log.Fatal(err)
//		}
//	}
//
// 在已引入 Gala 的业务模块中将示例保存为 main.go，运行 go run . 启动服务。
// 在另一终端发送请求，服务会返回 202 Accepted。
//
//	curl -i -X POST http://127.0.0.1:8080/visit
//
// 按 Ctrl+C 时，RunOnShutdown 先上报一次，此时 HTTP 仍可能有在途请求。
// HTTP 正常排空后，[AfterStop] 用独立的清理期限上报剩余计数。
//
// # Notes | 说明
//
// New assembles the app from options; Run starts every server in an
// errgroup, registers the ServiceInstance with the configured registry once
// they are running, then blocks on the configured signals (SIGINT, SIGTERM,
// SIGQUIT by default) or until a server returns. Stop deregisters and cancels
// the context; a stopTimeout, when set, bounds how long servers get to drain.
// Endpoints default to what the servers expose as server.Endpointer. The
// package also carries typed context metadata (trace ID, user ID, color tag)
// and build Info helpers overridden via -ldflags. WithTasks registers
// background tasks that start after the servers and the afterStart hooks and
// stop before the servers during shutdown. Each task Stop gets its own cleanup
// context: it carries the application context values but not its cancellation,
// and its budget is taskStopTimeout when set, otherwise stopTimeout when set,
// otherwise a 30s default. Nil tasks are ignored.
// New 按选项组装应用；Run 在 errgroup 中启动所有服务器，就绪后向配置的 registry
// 注册 ServiceInstance，随后阻塞等待信号（默认 SIGINT、SIGTERM、SIGQUIT）或任一
// 服务器返回。Stop 注销实例并取消 context；设置 stopTimeout 时限定服务器的排水
// 时间。未显式配置时端点取各 server 的 Endpointer 实现。包内还提供类型化的
// context 元数据（trace ID、user ID、color tag）与可用 -ldflags 覆盖的构建 Info。
// WithTasks 注册的后台任务在服务器与 afterStart 钩子之后启动，并在停机时先于
// 服务器停止。每个任务的 Stop 获得独立的清理 context：它携带应用 context 的值
// 但不继承其取消信号，预算优先取 taskStopTimeout，其次 stopTimeout，两者都未
// 设置时默认 30s。nil 任务会被忽略。
//
// # Features | 功能
//
// - Run / Stop lifecycle with before/after hooks | 带 before/after 钩子的 Run / Stop 生命周期
// - Servers managed in an errgroup | errgroup 托管的多个服务器
// - Background tasks ordered around the server lifecycle | 围绕服务器生命周期有序启停的后台任务
// - Per-task stop budgets with WithTaskStopTimeout | 通过 WithTaskStopTimeout 为每个后台任务设置停止预算
// - Optional registry with registration timeout | 可选服务注册与注册超时
// - WithTraceID / WithUserID / WithColorTag context helpers | context 元数据助手
// - Version Info with build metadata | 携带构建元数据的版本 Info
package gala

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"golang.org/x/sync/errgroup"

	"github.com/apus-run/gala/registry"
	"github.com/apus-run/gala/server"
)

// Service is the application lifecycle manager | Service 是应用生命周期管理器.
type Service struct {
	opts   *Options
	ctx    context.Context
	cancel context.CancelFunc

	mux        sync.Mutex
	instance   *registry.ServiceInstance
	registered bool
	regCancel  context.CancelFunc
	regDone    chan struct{}

	live       atomic.Bool
	readyState atomic.Int32 // 0=starting, 1=ready, 2=stopping/stopped

	stopOnce sync.Once
	stopErr  error
}

// New create an application lifecycle manager | New 创建应用生命周期管理器.
func New(opts ...Option) *Service {
	options := NewOptions(opts...)
	if options.id == "" {
		options.id = uuid.NewV4().String()
	}

	ctx, cancel := context.WithCancel(options.context)
	return &Service{
		ctx:    ctx,
		cancel: cancel,
		opts:   options,
	}
}

// ID returns app instance id | ID 返回应用实例 id.
func (s *Service) ID() string { return s.opts.id }

// Name returns service name | Name 返回服务名.
func (s *Service) Name() string { return s.opts.name }

// Version returns app version | Version 返回应用版本.
func (s *Service) Version() string { return s.opts.version }

// Live reports whether the service is currently running | Live 报告服务是否处于运行中.
func (s *Service) Live() bool { return s.live.Load() }

// Ready reports whether the service has finished startup, is not draining or
// stopping, and every configured server reports healthy.
// Ready 报告服务是否已完成启动、未进入排空或停机阶段，且所有服务器均健康.
func (s *Service) Ready() bool {
	if s.readyState.Load() != 1 {
		return false
	}
	for _, srv := range s.opts.servers {
		if srv == nil {
			continue
		}
		if !srv.Health() {
			return false
		}
	}
	return true
}

func (s *Service) deregister(ctx context.Context, instance *registry.ServiceInstance) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.opts.registryTimeout)
	defer cancel()
	return s.opts.registry.Deregister(ctx, instance)
}

// Metadata returns a defensive copy of service metadata | Metadata 返回服务元数据的防御性拷贝.
func (s *Service) Metadata() map[string]string { return maps.Clone(s.opts.metadata) }

// Endpoint returns a defensive copy of endpoints | Endpoint 返回端点列表的防御性拷贝.
func (s *Service) Endpoint() []string {
	s.mux.Lock()
	defer s.mux.Unlock()
	if s.instance != nil {
		return slices.Clone(s.instance.Endpoints)
	}
	if len(s.opts.endpoints) == 0 {
		return nil
	}
	endpoints := make([]string, 0, len(s.opts.endpoints))
	for _, e := range s.opts.endpoints {
		if e == nil {
			continue
		}
		endpoints = append(endpoints, e.String())
	}
	return endpoints
}

// Run executes all OnStart hooks registered with the application's Lifecycle | Run 执行应用 Lifecycle 中注册的所有 OnStart 钩子.
func (s *Service) Run() (runErr error) {
	s.live.Store(true)
	defer func() {
		s.readyState.Store(2)
		s.live.Store(false)
	}()
	c := ServiceContextKey.NewContext(s.ctx, s)
	eg, ctx := errgroup.WithContext(c)
	wg := sync.WaitGroup{}
	var taskStopErr error
	stopping := func() bool { return s.readyState.Load() >= 2 || ctx.Err() != nil }
	startupErr := func(err error) error {
		if stopping() && onlyCanceled(err) {
			return nil
		}
		return err
	}

	// tasks is the nil-free view of the configured tasks. A nil Task interface
	// must never be invoked through Start or Stop.
	// tasks 是已配置任务去除 nil 后的视图；nil Task 接口绝不能通过 Start 或
	// Stop 被调用。
	tasks := make([]Task, 0, len(s.opts.tasks))
	for _, task := range s.opts.tasks {
		if task != nil {
			tasks = append(tasks, task)
		}
	}

	// WithoutCancel drops a deadline as well as cancellation; keep the
	// caller's deadline so a WithContext deadline still bounds transport drain
	// when WithStopTimeout is unset.
	// WithoutCancel 同时丢弃截止时间与取消信号；保留调用方截止时间，使未设置
	// WithStopTimeout 时 WithContext 的截止时间仍能约束传输服务的排水。
	detached := context.WithoutCancel(s.opts.context)
	if deadline, ok := s.opts.context.Deadline(); ok {
		var cancel context.CancelFunc
		detached, cancel = context.WithDeadline(detached, deadline)
		defer cancel()
	}
	cleanupBase := ServiceContextKey.NewContext(detached, s)
	defer func() {
		afterStopCtx := cleanupBase
		if s.opts.stopTimeout > 0 {
			var cancel context.CancelFunc
			afterStopCtx, cancel = context.WithTimeout(cleanupBase, s.opts.stopTimeout)
			defer cancel()
		}
		for _, fn := range s.opts.afterStop {
			if fn == nil {
				continue
			}
			runErr = errors.Join(runErr, fn(afterStopCtx))
		}
	}()
	if len(s.opts.signals) > 0 {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, s.opts.signals...)
		watchDone := make(chan struct{})
		signalWatchDone := make(chan struct{})
		go func() {
			defer close(signalWatchDone)
			select {
			case <-ch:
				s.Stop()
			case <-watchDone:
			}
		}()
		defer func() {
			signal.Stop(ch)
			close(watchDone)
			<-signalWatchDone
		}()
	}
	closeUnstartedServers := func(startIdx int) error {
		var errs []error
		for _, srv := range s.opts.servers[startIdx:] {
			if closer, ok := srv.(io.Closer); ok {
				if err := closer.Close(); err != nil {
					errs = append(errs, err)
				}
			}
		}
		return errors.Join(errs...)
	}
	for _, fn := range s.opts.beforeStart {
		if fn == nil {
			continue
		}
		if stopping() {
			cleanupErr := s.stop(true)
			return errors.Join(startupErr(s.ctx.Err()), cleanupErr, closeUnstartedServers(0))
		}
		if err := fn(c); err != nil {
			cause := startupErr(err)
			cleanupErr := s.stop(true)
			if cause == nil {
				cause = startupErr(s.ctx.Err())
			}
			return errors.Join(cause, cleanupErr, closeUnstartedServers(0))
		}
	}
	// Start observes lifecycle cancellation; request handlers keep their base until draining finishes.
	// Start 感知生命周期取消，在途请求的基础上下文则保留到排空结束。
	requestBase, cancelRequests := context.WithCancel(cleanupBase)
	defer cancelRequests()
	transportCtx := server.WithRequestBaseContext(c, requestBase)

	// tasksStopped is closed once task shutdown finishes, or immediately when no
	// tasks are configured. The server stop goroutines wait for it, so tasks
	// stop before the transports they may depend on.
	// tasksStopped 在任务停止完成后关闭，未配置任务时立即关闭。服务器的停止
	// goroutine 会等待它，从而让任务先于其可能依赖的传输服务停止。
	tasksStopped := make(chan struct{})
	var tasksStoppedOnce sync.Once
	closeTasksStopped := func() {
		tasksStoppedOnce.Do(func() { close(tasksStopped) })
	}
	if len(tasks) == 0 {
		closeTasksStopped()
	}

	// tasksStarted guards the early-return paths below: if Run returns before
	// the task goroutines are launched, no task will ever stop, yet the channel
	// must still be closed to keep the server stop goroutines from blocking
	// forever on it should the context be canceled later.
	// tasksStarted 约束下面的提前返回路径：若 Run 在任务 goroutine 启动前返回，
	// 任务永远不会停止，但仍须关闭通道，避免 context 之后被取消时服务器的停止
	// goroutine 永久阻塞。
	tasksStarted := false
	defer func() {
		if !tasksStarted {
			closeTasksStopped()
		}
	}()

	// stopDone is closed after beforeStop hooks and deregistration finish, so
	// servers stop only after cleanup/deregistration even on crash-triggered shutdown.
	// stopDone 在 beforeStop 钩子与注销完成后关闭，确保即使异常触发停机，服务器也在
	// 清理与注销之后才停止。
	stopDone := make(chan struct{})
	var stopDoneOnce sync.Once
	closeStopDone := func() {
		stopDoneOnce.Do(func() { close(stopDone) })
	}
	defer closeStopDone()

	serverStopErrs := make([]error, len(s.opts.servers))
	startedServers := 0
	for i, srv := range s.opts.servers {
		if s.readyState.Load() >= 2 || s.ctx.Err() != nil {
			break
		}
		startedServers++
		if srv == nil {
			continue
		}
		eg.Go(func() error {
			<-ctx.Done()   // wait for stop signal | 等待停止信号
			<-stopDone     // beforeStop and deregistration finish first | 先完成 beforeStop 与注销
			<-tasksStopped // tasks stop before their transports | 任务先于传输服务停止
			stopCtx := cleanupBase
			if s.opts.stopTimeout > 0 {
				var cancel context.CancelFunc
				stopCtx, cancel = context.WithTimeout(stopCtx, s.opts.stopTimeout)
				defer cancel()
			}
			serverStopErrs[i] = srv.Stop(stopCtx)
			return nil
		})
		wg.Add(1)
		eg.Go(func() error {
			wg.Done() // here is to ensure core start has begun running before register, so defer is not needed | 这里确保核心启动先于注册开始运行，因此无需 defer
			err := srv.Start(transportCtx)
			if err == nil && !stopping() {
				return errors.New("gala: server exited unexpectedly")
			}
			return startupErr(err)
		})
	}
	wg.Wait()
	waitWorkers := func() error {
		err := eg.Wait()
		if err == nil {
			err = startupErr(s.ctx.Err())
		}
		return errors.Join(err, errors.Join(serverStopErrs...))
	}
	shutdownStartedServers := func(cause error) error {
		cleanupErr := s.stop(true)
		closeStopDone()
		closeTasksStopped()
		return errors.Join(cause, cleanupErr, closeUnstartedServers(startedServers), waitWorkers())
	}
	// Wait for servers implementing server.Readier to bind and enter Serve
	// before advertising the instance in the registry.
	// 等待实现 server.Readier 的服务器完成监听并进入 Serve 后再向注册中心注册。
	for _, srv := range s.opts.servers {
		if r, ok := srv.(server.Readier); ok {
			select {
			case <-r.Ready():
			case <-ctx.Done():
				return shutdownStartedServers(nil)
			}
		}
	}
	if stopping() {
		return shutdownStartedServers(nil)
	}
	instance, err := s.registryService()
	if err != nil {
		return shutdownStartedServers(err)
	}
	s.mux.Lock()
	s.instance = instance
	s.mux.Unlock()
	if s.opts.registry != nil {
		s.mux.Lock()
		if stopping() {
			s.mux.Unlock()
			return shutdownStartedServers(nil)
		}
		rctx, rcancel := context.WithTimeout(ctx, s.opts.registryTimeout)
		regDone := make(chan struct{})
		s.regCancel = rcancel
		s.regDone = regDone
		s.mux.Unlock()

		err = s.opts.registry.Register(rctx, instance)
		rcancel()

		s.mux.Lock()
		lateDereg := s.regCancel == nil
		s.regCancel = nil
		s.regDone = nil
		if err != nil {
			s.mux.Unlock()
			close(regDone)
			return shutdownStartedServers(startupErr(err))
		}
		if lateDereg {
			s.mux.Unlock()
			close(regDone)
			cleanupErr := s.stop(true)
			deregErr := s.deregister(c, instance)
			closeStopDone()
			closeTasksStopped()
			return errors.Join(deregErr, cleanupErr, waitWorkers())
		}
		s.registered = true
		s.mux.Unlock()
		close(regDone)
	}
	for _, fn := range s.opts.afterStart {
		if fn == nil {
			continue
		}
		if stopping() {
			return shutdownStartedServers(nil)
		}
		if err = fn(ctx); err != nil {
			return shutdownStartedServers(startupErr(err))
		}
	}
	if stopping() {
		return shutdownStartedServers(nil)
	}

	// Tasks start only after the transports are running and the afterStart
	// hooks have completed, so their jobs can use the app context and the
	// registered services. One goroutine both starts and stops them: the start
	// pass finishes (or fails) before any Stop runs, so a shutdown racing with
	// startup can never leave a task started after its Stop. It is the only
	// closer of tasksStopped once tasks exist.
	// 任务仅在传输服务已启动且 afterStart 钩子完成后启动，使其作业可以使用应用
	// context 与已注册的服务。由同一个 goroutine 负责启停：启动阶段结束（或失败）
	// 后才执行任何 Stop，因此与启动竞争的停机不会让任务在 Stop 之后又被启动。
	// 任务存在时它是 tasksStopped 的唯一关闭者。
	if len(tasks) > 0 {
		tasksStarted = true
		eg.Go(func() error {
			var startErr error
			for _, task := range tasks {
				if stopping() {
					// Shutdown was requested before this task started; do not
					// start new work. Stop below still runs for every task.
					// 该任务启动前已请求停机：不再启动新工作。下面的 Stop 仍会
					// 对每个任务执行。
					break
				}
				// Start sequentially in option order. A failure skips the
				// remaining starts and is returned after stopping everything.
				// 按选项顺序依次启动。失败时跳过剩余启动，并在全部停止后返回错误。
				if err := task.Start(c); err != nil {
					startErr = startupErr(err)
					break
				}
			}

			if startErr == nil && ctx.Err() == nil {
				s.readyState.CompareAndSwap(0, 1)
				<-ctx.Done() // signal, Stop, or a failing goroutine triggered shutdown | 由信号、Stop 或失败的 goroutine 触发停机
			}

			// Stop sequentially in option order. Every task gets its own
			// deadline-bounded context derived from cleanupBase, so a task that
			// exhausts its budget cannot starve the tasks stopped after it.
			// Cancel happens after the call, never deferred inside the loop.
			// Every Stop error is recorded: a context.Canceled reported by a
			// task is a cleanup failure, not the normal signal path.
			// 按选项顺序依次停止。每个任务都获得从 cleanupBase 派生的独立、带截止
			// 时间的 context，因此耗尽预算的任务不会饿死其后停止的任务。cancel 在
			// 调用之后执行，绝不在循环中 defer。每个 Stop 错误都会被收集：任务返回
			// 的 context.Canceled 属于清理失败，而非正常的信号停机路径。
			taskTimeout := s.opts.effectiveTaskStopTimeout()
			var errs []error
			for _, task := range tasks {
				stopCtx, cancel := context.WithTimeout(cleanupBase, taskTimeout)
				if err := task.Stop(stopCtx); err != nil {
					errs = append(errs, err)
				}
				cancel()
			}
			taskStopErr = errors.Join(errs...)
			closeTasksStopped()

			return startErr
		})
	} else if ctx.Err() == nil {
		s.readyState.CompareAndSwap(0, 1)
	}

	eg.Go(func() error {
		defer closeStopDone()
		<-ctx.Done()
		// Ensure beforeStop hooks and deregistration run even when
		// shutdown is triggered by a server/task failure or external
		// context cancellation rather than Stop() / OS signal.
		// 确保由服务/任务异常或外部 context 取消触发停机时，同样执行
		// beforeStop 钩子与注册中心注销。
		s.stop(true)
		return nil
	})
	err = waitWorkers()
	return errors.Join(err, s.stopErr, taskStopErr)
}

// onlyCanceled reports whether every leaf in a wrapped or joined error is context.Canceled.
func onlyCanceled(err error) bool {
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		children := e.Unwrap()
		for _, child := range children {
			if !onlyCanceled(child) {
				return false
			}
		}
		return len(children) > 0
	case interface{ Unwrap() error }:
		return onlyCanceled(e.Unwrap())
	default:
		return errors.Is(err, context.Canceled)
	}
}

// Stop gracefully stops the application. It is idempotent and safe to call
// concurrently: beforeStop hooks, deregistration, and any configured drain
// delay execute at most once. Because Stop waits for shutdown hooks,
// deregistration, and (when drainDelay is set) any in-flight registration to
// settle, callers must not invoke Stop synchronously from inside Register,
// Deregister, or BeforeStop callbacks; return an error from Register or call
// Stop in a separate goroutine instead.
// Stop 优雅地停止应用。幂等且支持并发调用：beforeStop 钩子、注销实例与排空延迟
// 最多各执行一次。由于 Stop 会等待停机钩子、注销以及（配置排空延迟时的）在途注册收敛，
// 调用方不应在 Register、Deregister 或 BeforeStop 回调内同步调用 Stop；如需中止启动，
// 请直接在 Register 中返回错误或在独立 goroutine 中调用 Stop。
func (s *Service) Stop() error {
	return s.stop(false)
}

func (s *Service) stop(skipDrain bool) error {
	s.stopOnce.Do(func() {
		s.readyState.Store(2)
		if s.cancel != nil {
			defer s.cancel()
		}
		drain := !skipDrain && s.opts.drainDelay > 0
		s.mux.Lock()
		rcancel := s.regCancel
		regDone := s.regDone
		if !drain && rcancel != nil {
			s.regCancel = nil
		}
		s.mux.Unlock()
		if rcancel != nil {
			rcancel()
		}

		var errs []error
		detached := ServiceContextKey.NewContext(context.WithoutCancel(s.ctx), s)
		budget := s.opts.stopTimeout
		if budget <= 0 {
			budget = 30 * time.Second
		}
		deadline := time.Now().Add(budget)
		if parent, ok := s.ctx.Deadline(); ok && parent.Before(deadline) {
			deadline = parent
		}
		hookCtx, cancel := context.WithDeadline(detached, deadline)
		for _, fn := range s.opts.beforeStop {
			if fn == nil {
				continue
			}
			if err := fn(hookCtx); err != nil {
				errs = append(errs, err)
			}
		}
		cancel()

		if drain && regDone != nil {
			<-regDone
		}

		s.mux.Lock()
		registered := s.registered
		s.registered = false
		instance := s.instance
		s.mux.Unlock()
		if registered {
			if err := s.deregister(detached, instance); err != nil {
				errs = append(errs, err)
			}
		}

		if drain {
			timer := time.NewTimer(s.opts.drainDelay)
			select {
			case <-timer.C:
			case <-s.ctx.Done():
				timer.Stop()
			}
		}

		s.stopErr = errors.Join(errs...)
	})
	return s.stopErr
}

func (s *Service) registryService() (*registry.ServiceInstance, error) {
	endpoints := make([]string, 0, len(s.opts.endpoints))
	for _, e := range s.opts.endpoints {
		if e == nil {
			continue
		}
		endpoints = append(endpoints, e.String())
	}
	if len(endpoints) == 0 {
		for _, srv := range s.opts.servers {
			if r, ok := srv.(server.Endpointer); ok {
				e, err := r.Endpoint()
				if err != nil {
					return nil, err
				}
				endpoints = append(endpoints, e.String())
			}
		}
	}
	return &registry.ServiceInstance{
		ID:        s.opts.id,
		Name:      s.opts.name,
		Version:   s.opts.version,
		Metadata:  maps.Clone(s.opts.metadata),
		Endpoints: endpoints,
	}, nil
}
