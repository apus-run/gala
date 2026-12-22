# 人工任务

`humantask` 是可选 Go module，用于把工作流里的人工等待接到按人查询的待办和办理记录。它与 `gormstore` 使用同一个数据库。

| 表 | 用途 |
| --- | --- |
| `workflow_tasks` | 派单、待办状态、办理人、截止时间、业务材料和表单引用。按实例和任务键去重。 |
| `workflow_decisions` | 一条任务的一次提交，通过 `task_id` 外键关联任务，保存操作者、请求 ID、动作、意见和 JSON 数据。 |

用同一个 GORM 数据库创建工作流 Store 和任务 Service，再分别调用各自的 `Migrate`。用自定义时钟时，给工作流 Client 和任务 Service 传同一时钟。任务时间以 UTC 微秒精度保存。

- `Open` 可在 `run.Step` 内批量派单。同一实例和任务键重试返回原任务，派单参数冲突时整批回滚。任务键包含阶段、轮次和办理人。
- `ListOpen`、`GetOpenTask` 和 `GetTask` 使用应用认证后的租户和人员标识。业务层负责决定哪些动作和表单内容可以提交，也负责授权 `ListDecisions` 的实例访问。
- `Submit` 在同库事务中写入决定、标记任务已提交并调用 `Client.Signal`。同一任务用相同请求 ID、动作、意见和 JSON 重试时返回原记录。比较 JSON 时忽略空白和对象字段顺序，保留数字的精确文本。冲突提交返回 `ErrConflict`。
- 使用 `WaitFor` 接收一次办理，或用共享 Token 的 `Inbox` 汇总同一轮的多条办理结果。可在启动时预登记已知 Token。动态 Token 在首次进入等待时登记，登记前提交返回 `ErrNotReady`，任务可以重试。
- `CloseOpen` 用于期限结束、取消或提前结束会签时关闭剩余待办。应用负责在这些路径调用它。提交记录表示已入队的办理事实，`WaitFor` 或 `Inbox` 决定何时消费结果。

## 在外层事务中提交

应用可以用同一事务处理本地授权或业务写入，再执行人工办理。将事务同时传给任务 Service 和工作流 Store，并使用事务回调提供的上下文。复用原 Client 和逻辑时钟可保持编解码和通知配置一致。

```go
err := gormstore.Transaction(ctx, db, func(txCtx context.Context, tx *gorm.DB) error {
    // 在 tx 上完成应用自己的授权校验和业务写入。
    scoped, err := humantask.New(tx, workflowStore.WithTx(tx), client, humantask.WithClock(clock))
    if err != nil {
        return err
    }
    _, err = scoped.Submit(txCtx, actor, request)
    return err
})
```

事务回调返回错误时，任务状态、决定和 Signal 一起回滚。最外层事务提交后才发送唤醒。确认回滚后，可以用原请求 ID 和相同内容重试。事务绑定的 Service 只在回调内使用。

从此模块目录运行 `GOWORK=off go test -race -run '^TestOuterTransactionRollbackAndRetry$' -v .` 可以复跑该契约。设置下文的 PostgreSQL DSN 时，同一测试会在 PostgreSQL 执行。

## 取消与待办对账

应用先验证调用者可以取消该实例，再调用 `CancelRun`。传入应用记录的各接收租户与明确的任务 ID。方法在同一事务中关闭这些仍开放的待办并取消 Run；如果事务回滚，两边一起恢复。已经提交的决定保留原记录。重复取消可补关剩余的指定任务。空任务清单只取消 Run，不会按 Run 批量关单。

```go
changed, err := tasks.CancelRun(ctx, humantask.CancelRunRequest{
    RunID:  runID,
    Reason: "申请人撤回",
    Tasks: []humantask.CancellationTasks{
        {TenantID: receiverTenant, TaskIDs: assignedTaskIDs},
    },
})
```

待办页使用 `ListOpen`，办理页用 `GetOpenTask`。两者只返回所在 Run 仍活跃、未过期且开放的任务。即使直接取消 Run 后任务还没清理，也不会显示为可办。`GetTask` 保留按人读取历史任务的能力。业务材料访问、协同授权撤销及重试后的重新授权由应用负责。

`ReconcileOpen` 是应用后台可调用的补偿入口。升级到包含此功能的版本后，运行 `humantask.Migrate` 会补齐按租户、状态和游标扫描的索引。每次限定一个租户和一页，按返回的 `Next` 继续扫描。它会关闭已取消或已完成 Run 的残留任务，使用 `run_cancelled` 或 `run_completed` 作为关闭原因。活跃任务保持原状态。Run 缺失时记录在 `MissingRuns`，失败实例记录在 `FailedRuns`，两者留给应用核对。失败实例可能还要重试，因此扫描不会改写其待办。对账中断后，用同一游标重试即可。

```go
page, err := tasks.ReconcileOpen(ctx, receiverTenant, humantask.PageRequest{
    After: cursor,
    Limit: 100,
})
// 保存 page.Next 供下一次扫描，并处理报告的 MissingRuns 和 FailedRuns。
```

## 科研项目复评

从此模块目录运行：

```sh
GOWORK=off go run ./examples/projectreview
GOWORK=off go run ./examples/projectreview -html > projectreview.html
GOWORK=off go test -race ./...
```

示例使用内存 SQLite，依次展示首轮专家待评、补交材料、复评待办和通过后的状态。专家提交意见、申请人补交材料都经过待办查询与 `Submit`。JSON 输出包含图定义、四个运行态视图、办理记录和最终材料版本。HTML 输出将同样的状态画在四张流程图上。

设置 `WORKFLOWS_HUMANTASK_POSTGRES_DSN` 为专用 PostgreSQL 测试库的连接 URL，可用真实数据库重复办理事务、并发提交和幂等测试。测试为每个用例建独立 schema 并在结束后清理。复评示例继续使用 SQLite。

`humantask` 依赖包含 `flowgraph` 的 `workflows v0.21.4` 与 `gormstore v0.21.3`。关闭 workspace 时，测试和示例直接使用已发布的依赖版本。
