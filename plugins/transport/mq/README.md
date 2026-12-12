# transport/mq

将 `components/mq` 消费者适配为 Gala 传输服务，实现 `server.Server`、`server.Readier` 与 `io.Closer` 契约。

通过四态生命周期状态机（`stopped` / `starting` / `running` / `stopping`）统一托管一条或多条消息队列订阅，提供强类型泛型反序列化、消息属性到 `server.RequestMetadata` 的自动提取、`mq.WithScope` 隔离、Gala 中间件链、启动失败逆序回滚、运行期动态订阅/退订及消费者异常退出监督。

## 安装

```bash
go get github.com/apus-run/gala/plugins/transport/mq
```

## 适用场景

- **事件驱动微服务（EDA）**：订单创建、支付回调、库存扣减、用户行为流等需要高吞吐、多消费组解耦的业务事件消费（支持 Kafka / RocketMQ / RabbitMQ 等任意 `components/mq` 实现）。
- **多 Topic 统一托管**：在一个服务进程内托管多个 Topic/ConsumerGroup 订阅，统一走 `gala.Service` 的健康检查、就绪探针与优雅停机排空。
- **与 `transport/asynq` 的选型边界**：
  - 需要高吞吐事件流、广播/多消费组、分区顺序消费、与既有 Kafka/RocketMQ 基础设施集成 → 选 **`transport/mq`**。
  - 需要基于 Redis 的轻量延迟任务、精准重试退避、队列权重优先级或同步等待结果 → 选 **`transport/asynq`**。

## 快速开始

以下示例使用 `github.com/apus-run/gala/components/mq/kafka`，连接本地 Kafka 的 `orders.created` 主题。

```go
package main

import (
	"context"
	"log/slog"

	"github.com/apus-run/gala"
	"github.com/apus-run/gala/components/mq"
	"github.com/apus-run/gala/components/mq/kafka"
	galamq "github.com/apus-run/gala/plugins/transport/mq"
	"github.com/apus-run/gala/server"
)

type OrderCreated struct {
	OrderID string `json:"order_id"`
	Amount  int64  `json:"amount"`
}

func main() {
	srv := galamq.NewServer(
		galamq.WithFactory(kafka.NewFactory()),
		galamq.WithMetadataHeaders("x-request-id"),
		galamq.WithDefaultConfig(mq.ConsumerConfig{
			Addr:          []string{"127.0.0.1:9092"},
			ConsumerGroup: "order-service",
		}),
	)

	err := galamq.RegisterSubscriber(
		srv,
		mq.ConsumerConfig{Topic: "orders.created"},
		func(ctx context.Context, msg *mq.MessageExt, payload *OrderCreated) error {
			reqID := server.GetRequestMetadata(ctx, "x-request-id")
			slog.Info("order received", "order_id", payload.OrderID, "req_id", reqID)
			return nil
		},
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

### 1. 四种注册方式

| API | 适用场景 |
|---|---|
| `RegisterSubscriber[T](srv, cfg, typedHandler, opts...)` | **推荐**：通过 Factory 创建消费者，自动按 `encoding.Codec` 反序列化为 `*T` |
| `RegisterConsumerSubscriber[T](srv, key, consumer, typedHandler, opts...)` | 绑定外部已构造好的 `mq.Consumer`（单次启动尝试），同时享受泛型解码 |
| `srv.RegisterHandler(cfg, rawHandler, opts...)` | 通过 Factory 创建消费者，直接处理原始 `*mq.MessageExt` |
| `srv.RegisterConsumer(key, consumer, rawHandler, opts...)` | 直接托管外部 `mq.Consumer` 与原始处理器 |

### 2. 单条订阅级覆盖（编解码器、中间件与订阅键）

```go
_ = galamq.RegisterSubscriber(
	srv,
	mq.ConsumerConfig{Topic: "billing.events"},
	handleBilling,
	galamq.WithSubKey("billing-v2"),          // 显式指定唯一键（默认推导为 topic#group 或 topic）
	galamq.WithSubCodecName("proto"),         // 覆盖该条订阅的编解码器
	galamq.WithSubMiddlewares(metricsMW),     // 追加订阅级中间件（位于 Server 级中间件内层）
)
```

每条消息的处理链路为：**`mq.WithScope`（默认开启）→ 消息 `Properties` 提取到 `RequestMetadata` → Server 级中间件 → 订阅级中间件 → 反序列化 & 业务 Handler**。中间件收到的 `req` 为 `*mq.MessageExt`。

### 3. 运行期动态订阅、替换与退订

- `Start` 之前注册的订阅会按注册顺序缓冲并在 `Start` 期间统一拉起，任一失败自动逆序回滚关闭。
- 运行中调用 `RegisterSubscriber` / `RegisterHandler` 会在锁外启动新消费者，若同 `key` 已存在旧消费者则无缝替换并关闭旧实例；调用 `srv.Unsubscribe(key)` 可动态摘除并关闭对应消费者。

### 4. 消费者监督与优雅排空

- 若底层 `mq.Consumer` 实现了可选接口 `WaitReady(context.Context) error`，`Start` 会等待其就绪后再发出 `Ready()` 信号。
- 若实现了 `Done() <-chan struct{}` 与 `Err() error`，消费者在运行期意外退出时会立即触发整机停机并由 `Start` 返回包装了 `ErrConsumerExited` 的错误，交由 `gala.Service` 感知。
- 若实现了 `Drain(context.Context) error`，`Stop(ctx)` 会并发触发所有消费者的优雅排空并在预算内等待完成。

## 多业务场景与调用示例

### 场景 1：电商订单事件链路（同进程多 Topic + 多编解码格式共存）

```go
srv := galamq.NewServer(
	galamq.WithFactory(factory),
	galamq.WithDefaultConfig(mq.ConsumerConfig{
		Addr:          []string{"127.0.0.1:9092"},
		ConsumerGroup: "fulfillment-svc",
	}),
	galamq.WithMiddlewares(observabilityMiddleware()),
)

// 1) 订阅 JSON 格式的订单创建事件
_ = galamq.RegisterSubscriber(
	srv,
	mq.ConsumerConfig{Topic: "orders.created", ConsumeGoroutineNums: 8},
	func(ctx context.Context, msg *mq.MessageExt, ev *OrderCreated) error {
		return reserveInventory(ctx, ev.OrderID)
	},
)

// 2) 同一服务内订阅 Protobuf 格式的库存预占结果（单条订阅覆盖 Codec）
_ = galamq.RegisterSubscriber(
	srv,
	mq.ConsumerConfig{Topic: "inventory.reserved"},
	func(ctx context.Context, msg *mq.MessageExt, ev *InventoryReservedPB) error {
		return markOrderReady(ctx, ev.GetOrderId())
	},
	galamq.WithSubCodecName("proto"),
)
```

### 场景 2：消费幂等中间件（按消息 ID 防重入）

```go
func idempotencyMiddleware(dedup DedupStore) middleware.Middleware {
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			msg, ok := req.(*mq.MessageExt)
			if !ok || msg == nil || msg.MsgId == "" {
				return next(ctx, req)
			}
			acquired, err := dedup.TryLock(ctx, "mq:dedup:"+msg.MsgId, 24*time.Hour)
			if err != nil {
				return nil, err // 存储异常返回错误以触发重试
			}
			if !acquired {
				return nil, nil // 已消费过，直接确认跳过
			}
			return next(ctx, req)
		}
	}
}

_ = galamq.RegisterSubscriber(
	srv,
	mq.ConsumerConfig{Topic: "payments.succeeded"},
	handlePaymentSucceeded,
	galamq.WithSubMiddlewares(idempotencyMiddleware(dedupStore)),
)
```

### 场景 3：多租户运行期动态启停订阅

```go
// 新租户开通时，运行中动态拉起专属 Topic 消费者
func onTenantEnabled(srv *galamq.Server, tenantID string) error {
	return galamq.RegisterSubscriber(
		srv,
		mq.ConsumerConfig{
			Topic:         "tenant." + tenantID + ".events",
			ConsumerGroup: "tenant-worker",
		},
		handleTenantEvent,
		galamq.WithSubKey("tenant:"+tenantID),
	)
}

// 租户下线时平滑摘除并关闭对应消费者
func onTenantDisabled(srv *galamq.Server, tenantID string) error {
	return srv.Unsubscribe("tenant:" + tenantID)
}
```

## 配置项速查

| 选项 | 默认值 | 说明 |
|---|---|---|
| `WithFactory(f)` | `nil` | 注入 `mq.Factory`，用于按配置创建消费者 |
| `WithConsumerBuilder(fn)` | `nil` | 注入自定义 `func(mq.ConsumerConfig) (mq.Consumer, error)` |
| `WithDefaultConfig(cfg)` | 零值 | 为所有 Factory 订阅提供默认 `Addr` / `ConsumerGroup` / 并发数 / 超时等配置 |
| `WithCodec(c)` / `WithCodecName(name)` | `"json"` | 设置泛型订阅的默认编解码器 |
| `WithMetadataHeaders(h...)` | `server.DefaultMetadataHeaders` | 从 `msg.Properties` 自动提取到 `RequestMetadata` 的键；不传参即禁用 |
| `WithMiddlewares(mws...)` | 无 | Server 级 Gala 中间件，按传入顺序由外向内执行 |
| `WithDisableScope(disable)` | `false` | 是否禁用每条消息自动套用的 `mq.WithScope` 隔离 |

## API 与属性/方法速查

### 核心类型与哨兵错误

| 符号 | 说明 |
|---|---|
| `ConsumerBuilder` (`func(mq.ConsumerConfig) (mq.Consumer, error)`) | 自定义消费者构造函数 |
| `TypedHandler[T any]` (`func(ctx context.Context, msg *mq.MessageExt, payload *T) error`) | 泛型强类型消息处理函数 |
| `SubOption` / `SubOptionFunc` | 单条订阅选项：`WithSubKey`、`WithSubCodec`、`WithSubCodecName`、`WithSubMiddlewares` |
| `DefaultOptions()` / `NewOptions(opts...)` / `(*ServerOptions).Apply(opts...)` | 构造与复用 `ServerOptions` |
| 哨兵错误 | `ErrNilServer`、`ErrMissingFactory`、`ErrNilConsumer`、`ErrNilHandler`、`ErrEmptySubscription`、`ErrNilCodec`、`ErrNilMessage`、`ErrServerStopping`、`ErrConsumerExited` |

### 泛型注册函数

| 函数签名 | 说明 |
|---|---|
| `RegisterSubscriber[T any](srv *Server, cfg mq.ConsumerConfig, handler TypedHandler[T], opts ...SubOption) error` | 通过 Factory 创建消费者并注册强类型订阅 |
| `RegisterConsumerSubscriber[T any](srv *Server, key string, consumer mq.Consumer, handler TypedHandler[T], opts ...SubOption) error` | 为外部预构建 `mq.Consumer` 注册强类型订阅（单次启动尝试） |

### `Server` 方法

| 方法签名 | 说明 |
|---|---|
| `NewServer(opts ...ServerOption) *Server` | 构造 MQ 传输服务 |
| `(*Server).RegisterHandler(cfg mq.ConsumerConfig, handler mq.ConsumerHandler, opts ...SubOption) error` | 通过 Factory 注册原始 `mq.ConsumerHandler`（启动前缓冲，运行期动态拉起/替换） |
| `(*Server).RegisterConsumer(key string, consumer mq.Consumer, handler mq.ConsumerHandler, opts ...SubOption) error` | 在 `key` 下托管外部预构建 `mq.Consumer`（单次启动尝试） |
| `(*Server).Unsubscribe(key string) error` | 按 `key` 退订：未启动时删除缓冲配置，运行期摘除并在锁外关闭活跃消费者 |
| `(*Server).Start(ctx context.Context) error` | 按注册顺序拉起全部订阅、发出 `Ready()` 并阻塞，直到停机、`base` 上下文取消或受监督消费者异常退出 |
| `(*Server).Stop(ctx context.Context) error` | 并发触发支持 `Drain` 的消费者排空、按注册逆序关闭其余消费者并等待运行期并发操作结束 |
| `(*Server).Close() error` | 立即关闭所有活跃消费者（不等待 `Drain`） |
| `(*Server).Ready() <-chan struct{}` / `Health() bool` | 就绪通道与健康状态（停机后重新生成 `Ready` 通道以支持重启） |

### 消费者可选生命周期扩展接口（Duck-Typing 自动识别）

底层 `mq.Consumer` 实现以下任意可选方法时，`Server` 会自动对接：
- `WaitReady(context.Context) error`：`Start` 期间等待消费者就绪。
- `Done() <-chan struct{}` + `Err() error`：运行期异常退出时自动触发停机并由 `Start` 返回包装了 `ErrConsumerExited` 的错误。
- `Drain(context.Context) error`：`Stop(ctx)` 期间并发优雅排空在途消息。

## 生产注意事项

- **`RegisterConsumer` 不支持重启复用**：外部预构建的 `mq.Consumer` 仅用于单次启动尝试；若需要支持 `Stop` 后重新 `Start`，请使用 `WithFactory` + `RegisterSubscriber` / `RegisterHandler`。
- **反序列化错误处理**：泛型订阅反序列化失败会返回包含 topic 与 codec 名称的错误，具体是否重试或进入死信队列（DLQ）由底层 `components/mq` 驱动与中间件策略决定。
- **停机顺序**：`Stop(ctx)` 按注册逆序关闭活跃消费者并等待运行期并发订阅/退订操作完成；`Close()` 立即强制释放不等待排空。
