# transport/asynq

将 `hibiken/asynq` 的 **Worker（`Server`）** 与 **周期调度器（`Scheduler`）** 适配为 Gala 传输服务，均实现 `server.Server`、`server.Readier` 与 `io.Closer` 契约。

提供强类型泛型任务注册与投递（`RegisterHandler[T]` / `NewTask[T]` / `Enqueue[T]` / `RegisterPeriodicTask[T]`）、任务结果轮询（`WaitResult`）、Gala 中间件与 `scope.New` 隔离，以及面向 Redis Cluster 的槽位写探测与拓扑自动刷新。

## 安装

```bash
go get github.com/apus-run/gala/plugins/transport/asynq
```

## 适用场景

- **可靠异步后台任务**：发送邮件/短信、导出报表、图片/视频转码、第三方 Webhook 回调、订单超时关单（延迟执行 + 指数退避重试 + 死信归档）。
- **多优先级队列与并发隔离**：将 `critical`、`default`、`low` 队列按权重或严格优先级分配给 Worker 池处理。
- **分布式周期任务投递（`Scheduler`）**：按 Cron 表达式定时向 Redis 队列投递任务，由多副本 Worker 池消费执行。
- **短流程同步等待结果（`WaitResult`）**：任务入队时开启 `asynq.Retention(...)` 并通过 `task.ResultWriter().Write(...)` 写回结果，调用方按需轮询获取最终结果。

## 快速开始

### Worker 服务 + 强类型投递

```go
package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/hibiken/asynq"

	"github.com/apus-run/gala"
	galaasynq "github.com/apus-run/gala/plugins/transport/asynq"
)

type EmailPayload struct {
	To      string `json:"to"`
	Subject string `json:"subject"`
}

func main() {
	srv := galaasynq.NewServer(
		galaasynq.WithRedisAddr("127.0.0.1:6379"),
		galaasynq.WithConcurrency(20),
		galaasynq.WithQueues(map[string]int{"critical": 6, "default": 3, "low": 1}),
		galaasynq.WithShutdownTimeout(15*time.Second),
	)

	err := galaasynq.RegisterHandler(
		srv,
		"email:send",
		func(ctx context.Context, task *asynq.Task, p *EmailPayload) error {
			slog.Info("sending email", "to", p.To, "subject", p.Subject)
			return nil
		},
	)
	if err != nil {
		panic(err)
	}

	// 投递侧使用 Enqueue[T]（codec 传 nil 默认使用 json）
	client := asynq.NewClient(asynq.RedisClientOpt{Addr: "127.0.0.1:6379"})
	defer client.Close()
	_, _ = galaasynq.Enqueue(
		context.Background(),
		client,
		"email:send",
		EmailPayload{To: "ops@example.com", Subject: "hello"},
		nil,
		asynq.Queue("critical"),
		asynq.MaxRetry(5),
	)

	app := gala.New(gala.WithServers(srv))
	if err := app.Run(); err != nil {
		panic(err)
	}
}
```

## 核心能力与进阶用法

### 1. 周期任务调度器（`Scheduler`）

`Scheduler` 与 Worker `Server` 解耦，可独立或同进程挂载到 `gala.New(gala.WithServers(worker, sched))`：

```go
sched := galaasynq.NewScheduler(
	galaasynq.WithSchedulerRedisAddr("127.0.0.1:6379"),
	galaasynq.WithSchedulerOpts(&asynq.SchedulerOpts{Location: time.Local}),
)

entryID, err := galaasynq.RegisterPeriodicTask(
	sched,
	"*/5 * * * *",
	"report:sync",
	map[string]string{"region": "cn"},
	asynq.Queue("default"),
)
// 运行期可动态取消：_ = sched.Unregister(entryID)
```

Scheduler 启动时会在注册队列的 `asynq:{<queue>}:healthcheck` 键上执行带 30 秒 TTL 的 `SET`。请在 `Register` 或 `RegisterPeriodicTask` 的选项中传入 `asynq.Queue(...)`，省略时探测 `default`。启动探测失败可直接重试 `Start`，或调用 `Close` 释放连接。运行中投递失败会使 `Health()` 返回 `false`，该队列投递恢复或移除最后一项注册后清除故障。多队列中任一队列仍有故障都会保持不健康。

### 2. 等待任务结果（`WaitResult`）

```go
// 1) Worker 侧写回结果：_, _ = task.ResultWriter().Write(resultBytes)
// 2) 入队时必须设置 asynq.Retention(...)，否则完成后任务会立即从 Redis 删除
info, err := galaasynq.Enqueue(ctx, client, "report:build", req, nil, asynq.Retention(5*time.Minute))
if err != nil {
	return err
}

// 3) 轮询等待完成、归档或 ctx 超时（pollInterval <= 0 默认 500ms）
inspector := asynq.NewInspector(asynq.RedisClientOpt{Addr: "127.0.0.1:6379"})
defer inspector.Close()

doneInfo, err := galaasynq.WaitResult(ctx, inspector, info.Queue, info.ID, 200*time.Millisecond)
// 归档返回 ErrTaskArchived，记录被删除或已过期返回 asynq.ErrTaskNotFound。
if err != nil {
	return err
}
return consumeResult(doneInfo.Result)
```

### 3. Redis Cluster 生产增强（`RedisClusterConnOpt`）

当通过 `WithRedisConnOpt` / `WithSchedulerRedisConnOpt` 传入 `asynq.RedisClusterClientOpt`（或其指针）时，本模块会自动包装为 `RedisClusterConnOpt`：
- 自动开启周期性集群拓扑刷新（`ClusterStateReloadInterval` 默认 `2s`）与快速连接超时（`DialTimeout` 默认 `1s`），在主从切换时避免反复拨号旧主节点。
- Worker 启动与周期健康检查会对每个有效队列对应的槽位键 `asynq:{<queue>}:healthcheck` 执行写探测（30s TTL），及时发现 `READONLY` / `NOREPLICAS` 并同步更新 `Health()` 状态。

### 4. 中间件与反序列化重试策略

- `WithMiddlewares`（Server 级）与 `WithTaskMiddlewares`（单任务级）均复用 `gala/server/middleware.Middleware`，传入的 `req` 为 `*asynq.Task`；默认每次任务执行套用 `scope.New(ctx)`。
- 泛型 Handler 在载荷反序列化失败时默认包装 `asynq.SkipRetry`（避免毒丸消息无限重试）；如需允许重试，可设置 `WithRetryOnDecodeError(true)`。

## 多业务场景与调用示例

### 场景 1：电商延迟关单（延迟投递 + 幂等去重 + 多优先级队列）

```go
type CancelOrderPayload struct {
	OrderID string `json:"order_id"`
}

// 1) Worker 侧注册关单处理器
_ = galaasynq.RegisterHandler(
	srv,
	"order:auto_cancel",
	func(ctx context.Context, task *asynq.Task, p *CancelOrderPayload) error {
		return cancelIfUnpaid(ctx, p.OrderID)
	},
)

// 2) 下单接口投递 30 分钟后的延迟任务，并通过 Unique 防止重复下单重复入队
_, err := galaasynq.Enqueue(
	ctx,
	client,
	"order:auto_cancel",
	CancelOrderPayload{OrderID: orderID},
	nil,
	asynq.Queue("critical"),
	asynq.ProcessIn(30*time.Minute),
	asynq.Unique(30*time.Minute),
	asynq.MaxRetry(5),
)
```

### 场景 2：报表导出（写回结果 + 限时同步等待，超时降级异步）

```go
type ExportReq struct {
	ReportID string `json:"report_id"`
}

// Worker 侧：生成文件后通过 task.ResultWriter() 写回下载地址
_ = galaasynq.RegisterHandler(
	srv,
	"report:export",
	func(ctx context.Context, task *asynq.Task, p *ExportReq) error {
		url, err := buildReportCSV(ctx, p.ReportID)
		if err != nil {
			return err
		}
		_, err = task.ResultWriter().Write([]byte(url))
		return err
	},
)

// API 侧：入队时开启 Retention，先同步等待最多 3 秒，超时则直接返回 taskID 给前端轮询
func handleExport(ctx context.Context, client *asynq.Client, inspector *asynq.Inspector, reportID string) (string, string, error) {
	info, err := galaasynq.Enqueue(
		ctx, client, "report:export",
		ExportReq{ReportID: reportID}, nil,
		asynq.Retention(10*time.Minute),
	)
	if err != nil {
		return "", "", err
	}

	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	done, err := galaasynq.WaitResult(waitCtx, inspector, info.Queue, info.ID, 200*time.Millisecond)
	if errors.Is(err, context.DeadlineExceeded) {
		return info.ID, "", nil // 降级异步：前端凭 taskID 继续查进度
	}
	if err != nil {
		return info.ID, "", err
	}
	return info.ID, string(done.Result), nil
}
```

### 场景 3：Redis Cluster 高可用部署（Worker + Scheduler + Client 共用集群配置）

```go
clusterOpt := galaasynq.RedisClusterConnOpt{
	RedisClusterClientOpt: asynq.RedisClusterClientOpt{
		Addrs: []string{"10.0.0.1:6379", "10.0.0.2:6379", "10.0.0.3:6379"},
	},
	ClusterStateReloadInterval: 2 * time.Second,
}

worker := galaasynq.NewServer(
	galaasynq.WithRedisConnOpt(clusterOpt),
	galaasynq.WithQueues(map[string]int{"critical": 6, "default": 3}),
	galaasynq.WithQueueHealthCheckTimeout(time.Second),
)
sched := galaasynq.NewScheduler(
	galaasynq.WithSchedulerRedisConnOpt(clusterOpt),
)
client := asynq.NewClient(clusterOpt)
defer client.Close()

// 同进程托管 Worker 与 Scheduler（多副本部署时建议将 Scheduler 拆分为单实例进程）
app := gala.New(gala.WithServers(worker, sched))
_ = app.Run()
```

## 配置项速查

### Worker Server 选项

| 选项 | 默认值 | 说明 |
|---|---|---|
| `WithRedisAddr(addr)` / `WithRedisURI(uri)` / `WithRedisConnOpt(opt)` | 无（必填） | Redis 连接配置（支持单机 / Cluster / Sentinel / Failover） |
| `WithAsynqConfig(cfg)` | `Concurrency: 10` | 透传原生 `asynq.Config`，未显式设置的并发/队列/优先级/停机超时会保留已有值 |
| `WithConcurrency(n)` | `10` | 并发 Worker 数量 |
| `WithQueues(map[string]int)` | asynq 默认 | 队列权重配置（深拷贝） |
| `WithStrictPriority(bool)` | `false` | 严格队列优先级开关 |
| `WithShutdownTimeout(d)` | asynq 默认 | 原生 Worker 停机超时 |
| `WithQueueHealthCheckTimeout(d)` | `1s` | Cluster 模式下全部队列健康探测总超时 |
| `WithCodec(c)` / `WithCodecName(name)` | `"json"` | 默认任务载荷编解码器（支持 `WithTaskCodec` / `WithTaskCodecName` 单任务覆盖） |
| `WithMiddlewares(mws...)` | 无 | Server 级 Gala 中间件（支持 `WithTaskMiddlewares` 单任务追加） |
| `WithDisableScope(bool)` | `false` | 是否禁用 `scope.New(ctx)` 隔离 |
| `WithRetryOnDecodeError(bool)` | `false` | 反序列化失败时是否允许重试（默认 `SkipRetry`） |

### Scheduler 选项

| 选项 | 默认值 | 说明 |
|---|---|---|
| `WithSchedulerRedisAddr` / `WithSchedulerRedisURI` / `WithSchedulerRedisConnOpt` | 无（必填） | Redis 连接配置（自动支持 `RedisClusterConnOpt`） |
| `WithSchedulerOpts(opts)` | `nil` | 透传 `*asynq.SchedulerOpts`（如时区 `Location`、日志器等） |
| `WithSchedulerCodec` / `WithSchedulerCodecName` | `"json"` | `RegisterPeriodicTask[T]` 使用的默认编解码器 |

## API 与属性/方法速查

### 核心类型、结构体属性与哨兵错误

| 符号 | 说明 |
|---|---|
| `TypedHandler[T any]` (`func(ctx context.Context, task *asynq.Task, payload *T) error`) | 泛型强类型异步任务处理函数 |
| `TaskInspector` 接口 | `GetTaskInfo(queue, id string) (*asynq.TaskInfo, error)`，`*asynq.Inspector` 天然满足，便于离线单测 |
| `RedisClusterConnOpt` 结构体 | 内嵌 `asynq.RedisClusterClientOpt`，新增字段 `ClusterStateReloadInterval time.Duration`（默认 `2s`），实现 `MakeRedisClient() any` |
| `ServerOption` / `TaskOption` / `SchedulerOption` | Worker 服务选项 / 单任务选项 / 周期调度器选项 |
| 哨兵错误 | `ErrNilServer`、`ErrNilClient`、`ErrMissingRedisConn`、`ErrEmptyPattern`、`ErrNilHandler`、`ErrNilCodec`、`ErrNilTask`、`ErrServerStarted`、`ErrServerStopping`、`ErrNilScheduler`、`ErrEmptyCronSpec`、`ErrEmptyEntryID`、`ErrNilInspector`、`ErrTaskArchived` |

### 泛型与辅助函数

| 函数签名 | 说明 |
|---|---|
| `RegisterHandler[T any](srv *Server, pattern string, handler TypedHandler[T], opts ...TaskOption) error` | 为 Worker 注册强类型任务处理器（仅允许在 `Start` 前调用） |
| `NewTask[T any](typename string, payload T, codec encoding.Codec, opts ...asynq.Option) (*asynq.Task, error)` | 编码强类型载荷为 `*asynq.Task`（`codec == nil` 默认使用 `"json"`） |
| `Enqueue[T any](ctx context.Context, client *asynq.Client, typename string, payload T, codec encoding.Codec, opts ...asynq.Option) (*asynq.TaskInfo, error)` | 编码并立即通过 `*asynq.Client` 投递任务 |
| `RegisterPeriodicTask[T any](s *Scheduler, cronspec, typename string, payload T, opts ...asynq.Option) (string, error)` | 编码强类型载荷并向 `Scheduler` 注册周期任务，返回 `entryID` |
| `WaitResult(ctx context.Context, inspector TaskInspector, queue, taskID string, pollInterval time.Duration) (*asynq.TaskInfo, error)` | 轮询任务状态直到完成、归档（返回 `ErrTaskArchived`）或 `ctx` 结束；`pollInterval <= 0` 默认 `500ms`；仅 `Completed` 返回成功，记录缺失返回 `asynq.ErrTaskNotFound` |

### Worker `Server` 方法

| 方法签名 | 说明 |
|---|---|
| `NewServer(opts ...ServerOption) *Server` | 创建 Asynq Worker 服务 |
| `(*Server).Handle(pattern string, handler asynq.Handler, opts ...TaskOption) error` | 注册原始 `asynq.Handler`（启动后调用返回 `ErrServerStarted`） |
| `(*Server).HandleFunc(pattern string, handler func(context.Context, *asynq.Task) error, opts ...TaskOption) error` | 注册原始任务处理函数 |
| `(*Server).Start(ctx context.Context) error` | 先探测 Redis 连通性再启动 Worker 并阻塞，直到 `Stop` 或 `server.RequestBaseContext(ctx)` 取消 |
| `(*Server).Stop(ctx context.Context) error` | 优雅停机；超过 `ctx` 期限时取消在途任务上下文并返回 `ctx.Err()` |
| `(*Server).Close() error` / `Health() bool` / `Ready() <-chan struct{}` | 释放资源、健康状态（随周期 HealthCheck 动态更新）与就绪通道 |

### `Scheduler` 方法

| 方法签名 | 说明 |
|---|---|
| `NewScheduler(opts ...SchedulerOption) *Scheduler` | 创建 Asynq 周期任务调度器 |
| `(*Scheduler).Register(cronspec string, task *asynq.Task, opts ...asynq.Option) (string, error)` | 注册原始周期任务（启动前与运行中均可调用），返回 `entryID` |
| `(*Scheduler).Unregister(entryID string) error` | 按 `entryID` 取消周期任务 |
| `(*Scheduler).Start(ctx context.Context) error` | 启动调度器并阻塞，直到 `Stop` 或 `server.RequestBaseContext(ctx)` 取消 |
| `(*Scheduler).Stop(ctx context.Context) error` | 优雅停止并释放底层 `*asynq.Scheduler`（重启需重新注册任务） |
| `(*Scheduler).Close() error` / `Health() bool` / `Ready() <-chan struct{}` | 释放资源、健康状态与就绪通道 |

## 生产注意事项

- **Handler 注册时机**：Worker `Server` 的 `Handle` / `HandleFunc` / `RegisterHandler` 仅允许在 `Start` 之前调用，启动后再注册将返回 `ErrServerStarted`。
- **Scheduler 多副本重复投递**：底层 `*asynq.Scheduler` 不自带分布式选主，生产环境请保持**单实例部署**或在外层配合分布式选主（如基于 etcd/Redis 租约）；若需要内置分布式锁的进程内定时调度，请参考 `plugins/transport/cron`。
- **Scheduler 重启需重新注册**：`Stop()` 会释放底层 `*asynq.Scheduler` 实例，若同一对象再次 `Start()`，需重新调用 `Register` / `RegisterPeriodicTask`。
- **写探测权限**：Scheduler 和 Cluster Worker 的 Redis 账号需要对各队列的 `asynq:{<queue>}:healthcheck` 具备 `SET` 权限以完成槽位健康探测。
