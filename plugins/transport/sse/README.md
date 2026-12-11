# transport/sse

基于纯标准库 `components/sse` 构建的多流 Server-Sent Events（SSE）传输服务，实现 `server.Server`、`server.Endpointer`、`server.Readier`、`io.Closer` 与 `http.Handler` 契约。

内置多流扇出（Fan-out）、非阻塞慢消费者背压、有界 `Last-Event-ID` 断线重放、事件 TTL 过滤、心跳保活与优雅停流。

## 安装

```bash
go get github.com/apus-run/gala/plugins/transport/sse
```

## 适用场景

- **AI / LLM 流式输出**：逐段推送生成结果、推理步骤或工具调用进度。
- **实时通知与看板推送**：站内消息、任务执行日志、订单状态变更、行情与监控告警广播。
- **单向实时流（服务端到客户端）**：SSE 基于标准 HTTP，天然穿透代理与防火墙，浏览器原生 `EventSource` 支持自动重连并携带 `Last-Event-ID`。需要客户端高频率双向发帧时，请改用 `plugins/transport/ws`。

## 快速开始

```go
package main

import (
	"time"

	"github.com/apus-run/gala"
	galasse "github.com/apus-run/gala/plugins/transport/sse"
)

func main() {
	srv := galasse.NewServer(
		galasse.WithAddress("127.0.0.1:8080"),
		galasse.WithPath("/events"),
		galasse.WithAutoStream(true),          // 客户端按 ?stream=<id> 连接时自动建流
		galasse.WithReplay(128),               // 保留最近 128 条事件用于 Last-Event-ID 重放
		galasse.WithHeartbeat(15*time.Second), // 定时发送 ": ping" 保活
	)

	go func() {
		<-srv.Ready()
		srv.CreateStream("news")
		for range time.Tick(2 * time.Second) {
			_ = srv.PublishJSON("news", "update", map[string]any{
				"msg": "hello",
				"ts":  time.Now().Unix(),
			})
		}
	}()

	app := gala.New(gala.WithServers(srv))
	if err := app.Run(); err != nil {
		panic(err)
	}
}
```

客户端可通过浏览器 `EventSource` 访问 `/events?stream=news` 订阅事件流。

## 核心能力与进阶用法

### 1. 流管理与事件发布

- **显式流管理**：`CreateStream(id)`、`RemoveStream(id)`、`StreamExists(id)`、`SubscriberCount(id)`。未开启 `WithAutoStream(true)` 时，客户端订阅不存在的流会收到 `404 Not Found`。
- **单流发布**：`Publish(streamID, sse.Event{...})` 或 `PublishJSON(streamID, eventType, v)`（使用 `encoding/json/v2`）。
- **全流广播**：`Broadcast(ev)` 或 `BroadcastJSON(eventType, v)`，会先克隆载荷再扇出到全部已注册流，避免数据竞争。

### 2. 连接前鉴权与自定义流 ID 提取

```go
srv := galasse.NewServer(
	galasse.WithPath("/events"),
	galasse.WithStreamIDExtractor(func(r *http.Request) string {
		return r.Header.Get("X-Channel-ID")
	}),
	galasse.WithAuthorizer(func(r *http.Request) error {
		if r.Header.Get("X-Tenant-ID") == "" {
			return errors.New("unauthorized") // 默认返回 401；若实现 StatusCode() int 则采用该状态码
		}
		return nil
	}),
	galasse.WithOnSubscribe(func(streamID string, r *http.Request) { /* 接入指标 */ }),
	galasse.WithOnUnsubscribe(func(streamID string, r *http.Request) { /* 断开指标 */ }),
)
```

### 3. 断线重放（`Last-Event-ID`）与背压策略

- 开启 `WithReplay(maxEvents)` 后，每个流会维护有界历史，并自动为未指定 `ID` 的事件生成带随机前缀的递增 ID。
- 若客户端携带 `Last-Event-ID` 重连时游标已滑出窗口或对应事件已过期，服务端返回 **HTTP `409 Conflict`**（对应哨兵错误 `ErrReplayUnavailable`），提示客户端先做全量快照同步。
- **三种背压策略（`WithBackpressure`）**：
  - `BackpressureDropNewest`：队列满时丢弃新事件，不阻塞其他订阅者（未开启重放时的默认策略）。
  - `BackpressureDropOldest`：驱逐慢订阅者队列中最旧事件，写入最新事件（适合行情或状态快照）。
  - `BackpressureDisconnect`：主动断开慢订阅者，让其通过 `Last-Event-ID` 重连恢复（开启 `WithReplay` 后的默认策略）。

## 多业务场景与调用示例

### 场景 1：AI / LLM 流式对话输出（服务端推送 + 前端 `EventSource` 订阅）

```go
// 服务端：按会话 ID 建流并逐段推送 token，完成后发送 done 事件并清理流
func streamLLMReply(ctx context.Context, srv *galasse.Server, convID string, tokens <-chan string) {
	srv.CreateStream(convID)
	defer srv.RemoveStream(convID)

	for {
		select {
		case <-ctx.Done():
			return
		case tok, ok := <-tokens:
			if !ok {
				_ = srv.PublishJSON(convID, "done", map[string]any{"finish_reason": "stop"})
				return
			}
			_ = srv.PublishJSON(convID, "delta", map[string]string{"text": tok})
		}
	}
}
```

前端浏览器调用与断线重连示例：

```js
const es = new EventSource("/events?stream=conv-1001");
es.addEventListener("delta", (e) => {
  const { text } = JSON.parse(e.data);
  outputEl.textContent += text;
});
es.addEventListener("done", () => es.close());
es.onerror = async () => {
  // 若开启 WithReplay 且服务端返回 409 Conflict，先拉取全量快照再重新订阅
};
```

### 场景 2：CI/CD 构建日志与任务进度（断线重放 + TTL 自动过期）

```go
srv := galasse.NewServer(
	galasse.WithAddress(":8080"),
	galasse.WithPath("/jobs/logs"),
	galasse.WithStreamIDQueryKey("job_id"),
	galasse.WithAutoStream(true),
	galasse.WithReplay(500),               // 最多保留 500 条日志用于刷新续传
	galasse.WithEventTTL(10*time.Minute),  // 超过 10 分钟的旧日志自动跳过
	galasse.WithHeartbeat(15*time.Second),
)
// 开启 WithReplay 后默认采用 BackpressureDisconnect，慢客户端断开后凭 Last-Event-ID 续传
```

### 场景 3：实时行情 / 监控大盘广播（丢弃旧快照，保最新状态）

```go
srv := galasse.NewServer(
	galasse.WithAddress(":8080"),
	galasse.WithPath("/quotes"),
	galasse.WithBufferSize(32),
	galasse.WithBackpressure(galasse.BackpressureDropOldest), // 队列满时淘汰旧报价，保留最新帧
)

// 向所有已连接的监控大盘广播最新指标
_ = srv.BroadcastJSON("ticker", map[string]any{
	"symbol": "BTC-USDT",
	"price":  98250.5,
})
```

## 配置项速查

| 选项 | 默认值 | 说明 |
|---|---|---|
| `WithAddress(addr)` | `":0"` | 监听地址（另支持 `WithNetwork` / `WithListener` / `WithTLSConfig` / `WithEndpoint`） |
| `WithPath(path)` | `""`（匹配任意路径） | 限定精确 SSE 订阅路径（如 `"/events"`），非 `GET` 返回 405 |
| `WithStreamIDQueryKey(key)` | `"stream"` | 从 URL 查询参数提取流 ID 的键名 |
| `WithStreamIDExtractor(fn)` | 查询参数提取 | 自定义流 ID 提取函数 |
| `WithAuthorizer(fn)` | `nil` | 建立 SSE 连接前鉴权，返回错误时拒绝连接 |
| `WithFilters(filters...)` | 无 | 外层 HTTP Filter（CORS、日志等） |
| `WithAutoStream(enable)` | `false` | 订阅时按需自动创建流；无人订阅时立即回收（启用重放则保留至空闲 TTL） |
| `WithMaxSubscribers(n)` | `1024` | 全局最大并发订阅者数，超限返回 503 |
| `WithAutoStreamLimits(max, ttl)` | `1024`, `5m` | 自动流数量上限与启用重放后的空闲保留时长 |
| `WithBufferSize(size)` | `64` | 单个订阅者的事件缓冲通道容量 |
| `WithBackpressure(policy)` | 无重放 `DropNewest`；有重放 `Disconnect` | 慢订阅者背压策略 |
| `WithReplay(maxEvents)` | `0`（关闭） | 单流最多保留的历史重放事件条数 |
| `WithEventTTL(d)` | `0`（关闭） | 事件最大存活时间，过期事件在推送与重放时跳过 |
| `WithHeartbeat(interval)` | `0`（关闭） | 定时发送 `: ping` 注释心跳，防止代理断开空闲连接 |
| `WithSendTimeout(d)` | `10s` | 单帧 SSE 写入超时，避免僵尸连接阻塞 handler |
| `WithReadTimeout` / `WithIdleTimeout` | `5s` / `60s` | 底层 HTTP 读超时与空闲超时 |

## API 与属性/方法速查

### 常量、类型与哨兵错误

| 符号 | 说明 |
|---|---|
| `DefaultSubscriberBuffer` (`64`) | 单订阅者默认事件缓冲队列容量 |
| `DefaultStreamIDQueryKey` (`"stream"`) | 默认流 ID 查询参数键名 |
| `BackpressurePolicy` | `BackpressureDropNewest`（丢新）/ `BackpressureDropOldest`（逐旧）/ `BackpressureDisconnect`（断开慢订阅者） |
| `FilterFunc` (`func(http.Handler) http.Handler`) | 外层 HTTP Filter 函数类型 |
| `StreamIDExtractor` (`func(*http.Request) string`) | 自定义流 ID 提取函数 |
| `Authorizer` (`func(*http.Request) error`) | 连接前鉴权回调；返回的 error 若实现 `StatusCode() int`（400~599）则使用该状态码，否则返回 401 |
| `SubscriberHook` (`func(streamID string, r *http.Request)`) | 订阅者接入/离开流的生命周期回调 |
| `ErrStreamNotFound` / `ErrServerClosed` / `ErrReplayUnavailable` | 哨兵错误：目标流不存在 / 服务已停止 / 重放游标不可用（HTTP 409） |

### `Server` 方法

| 方法签名 | 说明 |
|---|---|
| `NewServer(opts ...ServerOption) *Server` | 构造多流 SSE 传输服务 |
| `(*Server).Start(ctx context.Context) error` | 启动 HTTP/HTTPS 监听并阻塞 |
| `(*Server).Stop(ctx context.Context) error` | 拒绝新订阅（503）、关闭全部活跃流并优雅停止底层 HTTP 服务 |
| `(*Server).Close() error` | 立即关闭全部活跃流并释放底层 HTTP 服务及预绑定监听器 |
| `(*Server).Health() bool` / `Ready() <-chan struct{}` | 健康状态与就绪通道 |
| `(*Server).Endpoint() (*url.URL, error)` | 返回对外地址（`WithEndpoint` 优先） |
| `(*Server).ServeHTTP(w, r)` / `HTTPServer() *http.Server` | 完整请求链路入口与底层 `*http.Server` 访问 |
| `(*Server).CreateStream(id string) bool` | 显式创建流；新建成功返回 `true`，已存在/空 ID/停机中返回 `false` |
| `(*Server).RemoveStream(id string)` | 移除指定流并断开该流全部订阅者 |
| `(*Server).StreamExists(id string) bool` | 检查流是否存在 |
| `(*Server).SubscriberCount(id string) int` | 返回指定流当前活跃订阅者数量 |
| `(*Server).Publish(streamID string, ev sse.Event) error` | 向指定流推送事件；停机返回 `ErrServerClosed`，流不存在返回 `ErrStreamNotFound`，字段非法返回 `sse.ErrInvalidField` |
| `(*Server).PublishJSON(streamID, eventType string, v any) error` | 使用 `encoding/json/v2` 编码并推送至指定流 |
| `(*Server).Broadcast(ev sse.Event)` | 克隆载荷后广播至当前所有已注册流（非法字段静默丢弃） |
| `(*Server).BroadcastJSON(eventType string, v any) error` | 编码后广播至所有已注册流 |

## 生产注意事项

- **代理与网关配置**：经过 Nginx / Envoy 时，请关闭响应缓冲并合理配置 `WithHeartbeat(15s~30s)`，防止中间代理因空闲超时断链。
- **单流自定义 Event ID**：开启 `WithReplay` 且手动设置 `Event.ID` 时，调用方需保证 ID 在该流内唯一，避免 `Last-Event-ID` 定位歧义。
- **优雅停机不卡死**：`Stop(ctx)` 会立即拒绝新订阅（返回 503）并关闭所有活跃流，使底层 `http.Server.Shutdown` 快速完成，不会被空闲长连接拖住。
- **事件字段校验**：`Event.ID` 不能包含换行符或 NUL 字符，`Event.Type` 不能包含换行符；非法事件会被 `Publish` 返回 `sse.ErrInvalidField` 拦截。
