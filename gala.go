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
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"uuid"

	"github.com/apus-run/gala/registry"
	"github.com/apus-run/gala/server"
)

const (
	serviceStarting int32 = iota
	serviceReady
	serviceStopping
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
	readyState atomic.Int32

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
	if s.readyState.Load() != serviceReady {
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

// Run starts the service and coordinates its shutdown | Run 启动服务并协调停机。
func (s *Service) Run() (runErr error) {
	s.live.Store(true)
	defer func() {
		s.readyState.Store(serviceStopping)
		s.live.Store(false)
	}()

	run, cancelCleanup := newServiceRun(s)
	defer cancelCleanup()
	defer func() { runErr = run.runAfterStop(runErr) }()
	stopWatchingSignals := s.watchSignals()
	defer stopWatchingSignals()

	if proceed, err := run.runBeforeStart(); !proceed {
		return err
	}

	// Start observes lifecycle cancellation; request handlers keep their base until draining finishes.
	// Start 感知生命周期取消，在途请求的基础上下文则保留到排空结束。
	requestBase, cancelRequests := context.WithCancel(run.cleanupCtx)
	defer cancelRequests()
	transportCtx := server.WithRequestBaseContext(run.appCtx, requestBase)

	defer run.closeTasksStoppedIfUnstarted()
	defer run.closeBeforeStopDone()
	run.startServers(transportCtx)

	if !run.waitServersReady() {
		return run.rollbackStartup(nil)
	}
	if proceed, err := run.register(); !proceed {
		return err
	}
	if proceed, err := run.runAfterStart(); !proceed {
		return err
	}

	run.startTasks()
	run.watchShutdown()
	err := run.waitWorkers()
	return errors.Join(err, s.stopErr, run.taskStopErr)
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
