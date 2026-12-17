# Webhooks

按 [Standard Webhooks](https://github.com/standard-webhooks/standard-webhooks/blob/main/spec/standard-webhooks.md) 签名投递和接收验签。[设计说明](DESIGN.md) 介绍事务、租约和重放语义。业务调用 `Publish`，调度器从存储认领投递，发送一次 POST 并记录结果。只有存储决定一条投递能否执行。MQ 和 Redis 都是可选的唤醒通道。

## 选择后端

以下路径相对于 `github.com/apus-run/gala/components/webhooks`。按需选择一个存储和至多一个唤醒通道。

| 包 | 入口 | 用途 |
| --- | --- | --- |
| [provider/memory](provider/memory) | `memory.New` | 进程内存储，退出后丢失。适合测试及可容忍丢失的小队列。 |
| [provider/db](provider/db) | `whdb.New`、`store.Migrate` | 借用 Gala 的 `db.Provider`。PostgreSQL 和 SQLite 都支持业务事务内发布、租户管理、投递重放和接收去重。 |
| [provider/mq](provider/mq) | `mq.New` | 借用 Gala MQ 生产者和专用消费者。驱动不支持延迟消息时提前发送提示。 |
| [provider/rdb](provider/rdb) | `whrdb.New` | 借用 Gala 的 `rdb.Provider`，使用独立有序集合。每个投递 ID 保留最早的提示，最多 65,536 条。 |

下文将两个同名适配器分别导入为 `whdb` 和 `whrdb`，把 `db` 和 `rdb` 留给 Gala 的 [数据库](../db/README.md) 和 [Redis](../rdb/rdb.go) 组件。服务创建并关闭共享连接，适配器只借用它们。

## 运行示例

在仓库根目录运行，示例无需外部服务。默认使用内存队列和本地 miniredis，发送器模拟首次 429、重试 204。加上 `-sqlite` 后使用临时数据库，退出时删除。

```sh
go run ./components/webhooks/examples
go run ./components/webhooks/examples -sqlite -provider=mq
go run ./components/webhooks/examples/receiver
```

[发送端](examples/main.go) 组合了[存储选择](examples/store.go)和[Redis 或 MQ 唤醒](examples/provider.go)。[接收端](examples/receiver/main.go) 演示同一条已验签事件到达两次只处理一次。去重状态只保存在进程内。

## 一轮真实投递

传入受控的 HTTPS 地址、该端点的 `whsec_` 密钥、稳定的事件 ID 和原始正文。下面的函数只演示一轮，服务进程应复用 Store、Sender 和 Engine。

```go
import (
    "context"

    "github.com/apus-run/gala/components/webhooks"
    "github.com/apus-run/gala/components/webhooks/provider/memory"
)

func deliver(ctx context.Context, url, secret, id string, body []byte) ([]webhooks.AttemptRecord, error) {
    store := memory.New(webhooks.StoreConfig{Ordered: true})
    sub := webhooks.Subscription{
        Tenant: "shop", Types: []string{"invoice.paid"},
        Endpoint: webhooks.Endpoint{
            ID: "accounting", URL: url, Scheme: webhooks.SchemeV1,
            Secrets: []webhooks.Secret{webhooks.NewSecret(secret)},
        },
    }
    if err := store.PutEndpoint(ctx, sub); err != nil {
        return nil, err
    }
    sender, err := webhooks.NewHTTPSender(webhooks.HTTPConfig{})
    if err != nil {
        return nil, err
    }
    defer sender.CloseIdleConnections()
    engine, err := webhooks.NewEngine(store, sender, webhooks.EngineConfig{})
    if err != nil {
        return nil, err
    }
    event := webhooks.Event{Tenant: sub.Tenant, ID: id, Type: "invoice.paid", Payload: body}
    if err := store.Publish(ctx, event); err != nil {
        return nil, err
    }
    if err := engine.RunOnce(ctx); err != nil {
        return nil, err
    }
    ids, err := store.DeliveryIDs(ctx, event.Key())
    if err != nil || len(ids) == 0 {
        return nil, err
    }
    return store.History(ctx, event.Tenant, ids[0])
}
```

## 服务运行

- 将 Engine 作为 Gala 的 [server.Server](../../server/types.go) 使用时，调用 [`Start` / `Stop`](lifecycle.go)。首次轮询后 `Ready()` 关闭，`Health()` 反映最近一次认领是否成功。支持 `OnPublish` 的存储提交后立即唤醒本机，`Wake()` 也能手动触发检查。
- 取消 `Start` 的上下文会停止认领并等待在途投递。用独立的超时上下文调用 `Stop`，超时后中断剩余请求，仍需等 `Start` 返回再关共享连接。在途任务的结算或释放失败会进入 `OnError`，同时由运行入口和正在等待的 `Stop` 返回。调用 `Stop` 或 `Start` 退出后引擎不可重启。
- 自行管理循环用 `engine.Run(ctx)`，取消上下文会同时取消发送，退出后可再次运行。仅轮询时也可把 `engine.RunOnce` 交给 [gala.Tick.Run](../../tick.go)。三个运行入口互斥，重入返回 `ErrRunning`。单轮返回 nil 只表示调度和结算正常，实际结果见 `History`。
- 使用唤醒通道时先将 Provider 传给 `NewEngine`，再启动消费者和 `engine.Run`。MQ 的生产者和消费者使用相同主题，应用负责启停。Redis 在单独协程调用 `provider.Run(ctx)`，默认每 100 毫秒检查一次。监控消费者的返回值和 `EngineConfig.OnError`。
- Redis 入队、领取通过 [`script.NoRetry`](../rdb/script/DESIGN.md#执行与重试) 直接发送一次 `EVAL`，运行账户需要 `EVAL` 权限。脚本执行后即使 Hook 报告缓存缺失，也不会再次领取。使用原生客户端，租户前缀直接写入队列键。Redis Cluster 设置 `MaxRedirects: -1`，Sentinel 集群模式设置 `MaxRetries: -1`。每个客户端使用独立配置，重定向错误由调用方处理。自定义包装器和启用自动重定向的集群会在发送前返回 `errors.ErrUnsupported`。响应丢失时消费者返回错误，应用可重启消费者，由持久化发件箱的轮询找回到期投递。
- 提示只含投递 ID。引擎按空闲名额合并队列里已有的提示，批内去重，满载时不提前认领。两条提示队列各容纳 256 项，溢出时可丢弃，轮询兜底。自定义存储实现 `Store.ClaimDue` 时，`DeliveryIDs == nil` 轮询全部，显式空切片不认领。
- 默认并发 10，轮询间隔 1 秒。每个端点的 `MaxInFlight` 默认 1。开启 `Ordered` 后固定为 1，队首退避或持租时后续事件等待。所有消费者应使用相同配置和时钟。
- 单次认领超时 `ClaimTimeout` 默认 10 秒，单次提示推送超时 `PushTimeout` 默认 1 秒。默认租约 30 秒，发送预算 10 秒，写回预算 3 秒。剩余租期不足时释放工作。每次投递使用独立的 [Gala scope](../../pkg/scope/scope.go)，同一次尝试的发送、结算和通知可以共享临时状态。停机时取消上下文，等待引擎和消费者退出，再关闭发送器的空闲连接、消息客户端和 Gala 的共享连接。

## 发布与存储

发布按 `(Tenant, ID)` 幂等。同键同类型且正文逐字节相同的重发无副作用，冲突返回 `ErrEventConflict`。租户不能为空白，事件 ID 使用不含点号和空白的可见 ASCII 字符。每个端点有跨租户唯一、不可变且不含点号的 ID。每个匹配端点生成一条独立投递。

可直接构造 `Event` 保留原始正文，也可用 [`webhooks.NewEvent(tenant, "invoice.paid", data)`](event.go) 生成带 `type`、`timestamp`、`data` 的 JSON 和唯一 ID。**重复发布要复用完整事件**，再次构造会改变时间戳和正文。正文上限为 256 KiB。事件类型由英文字母、数字、下划线组成，用点号分段。直接构造的事件仍可省略类型或正文。

### 连接业务数据库

将业务使用的同一个 `db.Provider` 传给 `whdb.New`。构造函数不修改表结构。首次安装或升级时，在发布事件、启动引擎之前显式调用 [`store.Migrate(ctx)`](provider/db/migrate.go)。迁移在一个事务中创建缺失的表，补齐到期认领和过期清理使用的索引，为旧 SQLite 库补齐管理字段和收件表，保留原有租约和历史。旧行缺少时间戳时从迁移时刻起计算留存期。迁移可以重复执行。由部署流程统一迁移的应用可在运行时跳过这一步。

```go
// 新建 PostgreSQL 连接时，postgres 来自 gorm.io/driver/postgres。
// 已有业务 Provider 的服务直接复用 p，由应用在退出时关闭它。
p, err := db.NewDB(postgres.Open(dsn))
if err != nil {
    return err
}
// keys 由 crypt.New 创建。
store, err := whdb.New(ctx, p, keys, webhooks.StoreConfig{Ordered: true})
if err != nil {
    return err
}
if err := store.Migrate(ctx); err != nil {
    return err
}
```

- **PostgreSQL** 使用 `gen_random_uuid()`、行锁和 `SKIP LOCKED`。引擎的认领、结算和释放事务显式使用 `READ COMMITTED`，不改变连接池默认值和业务事务隔离级别。认领在取得端点锁后重新检查并发额度，到期时间默认取数据库时钟。所有引擎与数据库主机应保持时钟同步。详见 [PostgreSQL 认领](provider/db/postgres.go) 和[压测结果](docs/postgres-benchmark.md)。
- **SQLite** 使用文件数据库。`store.Transaction` 和直接调用 `p.TX` 的业务代码共用 [Gala DB 的 SQLite 写锁等待策略](../db/README.md#sqlite-写锁等待)。连接参数见 [examples/store.go](examples/store.go)，新建文件的访问权限由应用控制。

```go
// 业务请求复用启动时创建的 store。
return p.TX(ctx, func(txCtx context.Context) error {
    if err := p.DB(txCtx).Create(&invoice).Error; err != nil {
        return err
    }
    return store.Publish(txCtx, event)
})
```

**先提交，再调度。** 在业务事务中用 `txCtx` 调用 `Publish`，提交后用独立的服务上下文启动引擎。数据库存储的 `ClaimDue`、`Complete`、`Release` 必须各自提交，传入同一数据库的事务上下文会返回 `webhooks.ErrInTransaction`。`Start`、`Run`、`RunOnce` 遇到该错误直接返回。发布、重放和收件去重仍能加入业务事务。

同一事务内串行调用 `Publish` 并返回错误。Gala 的 `db.AfterCommit` 在最外层提交后唤醒投递，回滚会丢弃对应的通知。调用方自行管理最外层事务、无法登记回调时，由下一轮扫描发现已提交的工作。内存存储的 `Transaction` 只保证发布批次的原子性。

使用 [crypt.New](../../pkg/crypt/README.md) 从外部保存的 32 字节密钥创建 `keys`。URL 和签名密钥按租户、端点加密绑定。重开已有数据库时继续使用原密钥，轮换时保留历史密钥，重新保存全部端点后再退役。无法解密的端点保留待投递记录，健康端点可继续推进。没有其他可认领记录时返回解密错误。

Redis 唤醒通道用 `whrdb.New(cache, "invoices", 0)`，其中 `cache` 由 `rdb.Connect` 创建。只有示例中的 Redis Streams 驱动需要通过 `rdb.Unwrap` 获取单机客户端。详见 [examples/provider.go](examples/provider.go)。

### 端点管理与重放

数据库存储提供 [`store.Tenant(tenantID)`](provider/db/admin.go)。租户 ID 由应用鉴权确定。查询其他租户的对象返回 `ErrNotFound`，批量查询或重放只匹配当前租户。

```go
admin := store.Tenant(tenantID)
ep, err := admin.CreateEndpoint(ctx, whdb.Endpoint{
    URL: endpointURL, EventTypes: []string{"invoice.paid"},
})
if err != nil {
    return err
}
// 首次登记会生成端点 ID 和 v1 密钥。通过可信渠道交付 ep.Secrets[0].Value()。
_, err = admin.UpdateEndpoint(ctx, ep.ID, whdb.EndpointUpdate{Status: new(whdb.EndpointPaused)})
return err
```

| 操作 | 对排队记录和后续发布的影响 |
| --- | --- |
| `UpdateEndpoint` 设为 `EndpointPaused` | 继续匹配新事件，暂停认领。改回 `EndpointActive` 后继续。 |
| `UpdateEndpoint` 显式设置 `EndpointDisabled` | 不再匹配新事件，把无有效租约的待投递标为失败，保留在途结算权。410 后可再次执行，方便选择性重放。 |
| `SetEnabled(..., false)`、HTTP 410 或累计熔断 | 沿用原有停用语义，停止匹配与认领，保留其余等待记录。 |
| `RotateSecret(ctx, ep.ID, overlap)` | 返回新 v1 密钥。重叠期内同时签名，传零立即撤销旧密钥。`Endpoints` 列表省略密钥。 |
| [`Deliveries`、`Attempts`、`Replay`、`ReplayFailed`](provider/db/replay.go) | 可按端点和状态查询。`Replay` 重放单条终态投递，`ReplayFailed` 按端点和创建时间批量重放失败投递。当前轮尝试计数归零，保留 ID、原文和全部历史。 |

对同一条终态投递并发调用 `Replay` 和 `ReplayFailed`，只有首次将它改为待投递的操作生效。保序队列里，已经持租的后续投递可以先完成，空出名额后再按原序号认领。重放沿用原 `webhook-id`，已经成功去重的接收端可能直接确认。重放前核对当前目标地址和处理结果。存储默认不清理。数据库的 `store.Purge(ctx, before)` **跨所有租户**清理截止时间前已结束的投递、关联历史、无引用的旧事件及旧收件标记。清理会使对应的幂等键失效，留存期应覆盖整个重试与人工重放窗口。

`ReplayFailed` 包含创建时间等于 `since` 的记录，传 `time.Time{}` 可选中全部失败记录。`Purge` 仅删除严格早于截止时间的记录，传零值不执行清理。两者都会拒绝无法用 64 位 Unix 纳秒表示的非零时间。

应用应限制数据库、WAL 和备份的访问。写回失败时租约过期后可重投。接收方须先验签，再按可信来源、租户和 `webhook-id` 去重。成功标记与业务写入应同事务提交，外部副作用使用独立幂等键。

## 接收与去重

[`NewReceiver`](receiver.go) 接受 Standard Webhooks 的 v1 或 v2a 验签器。默认最多读取 256 KiB，可设置 `WithMaxBody`。仅允许 POST，正文过大返回 413，验签失败返回 401，业务失败返回 500，成功或已处理返回 204。支持 challenge 的验签器会独立应答端点验证请求。验证请求与投递头混用时返回 400。事件 ID 必须符合发送端的字符规则，ID、时间戳和签名头各出现一次。轮换期间多个签名放在同一个头里。

```go
// standard 来自 github.com/standard-webhooks/standard-webhooks/libraries/go。
// source 是由接入配置确定的发送方、租户和消费业务的组合。
verifier, err := standard.NewWebhook(secret)
if err != nil {
    return err
}
handler := webhooks.NewReceiver(verifier, func(tx context.Context, id string, body []byte) error {
    return applyPayment(tx, id, body)
}, webhooks.WithDeduper(source, store))
mux.Handle("/hooks/paid", handler)
```

**HTTP 接收路由不要包在同库事务中。** 内置数据库去重器检测到外层事务时会拒绝执行回调并返回 500，避免提交前提前确认。直接调用 `store.Once` 仍可加入外层事务。自定义去重器要保证返回成功时业务写入已经提交。

验签通过后，[`store.Once`](provider/db/inbox.go) 以 `(source, id)` 去重。业务写入应使用传入的 `tx` 和同一个 `db.Provider`。返回错误时标记与业务写入共同回滚，允许下次重试。详见 [TLS 重放测试](examples/main_test.go)。

## 签名和结算

[HTTPSender](http.go) 使用 [pkg/ssrf](../../pkg/ssrf/README.md) 校验 URL 和拨号地址，默认仅允许公网 HTTPS，禁止跳转。每次重试保留事件 ID 与正文，重新生成时间戳和签名。发送器设置 `User-Agent: gala-webhooks`，`HTTPConfig.Timeout` 默认 30 秒，调用方截止时间更早时以调用方为准。

- v1 调用 `webhooks.NewSecret(value)`，传入以 `whsec_` 开头的 Base64 密钥，解码后为 24–64 字节。轮换时按 `ExpiresAt` 同时使用未过期的密钥。JSON 输入接受 `Value`，输出仅含过期时间。明文读取用 `Value()`，禁止写入日志。
- v2a 可将官方库的 `*WebhookAsymmetricSigner` 传给 `HTTPConfig.AsymmetricSigner`。使用外部密钥服务时，配置支持取消的 `HTTPConfig.SignDigest`，本地实现可参考 `webhooks.Ed25519Signer(privateKey)`。两个选项互斥。接收方从可信配置获取端点 ID 和公钥。见[官方测试向量](https://github.com/standard-webhooks/standard-webhooks/blob/main/spec/standard-webhooks.md#asymmetric-signatures)。

### 重试和端点限流

[`webhooks.Decide(backoff, attempts, attempt)`](policy.go) 可独立计算结算决定，`attempts` 为此前已结算的尝试次数。2xx 成功，410 停用端点，网络故障、429 和 5xx 按预算重试。超出 100–599 范围的响应码按网络失败计入预算。引擎默认最多尝试 8 次，首个重试间隔 1 秒，指数增长。

- **单条投递**取退避与 `Retry-After` 较长者，接收方要求的延迟最多按 24 小时计算。开启 `EngineConfig.RetryJitter` 会给本地退避增加最多 20% 的随机延迟，默认关闭。
- **整个端点**仅在 429、502、504 时限流。优先采用正数 `Retry-After`，上限 1 小时，缺少有效等待时间时限流 30 秒。重试耗尽仍生效。严格保序时，排队记录还需等队首完成。
- 引擎对两类等待时间都应用 `MaxDelay`，默认上限 1 小时。

重试间隔允许为零。构造引擎时会检查 `Schedule` 并拒绝负值。自定义退避策略在运行中返回负间隔或触发 panic 时，引擎通过 `OnError` 报告异常，并按 1 分钟间隔和默认 7 次重试上限兜底。已结算的次数仍计入预算，`Retry-After` 和 `MaxDelay` 继续生效。

需要跨天重试时，配置 `EngineConfig{Backoff: webhooks.DefaultSchedule(), MaxDelay: 24*time.Hour}`，使用 [9 次重试的间隔表](policy.go)。`OnNotice` 在 `Exhaust` 或 `DisableEndpoint` 成功写回后同步调用，只携带标识符和决定类型。回调应快速返回，端点当前状态可另行查询。

只有 HTTP 或网络终态失败计入熔断。次数和时长同时达到 `Subscription.FailureLimit`、`FailureAge` 才停用，默认关闭。成功清零，重试和本地错误不改变计数。重复保存相同订阅、重复设置相同启用状态或仅轮换存储主密钥时，在途请求仍会更新端点健康状态。配置或启用状态实际改变后，旧租约可结算原投递，但不能更改新配置的健康状态。用 `SetEnabled(ctx, tenant, id, true)` 恢复端点。

## 验证

[provider.go](examples/provider.go) 的配套测试 [TestProvider](examples/provider_test.go) 覆盖 MQ、Redis 和仅支持即时提示的通道，验证订阅、重复提示、并发、回调隔离和停机行为。支持延迟投递的通道还会检查提示是否提前到达。

默认跳过需要 PostgreSQL 的测试。设置 `GALA_WEBHOOKS_POSTGRES_DSN` 后执行 `make test-webhooks` 即可覆盖 PostgreSQL。测试账号需要创建 schema 的权限，每个用例只在独立的随机 schema 内迁移与清理。见 [PostgreSQL 并发测试](examples/postgres_test.go) 和 [管理与收件测试](examples/admin_test.go)。

```sh
# 在仓库根目录执行全部模块的 vet、竞态检查和端到端测试
make test-webhooks

# 只运行示例模块中的存储和唤醒测试
go test -race ./components/webhooks/examples -run '^Test(Store|Provider)$'

# 检查并发认领、事务回滚、租约到期和重放竞争
go test -race -count=5 ./components/webhooks/examples -run '^Test(Postgres|Competing|ConcurrentReplay|NoDispatch|LeaseExpires|ReplayTime|StoreTime)'

# 需要设置 GALA_WEBHOOKS_POSTGRES_DSN。只计时并发认领，默认使用 10 万条积压
go test -run '^$' -bench '^BenchmarkPostgresClaimDue$' -benchtime=10x -benchmem ./components/webhooks/examples

# 只运行真实 TLS、重试、重开和重放测试
go test -race -tags=webhookintegration ./components/webhooks/examples -run '^Test(RealPipeline|SignedReplay)$'
```

[端到端测试](examples/main_test.go) 使用临时 SQLite 文件与本机 TLS 接收端，分别验证 Redis 和 MQ 两条路径。默认用 miniredis。可用 `WEBHOOK_REDIS_ADDR` 指定专用测试 Redis 的主机和端口，或用 `WEBHOOK_REDIS_SOCKET` 指定优先使用的 Unix 套接字。仅带 `webhookintegration` 标签的测试二进制可以创建本地 TLS 发送器，普通构建仍受出站策略保护。

## 发布前检查

[Webhooks CI](../../.github/workflows/webhooks.yml) 使用 PostgreSQL 16 和 Redis 7.4。发版前以同样的服务配置运行 `make test-webhooks`，确认数据库用例实际运行，并在独立消费项目中关闭工作区、移除本地 `replace` 后验证候选模块。

本轮按 `v0.21.0` 联调。先发布含 `script` 子包的 `components/rdb`，以及 `components/retry`、`pkg/crypt`、`pkg/ssrf`。再发布 `components/db`、`components/mq/rds` 和 Webhooks 核心，最后发布三个适配器并验证示例。Redis 适配器和 Redis Streams 驱动都要求新版 RDB。外部模块无法继承本地 `replace`，请先完成[下游构建检查](../rdb/script/DESIGN.md#跨模块发布)。在仓库根目录可以预演各批次的标签清单。

```sh
bash scripts/release.sh v0.21.0 --dry-run -m components/rdb -m components/retry -m pkg/crypt -m pkg/ssrf
bash scripts/release.sh v0.21.0 --dry-run -m components/db -m components/mq/rds -m components/webhooks
bash scripts/release.sh v0.21.0 --dry-run -m components/webhooks/provider/... -m components/webhooks/examples
```
