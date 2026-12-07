# Gala Workflows 架构说明

`components/workflows` 采用**低入侵、存储驱动、可重放**的分层架构：提交端（`Client`）与执行端（`Worker`）通过按使用方拆分的 `store` 契约解耦，状态推进以存储事务和租约纪元（`Epoch`）为唯一真相源，Redis 仅作为缩短唤醒延迟的可选提示通道。

## 1. 总体分层与数据流

```mermaid
flowchart TB
    subgraph Ingress["接入层"]
        API["业务服务 / Webhook"]
    end

    subgraph Runtime["核心运行时 (workflows)"]
        Client["Client\nStart · Signal · Query"]
        Worker["Worker\nDue 扫描 · Claim 租约 · 并发槽"]
        Replay["Run 重放引擎\nStep · WaitFor · Inbox · Parallel"]
    end

    subgraph Optional["可选加速通道"]
        Redis["Redis Notifier\n提交后异步唤醒"]
    end

    subgraph Storage["存储契约与持久化 (store)"]
        Store[("GORM (6 表) / Memory\n租约纪元栅栏 · 事务提交")]
    end

    API -->|"Ref[In, Out]"| Client
    Client -->|"Command / Query"| Store
    Client -. "提交后唤醒" .-> Redis
    Redis -. "RunID" .-> Worker
    Store -->|"Due / Claim"| Worker
    Worker --> Replay
    Replay -->|"Record / Wait / Finish"| Store
```

**核心数据流向**：

1. **写入与提交**：业务服务通过带版本的泛型引用 `Ref[In, Out]` 调用 `Client.Start` / `StartOnce` / `Signal` 写入 `CommandStore`，并可通过 `Find` / `List` / `Journal` / `WaitingFor` 按需查询 `QueryStore`。
2. **双触发汇聚**：持久化提交后（若绑定外部数据库事务，则在事务提交后通过 `after_commit` 钩子）向 `Notifier` 发送 `Wakeup`；`Worker` 侧的异步唤醒与 `Worker.Run` 定期扫描共同汇聚到 `Worker.Advance`，共用同一套并发槽位、队列/定义版本过滤与 `Claim` 校验。
3. **重放与落盘**：`Worker` 领取租约并启动后台心跳续期，随后从 Handler 入口重放日志；已完成步骤从 `internal/replay.Journal` 直接读取结果，新步骤和等待条件经 `ExecutionStore` 校验租约纪元后原子落盘。

## 2. 实例状态迁移与单轮推进生命周期

```mermaid
flowchart TB
    Start(["Start / StartOnce"]) --> Pending["Pending\n待领取"]
    Pending -->|"Claim 领取租约"| Running["Running\n持租约重放执行"]

    Running -->|"WaitFor / Sleep / 退避"| Waiting["Waiting\n挂起等待"]
    Waiting -->|"Signal / 到期扫描 / 租约接管"| Running

    Running -->|"ContinueAsNew\n结转新一代实例"| Pending

    Running -->|"Finish"| Completed(["Completed\n已完成"])
    Running -->|"不可恢复错误"| Failed["Failed\n已失败"]
    Failed -->|"Client.Retry\n恢复唯一键"| Pending

    Running -. "Cancel" .-> Cancelled(["Cancelled\n已取消"])
    Waiting -. "Cancel" .-> Cancelled
```

单轮 `Worker.Advance` 的关键约束：

- **租约纪元栅栏**：`Claim` 递增 `Epoch` 并签发租约；`Worker.heartbeat` 独立于业务执行循环按 `TTL / 3` 续期，每次 `Record` / `Wait` / `SetAttribute` / `Finish` 写入均在存储层校验令牌、纪元和有效期。
- **失租即止**：一旦续期失败或超时触发 `store.ErrLeaseLost`，Worker 立即取消步骤上下文并停止写回。
- **失败与重试分离**：步骤业务错误按 `RetryPolicy` 退避重试；基础设施存储故障使本轮可重新推进；不可恢复失败进入 `Failed` 并可在终态提交后触发 `WithOnFailed` 回调。

## 3. 包依赖与模块职责

```mermaid
flowchart TB
    subgraph Core["核心 module (components/workflows · 零外部依赖)"]
        direction TB
        Root["workflows\nClient · Worker · Run · Registry"]
        Store["store\nClientStore · WorkerStore · Model"]
        Mem["memory\n内存存储"]
        Codec["codec\n压缩 · Blob 卸载"]
        Replay["internal/replay\nJournal · 路径编码"]
        ID["internal/identifier\nUUIDv7 · Hash"]
        Test["storetest\n契约测试套件"]
    end

    subgraph Contrib["contrib 独立子 module (按需引入)"]
        direction LR
        Gorm["contrib/gormstore\nGORM 持久化"]
        Redis["contrib/redisnotifier\nRedis 唤醒"]
        Otel["contrib/otelmw\nOpenTelemetry"]
    end

    Root --> Store
    Root --> Replay
    Root --> ID
    Mem --> Store
    Codec --> Root
    Test --> Store

    Gorm --> Store
    Gorm --> ID
    Redis --> Root
    Otel --> Root
```

| 模块路径 | 核心类型 / 接口 | 职责说明 |
| --- | --- | --- |
| 根包 `workflows` | `Ref[In, Out]`、`Registry`、`Client`、`Worker`、`Run` | 类型化流程定义与版本注册、启动/信号/查询 API、并发槽与租约心跳调度、可重放持久化原语（`Step`、`Do`、`WaitFor`、`Inbox`、`SleepUntil`、`Parallel`、`ContinueAsNew`） |
| `store/` | `ClientStore`、`WorkerStore`、`CommandStore`、`QueryStore`、`ExecutionStore`、`DueScanner`、`Pruner` | 按使用方拆分的存储协议、租约模型与原子提交契约 |
| `internal/replay` | `Journal`、`ParallelBranch` | 操作路径编码（`Scope` / `Parallel`）、重放日志索引与推进状态归并 |
| `internal/identifier` | `NewUUIDv7`、哈希工具 | 生成实例 ID 与确定性键哈希 |
| `memory/` | `memory.Store` | 进程内内存存储实现，用于单测、快速上手和可控逻辑时钟重放 |
| `codec/` | `Codec`、`BlobStore`、`Compressor` | 零外部依赖的大载荷压缩与外部对象存储卸载编解码器，数据库仅保存引用，避免大字段膨胀 |
| `contrib/gormstore` | `gormstore.Store`、`TableNames` | 独立子 module：基于 GORM 的持久化实现、事务绑定 `WithStore` 与提交后回调（`after_commit.go`） |
| `contrib/redisnotifier` | `Notifier` | 独立子 module：基于 Redis 的异步唤醒通道，缩短实例启动与信号投递后的调度延迟 |
| `contrib/otelmw` | `RunMiddleware`、`StepMiddleware`、`MetadataPropagator` | 独立子 module：OpenTelemetry 链路追踪、指标采集与跨进程上下文传播 |
| `storetest/` | `contract.go` | 统一存储契约与故障注入测试套件，用于验证各后端的租约栅栏、FIFO 与幂等性 |

## 4. 存储契约与 GORM 表结构

`store` 将接口按调用方拆分为 `ClientStore`（`CommandStore` + `QueryStore`）、`WorkerStore`（`ExecutionStore` + `DueScanner`）以及运维清理接口 `Pruner`。

在 `contrib/gormstore` 中，默认表前缀为 `workflow_`（可通过 `TableNames` 自定义），包含 6 张通用表：

| 默认表名 | 用途 |
| --- | --- |
| `workflow_runs` | 实例主记录、定义版本、队列、状态、唯一键、租约令牌/纪元/过期时间及唤醒时刻 |
| `workflow_run_payloads` | 实例输入、输出与元数据载荷（与主表分离，避免列表和进度查询扫描大字段） |
| `workflow_entries` | 按 `(path, kind, id)` 组织的可重放操作日志与步骤结果 |
| `workflow_attributes` | 按 `(run_id, name)` 维护的实例级键值属性 |
| `workflow_tokens` | Token 归属关系、等待指针、消费序号与截止时间 |
| `workflow_signals` | 基于 `(run_id, token, message_id)` 去重并按 FIFO 编号的外部信号队列 |

## 5. 延伸阅读

- [设计文档](../DESIGN.md)
- [编写流程指南](authoring.md)
- [装配与集成指南](integration.md)
