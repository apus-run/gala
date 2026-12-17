# Gala Workflows 架构说明

提交端（`Client`）与执行端（`Worker`）通过按使用方拆分的 `store` 契约共享流程状态。存储在同一事务或临界区内校验租约并提交进度。Redis 可选，用于缩短唤醒延迟。报销审批的[业务架构](../DESIGN.md#业务架构)与[处理时序](../DESIGN.md#审批时序)见设计文档。

## 1. 总体分层与数据流

```mermaid
flowchart TB
    subgraph Ingress["接入层"]
        API["业务服务 / Webhook"]
    end

    subgraph Runtime["核心运行时 (workflows)"]
        Client["Client<br/>Start · Signal · Query"]
        Worker["Worker<br/>Due 扫描 · Claim 租约 · 并发槽"]
        Replay["Run 重放引擎<br/>Step · WaitFor · Inbox · Parallel"]
    end

    subgraph Optional["可选加速通道"]
        Redis["Redis Notifier<br/>提交后异步唤醒"]
    end

    subgraph Storage["存储契约与持久化 (store)"]
        Store[("GORM (6 表) / Memory<br/>租约纪元栅栏 · 事务提交")]
    end

    API -->|"Ref[In, Out]"| Client
    Client -->|"Command / Query"| Store
    Client -. "提交后唤醒" .-> Redis
    Redis -. "RunID" .-> Worker
    Worker -->|"Due / Claim / Finish"| Store
    Worker --> Replay
    Replay -->|"Record / Wait"| Store
```

1. **提交与查询。** 业务服务用类型化引用调用 `Start` 或 `StartOnce`，用 `RunID` 和 Token 调用 `Signal`。查询进度时按需调用 `Find`、`List`、`Journal` 或 `WaitingFor`。
2. **扫描与唤醒。** `Worker.Run` 扫描和 `Worker.Advance` 定向推进共用并发名额与领取条件。Client 和 Worker 可在提交后发送提示。绑定托管事务时等待外层提交，无法观察提交的外部事务由扫描发现工作。
3. **重放与写回。** Worker 领取租约并启动心跳续期，从 Handler 入口重放。已完成步骤按键读取结果，存储校验租约后写入新进度。

## 2. 实例状态迁移与单轮推进生命周期

```mermaid
flowchart TB
    Start(["Start / StartOnce"]) --> Pending["Pending<br/>待领取"]
    Pending -->|"Claim 领取租约"| Running["Running<br/>持租约重放执行"]

    Running -->|"WaitFor / Sleep / 退避"| Waiting["Waiting<br/>挂起等待"]
    Waiting -->|"条件就绪后重新领取"| Running
    Running -->|"租约过期后接管"| Running

    Running -->|"返回结果"| Completed(["Completed<br/>已完成"])
    Running -->|"ContinueAsNew"| Transfer["同一事务结转"]
    Transfer -->|"结束本代"| Completed
    Transfer -->|"创建下一代"| Next["Pending<br/>新的 RunID"]
    Running -->|"未处理的错误"| Failed["Failed<br/>已失败"]
    Failed -->|"Retry 恢复原实例"| Pending

    Pending -. "Cancel" .-> Cancelled(["Cancelled<br/>已取消"])
    Running -. "Cancel" .-> Cancelled
    Waiting -. "Cancel" .-> Cancelled
```

- **租约校验。** `Claim` 递增 `Epoch` 并签发租约。Worker 每隔约 `TTL / 3` 续期，存储在每次执行写入时校验令牌、纪元和有效期。
- **失租处理。** 暂时的续租错误会记录日志并在有效期内重试。收到 `store.ErrLeaseLost` 或本地执行期限到达时，Worker 取消步骤上下文。
- **失败与重试。** 步骤按 `RetryPolicy` 退避。基础设施故障可触发再次推进。未处理的业务错误使实例进入 `Failed`，终态提交后可触发 `WithOnFailed` 回调。

## 3. 包依赖与模块职责

```mermaid
flowchart TB
    subgraph Core["核心 module (components/workflows · 零外部依赖)"]
        direction TB
        Root["workflows<br/>Client · Worker · Run · Registry"]
        Store["store<br/>ClientStore · WorkerStore · Model"]
        Mem["memory<br/>内存存储"]
        Codec["codec<br/>压缩 · Blob 卸载"]
        Replay["internal/replay<br/>Journal · 路径编码"]
        ID["internal/identifier<br/>UUIDv7 · Hash"]
    end

    subgraph Contrib["contrib 独立子 module (按需引入)"]
        direction LR
        Gorm["contrib/gormstore<br/>GORM 持久化"]
        Redis["contrib/redisnotifier<br/>Redis 唤醒"]
        Otel["contrib/otelmw<br/>OpenTelemetry"]
    end

    Root --> Store
    Root --> Replay
    Root --> ID
    Mem --> Store
    Codec --> Root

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

[内存存储测试](../memory/store_test.go)验证数据隔离和租约时钟。[跨后端契约测试](../contrib/gormstore/store_test.go)在 GORM 模块中用同一组用例验证内存、SQLite、MySQL 和 PostgreSQL 的租约栅栏、FIFO 与幂等性。

## 4. 存储契约与 GORM 表结构

`store` 将接口按调用方拆分为 `ClientStore`（`CommandStore` + `QueryStore`）、`WorkerStore`（`ExecutionStore` + `DueScanner`）以及运维清理接口 `Pruner`。

在 `contrib/gormstore` 中，默认表前缀为 `workflow_`（可通过 `TableNames` 自定义），包含 6 张通用表：

| 默认表名 | 用途 |
| --- | --- |
| `workflow_runs` | 实例主记录、定义版本、队列、状态、唯一键、租约令牌/纪元/过期时间及唤醒时刻 |
| `workflow_run_payloads` | 实例输入、输出、错误详情、元数据与预声明 Token（与主表分离，避免到期扫描和续租读写大字段） |
| `workflow_entries` | 按实例、路径、操作种类和操作 ID 组织的可重放操作日志与步骤结果 |
| `workflow_attributes` | 按 `(run_id, name)` 维护的实例级键值属性 |
| `workflow_tokens` | Token 归属关系、等待指针、消费序号与截止时间 |
| `workflow_signals` | 按实例、Token 和消息 ID 去重并按 FIFO 编号的外部信号队列 |

## 5. 延伸阅读

- [设计文档](../DESIGN.md)
- [编写流程指南](authoring.md)
- [装配与集成指南](integration.md)
