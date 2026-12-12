# transport/cron

将 `components/task/cron` 适配为 Gala 传输服务，实现 `server.Server`、`server.Readier` 与 `io.Closer` 契约。

让进程内 Cron 定时任务以标准 Gala Server 的形态运行：支持优雅停机排空在途任务与释放分布式锁租约、为每次触发自动派生受生命周期管理的 `context.Context` 与 `scope.New(ctx)` 隔离、复用 Gala 中间件链，并支持运行期动态增删任务。

## 安装

```bash
go get github.com/apus-run/gala/plugins/transport/cron
```

## 适用场景

- **轻量进程内周期作业**：缓存预热、定时清理过期数据、周期对账、指标汇总、状态巡检。
- **多副本互斥定时任务**：结合 `components/task/cron` 的 `WithLockerProvider`（分布式锁）与 `cron.SkipIfRunning`，在多实例部署下避免同一任务并发重入或重复执行。
- **与 `transport/asynq.Scheduler` 的选型边界**：
  - 任务逻辑就在当前服务内执行、不需要任务队列持久化与异步重试 → 选 **`transport/cron`**（零额外队列依赖，支持 `WithLockerProvider`）。
  - 需要把定时触发解耦为异步任务队列、由独立 Worker 池消费并支持失败重试/延迟/死信 → 选 **`transport/asynq` 的 `Scheduler` + `Server`**。

## 快速开始

```go
package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/apus-run/gala"
	taskcron "github.com/apus-run/gala/components/task/cron"
	galacron "github.com/apus-run/gala/plugins/transport/cron"
)

func main() {
	srv := galacron.NewServer(
		galacron.WithCronOptions(
			taskcron.WithLocation(time.Local),
		),
		galacron.WithErrorHandler(func(jobID string, err error) {
			slog.Error("cron job failed", "job_id", jobID, "err", err)
		}),
	)

	err := srv.Add(
		"cleanup-expired-sessions",
		"*/5 * * * *", // 分、时、日、月、星期，每五分钟执行一次
		func(ctx context.Context) error {
			// ctx 会在 Server Stop 时自动取消，便于长任务及时中断
			slog.Info("cleaning expired sessions")
			return nil
		},
		galacron.WithCronJobOptions(taskcron.SkipIfRunning()),
	)
	if err != nil {
		panic(err)
	}

	app := gala.New(gala.WithServers(srv))
	if err := app.Run(); err != nil {
		panic(err)
	}
}
```

## 核心能力与进阶用法

### 1. Server 级与单任务级中间件

每次任务触发都会按 **Server 级中间件（`WithMiddlewares`）→ 单任务级中间件（`WithJobMiddlewares`）→ `JobFunc(ctx)`** 的顺序执行（中间件在 `Add` 时预编译，无运行时重复组装开销）。中间件收到的 `req` 为 `jobID`（`string`），便于统一记录耗时、链路追踪、指标打点与 panic/错误治理。

```go
if err := srv.Add(
	"daily-report",
	"0 2 * * *",
	buildDailyReport,
	galacron.WithJobMiddlewares(traceMiddleware),
); err != nil {
	panic(err)
}
```

### 2. 运行期动态管理与观测

- `srv.Add(jobID, expr, fn, opts...)`：启动前或运行中均可动态新增或按 `jobID` 替换任务。
- `srv.Remove(jobID)` / `srv.RemoveAll()`：动态移除单个或全部任务。
- `srv.Jobs()` / `srv.Total()`：获取当前已注册任务快照与总数，可用于管理接口或健康检查展示。
- `srv.Cron()`：获取底层 `*cron.Cron` 实例，访问更细粒度的原生能力。

### 3. 生命周期上下文与优雅停机

- `Start(ctx)` 通过 `server.RequestBaseContext(ctx)` 派生运行期 `baseCtx`，避免 `gala.Service` 启动超时 `ctx` 误杀正在运行的定时任务。
- 父上下文取消时，`Start` 返回的错误包含取消原因及租约释放错误。释放失败后，再次调用 `Stop` 或 `Close` 重试，成功后可重新启动。
- `Stop(ctx)` 会先取消 `baseCtx` 通知所有在途任务退出，随后停止新触发并调用底层 `Shutdown` 等待在途任务排空及分布式锁租约释放。

## 多业务场景与调用示例

### 场景 1：多副本分布式互斥定时任务（日终对账 + 可中断分批扫描）

```go
srv := galacron.NewServer(
	galacron.WithCronOptions(
		taskcron.WithLocation(time.Local),
		taskcron.WithLockerProvider(redisLockerProvider), // 多副本仅允许一个实例抢锁执行
	),
	galacron.WithErrorHandler(func(jobID string, err error) {
		slog.Error("reconcile failed", "job_id", jobID, "err", err)
	}),
)

if err := srv.Add(
	"daily-reconcile",
	"30 1 * * *",
	func(ctx context.Context) error {
		var cursor int64
		for {
			// 响应 Stop(ctx) 触发的取消信号，确保优雅停机不超时
			if err := ctx.Err(); err != nil {
				return err
			}
			rows, next, err := fetchBatchOrders(ctx, cursor, 500)
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				return nil
			}
			if err := reconcileBatch(ctx, rows); err != nil {
				return err
			}
			cursor = next
		}
	},
	galacron.WithCronJobOptions(taskcron.SkipIfRunning()),
); err != nil {
	panic(err)
}
```

### 场景 2：统一观测中间件（耗时日志 + 指标统计）

```go
func cronMetricsMiddleware() middleware.Middleware {
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			jobID, _ := req.(string)
			start := time.Now()
			res, err := next(ctx, req)
			slog.Info("cron job finished",
				"job_id", jobID,
				"cost", time.Since(start),
				"ok", err == nil,
			)
			return res, err
		}
	}
}

srv := galacron.NewServer(
	galacron.WithMiddlewares(cronMetricsMiddleware()),
)
```

### 场景 3：管理后台动态热更新 / 启停定时任务

```go
// 运行期动态调整某个任务的触发频率（同 jobID 自动覆盖替换）
func updateJobSchedule(srv *galacron.Server, jobID, newExpr string) error {
	return srv.Add(jobID, newExpr, syncProductCache, galacron.WithCronJobOptions(taskcron.SkipIfRunning()))
}

// 运行期暂停某个任务并查询当前活跃清单
func pauseJob(srv *galacron.Server, jobID string) []taskcron.JobInfo {
	srv.Remove(jobID)
	return srv.Jobs()
}
```

## 配置项速查

### Server 选项

| 选项 | 默认值 | 说明 |
|---|---|---|
| `WithCron(c)` | 自动新建 | 注入外部已构造的 `*cron.Cron`（显式注入时忽略 `WithCronOptions`） |
| `WithCronOptions(opts...)` | 无 | 透传 `components/task/cron.Option`（如 `WithLocation`、`WithInterval`、`WithPanicHandler`、`WithLockerProvider`） |
| `WithMiddlewares(mws...)` | 无 | Server 级 Gala 中间件，按传入顺序由外向内执行 |
| `WithDisableScope(disable)` | `false` | 是否禁用单次触发自动套用的 `scope.New(ctx)` 隔离 |
| `WithErrorHandler(fn)` | `log.Printf` | 任务返回非 nil `error` 时的错误回调 |

### 单任务选项（`JobOption`）

| 选项 | 说明 |
|---|---|
| `WithCronJobOptions(opts...)` | 透传 `components/task/cron.JobOption`（如 `SkipIfRunning`） |
| `WithJobMiddlewares(mws...)` | 单任务级 Gala 中间件（位于 Server 级中间件内层） |

## API 与属性/方法速查

### 核心类型与哨兵错误

| 符号 | 说明 |
|---|---|
| `JobFunc` (`func(ctx context.Context) error`) | 受生命周期上下文与中间件保护的定时任务执行函数 |
| `ServerOption` (`func(*ServerOptions)`) | Cron 传输服务配置选项 |
| `JobOption` (`func(*jobOptions)`) | 单任务配置选项：`WithCronJobOptions`、`WithJobMiddlewares` |
| `ErrNilServer` / `ErrEmptyJobID` / `ErrNilHandler` / `ErrServerStopping` | 哨兵错误：服务为 nil / 任务 ID 为空 / 处理函数为 nil / 服务正在停机 |

### `Server` 方法

| 方法签名 | 说明 |
|---|---|
| `NewServer(opts ...ServerOption) *Server` | 创建 Cron 传输服务（未注入 `WithCron` 时自动创建 `cron.New(cronOpts...)`） |
| `(*Server).Cron() *cron.Cron` | 返回底层 `*cron.Cron` 实例（`s == nil` 返回 `nil`） |
| `(*Server).Add(jobID, expr string, fn JobFunc, opts ...JobOption) error` | 注册或按 `jobID` 替换定时任务，支持启动前与运行期动态调用 |
| `(*Server).Remove(jobID string)` | 按 ID 移除单个定时任务 |
| `(*Server).RemoveAll()` | 移除全部已注册定时任务 |
| `(*Server).Jobs() []cron.JobInfo` | 返回当前已注册任务的只读快照 |
| `(*Server).Total() int` | 返回当前已注册任务总数 |
| `(*Server).Start(ctx context.Context) error` | 基于 `server.RequestBaseContext(ctx)` 派生任务上下文、启动调度器并阻塞 |
| `(*Server).Stop(ctx context.Context) error` | 取消任务上下文、停止新触发，并在 `ctx` 预算内等待在途任务排空与分布式锁租约释放 |
| `(*Server).Close() error` | 实现 `io.Closer`，等价于 `Stop(context.Background())` |
| `(*Server).Health() bool` / `Ready() <-chan struct{}` | 健康状态与就绪通道（停机完成后重置 `Ready` 通道以支持再次启动） |

## 生产注意事项

- **务必响应 `ctx.Done()`**：长耗时定时任务应在循环或 IO 调用中传递并检查 `JobFunc` 传入的 `ctx`，确保 `Stop(ctx)` 触发优雅停机时能够及时收尾，避免超出停机预算。
- **多实例防重入**：多副本部署时，建议通过 `WithCronOptions(taskcron.WithLockerProvider(...))` 配置分布式锁，并在单任务上叠加 `taskcron.SkipIfRunning()` 防止单实例内重入。
- **错误可观测性**：默认 `errorHandler` 仅使用标准库 `log.Printf` 输出日志；生产环境建议通过 `WithErrorHandler` 接入结构化日志（`slog`）与告警指标。
