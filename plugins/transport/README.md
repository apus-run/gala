# plugins/transport

Gala 的多协议传输层插件集合。所有模块均实现统一的 `server.Server`、`server.Readier` 与 `io.Closer` 生命周期契约（网络类服务额外实现 `server.Endpointer` 与 `http.Handler`），可直接组合挂载到同一个 `gala.New(gala.WithServers(...))` 应用中，共享启动探针、优雅停机排空与 Gala 协议无关中间件。

## 模块选型速查

| 模块 | 协议 / 底层引擎 | 通信模式 | 典型业务场景 | 详细文档 |
|---|---|---|---|---|
| `transport/gin` | HTTP / `*gin.Engine` | 请求-响应 | RESTful API、BFF 网关、已有 Gin 项目平滑迁移 | [gin/README.md](gin/README.md) |
| `transport/sse` | HTTP SSE / `components/sse` | 服务端单向流 | AI/LLM 流式输出、构建日志、实时通知与行情广播（支持 `Last-Event-ID` 重放） | [sse/README.md](sse/README.md) |
| `transport/ws` | WebSocket / `gorilla/websocket` | 全双工长连接 | 即时通讯（IM）、多人协作、设备长连接指令下发 | [ws/README.md](ws/README.md) |
| `transport/mcp` | MCP (SSE / Streamable HTTP) | Agent 工具协议 | 将 Go 微服务暴露为 AI Agent Tools / Resources / Prompts | [mcp/README.md](mcp/README.md) |
| `transport/mq` | MQ / `components/mq` | 事件流订阅 | Kafka / RocketMQ 订单事件流、多消费组解耦、高吞吐异步处理 | [mq/README.md](mq/README.md) |
| `transport/asynq` | Redis 队列 / `hibiken/asynq` | 异步任务 & 周期投递 | 延迟关单、失败退避重试、多优先级 Worker 池、报表导出与 `WaitResult` | [asynq/README.md](asynq/README.md) |
| `transport/cron` | 进程内调度 / `components/task/cron` | 定时触发 | 缓存预热、定时清理、对账巡检（支持分布式锁互斥） | [cron/README.md](cron/README.md) |

## 常见选型边界

- **单向推送 vs 双向长连接**：只需服务端持续推送（LLM 输出、任务进度、公告）选 `transport/sse`；需要客户端与服务端高频双向发帧选 `transport/ws`。
- **事件流 MQ vs 异步任务 Asynq**：高吞吐事件广播、多消费组解耦选 `transport/mq`；延迟执行、精准重试退避、队列优先级或同步等待结果选 `transport/asynq`。
- **进程内定时 vs 队列周期投递**：任务直接在当前进程执行、配合分布式锁互斥选 `transport/cron`；需要把定时触发解耦为异步任务交由独立 Worker 池消费选 `transport/asynq` 的 `Scheduler` + `Server`。

## 多传输组合实战示例

一个典型的业务服务（如 AI 客服 / 电商后台）可在同一进程内同时挂载 HTTP API、SSE 流式推送、MQ 消费者、Asynq Worker 与进程内 Cron 巡检，由 `gala.Service` 统一管理启动就绪与优雅停机：

```go
package main

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hibiken/asynq"

	"github.com/apus-run/gala"
	"github.com/apus-run/gala/components/mq"
	"github.com/apus-run/gala/components/mq/kafka"
	taskcron "github.com/apus-run/gala/components/task/cron"
	galaasynq "github.com/apus-run/gala/plugins/transport/asynq"
	galacron "github.com/apus-run/gala/plugins/transport/cron"
	galagin "github.com/apus-run/gala/plugins/transport/gin"
	galamq "github.com/apus-run/gala/plugins/transport/mq"
	galasse "github.com/apus-run/gala/plugins/transport/sse"
)

func main() {
	// 1. HTTP API（Gin）
	apiSrv := galagin.NewServer(galagin.WithAddress(":8080"))
	apiSrv.GET("/healthz", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	// 2. 实时进度流（SSE）
	sseSrv := galasse.NewServer(
		galasse.WithAddress(":8081"),
		galasse.WithPath("/events"),
		galasse.WithAutoStream(true),
		galasse.WithHeartbeat(15*time.Second),
	)

	// 3. 事件流消费（MQ）
	mqSrv := galamq.NewServer(galamq.WithFactory(kafka.NewFactory()))
	if err := galamq.RegisterSubscriber(mqSrv, mq.ConsumerConfig{
		Addr: []string{"127.0.0.1:9092"}, Topic: "orders.created", ConsumerGroup: "order-svc",
	},
		func(ctx context.Context, msg *mq.MessageExt, ev *map[string]any) error {
			return sseSrv.PublishJSON("orders", "created", ev)
		},
	); err != nil {
		panic(err)
	}

	// 4. 异步任务 Worker（Asynq）
	workerSrv := galaasynq.NewServer(
		galaasynq.WithRedisAddr("127.0.0.1:6379"),
		galaasynq.WithConcurrency(10),
	)
	if err := galaasynq.RegisterHandler(workerSrv, "order:auto_cancel",
		func(ctx context.Context, task *asynq.Task, p *map[string]string) error {
			return nil
		},
	); err != nil {
		panic(err)
	}

	// 5. 进程内定时巡检（Cron）
	cronSrv := galacron.NewServer()
	if err := cronSrv.Add("cache-warmup", "*/5 * * * *", func(ctx context.Context) error {
		return nil
	}, galacron.WithCronJobOptions(taskcron.SkipIfRunning())); err != nil {
		panic(err)
	}

	// 统一托管：并行启动、等待 Ready、收到退出信号后统一优雅排空
	app := gala.New(
		gala.WithServers(apiSrv, sseSrv, mqSrv, workerSrv, cronSrv),
	)
	if err := app.Run(); err != nil {
		panic(err)
	}
}
```
