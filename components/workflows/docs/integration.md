# 装配与运行

[快速上手](../README.md#快速上手) · [编写流程](authoring.md)

## 选择存储并启动 Worker

单元测试或单进程演示使用同一个 `memory.New()` 实例，进程退出后数据释放。需要重启恢复或让 API 与 Worker 分开部署时，使用 `contrib/gormstore`。两端连接同一个数据库并使用相同的表前缀。API 构造 Client 就能发起流程和投递回调，只有执行端需要 Registry。

下面的装配函数接收应用已打开的 `*gorm.DB`、注册函数和两端共用的选项。如果应用已有 `opts []workflows.Option`，可调用 `assemble(ctx, db, approval.Bind(approve), opts...)`。SQLite 可以用 `gorm.Open(sqlite.Open("workflows.db"), &gorm.Config{})` 打开文件，本模块 SQLite 测试使用的驱动路径为 `github.com/glebarez/sqlite`。MySQL 和 PostgreSQL 可传入应用现有的相应 GORM 连接。

```go
func assemble(
	ctx context.Context, db *gorm.DB, register func(*workflows.Registry) error, opts ...workflows.Option,
) (*workflows.Client, *workflows.Worker, error) {
	s, err := gormstore.New(db)
	if err != nil {
		return nil, nil, err
	}
	if err := s.Migrate(ctx); err != nil {
		return nil, nil, err
	}
	shared := workflows.WithOptions(opts...)
	client, err := workflows.NewClient(s, shared, workflows.WithDefaultQueue("business"))
	if err != nil {
		return nil, nil, err
	}
	registry := workflows.NewRegistry()
	if err := register(registry); err != nil {
		return nil, nil, err
	}
	worker, err := workflows.NewWorker(s, registry, shared,
		workflows.WithQueues("business"), workflows.WithConcurrency(8))
	if err != nil {
		return nil, nil, err
	}
	return client, worker, nil
}
```

1. **部署时建表。** 可以把 `s.Migrate(ctx)` 放到部署迁移程序，先完成迁移，再允许 API 与 Worker 访问存储。
2. **API 使用 Client。** 保存 `Start` 或 `StartOnce` 返回的 RunID，供后续回调和查询使用。示例将实例发往 `business` 队列，单次启动可用 `WithQueue` 覆盖。
3. **执行端运行 `worker.Run(ctx)`。** 传入服务生命周期的上下文，关闭时取消它并等待 `Run` 返回。单个 HTTP 请求的上下文适合提交命令。一次性手动推进调用 `worker.Advance(ctx, runID)`。
4. **扩容。** 多个 Worker 可共享存储。领取和续租由 Store 协调，步骤应响应上下文取消。并发上限按 Worker 实例计算，限制同时推进的实例数。单个 Handler 的并行分支数量由定义决定。Worker 丢失租约时会取消步骤上下文，过期实例由其他 Worker 重新领取。外部调用要能用同一幂等键重试。

### 共享构造选项

两端共用的构造选项有 `WithClock`、`WithLogger`、`WithCodec`、`WithDecoder`、`WithNotifier` 和 `WithPropagator`。像上面的 `assemble` 一样，用 `WithOptions(opts...)` 把 `[]workflows.Option` 包装成一项即可。它在组合时复制切片，在构造时按顺序应用其中的非空选项。可以在 `shared` 后追加专属选项，也可以用后面的 `WithLogger(workerLog)` 覆盖组内的日志设置。编译器会检查每个选项适用的角色。

需要在应用选项时增加业务判断或错误上下文，可以使用 `OptionFunc`。例如，升级 Codec 时注册当前编码器和历史解码器，并给配置错误加上操作名称。如果任一 Codec 为空或缺少 ID，构造函数会立即返回错误，调用方仍可用 `errors.Is(err, store.ErrInvalid)` 判断原因。

```go
func withCodecUpgrade(current, previous workflows.Codec) workflows.Option {
	return workflows.OptionFunc(func(o *workflows.Options) error {
		if err := o.Apply(workflows.WithCodec(current), workflows.WithDecoder(previous)); err != nil {
			return fmt.Errorf("configure workflow codec upgrade: %w", err)
		}
		return nil
	})
}
```

`DefaultOptions()` 返回独立的共享默认配置。`NewOptions(opts...)` 在默认值上按序应用选项，返回配置或第一个选项错误。已有配置可以继续调用 `Apply`，失败前已执行的修改会保留。`Validate()` 检查最终状态，Client 和 Worker 在构造时会执行这项检查。它们都保存自己的配置快照。

专属选项已存为切片时，可以写 `clientOpts := append([]workflows.ClientOption{shared}, extra...)`，再调用 `workflows.NewClient(s, clientOpts...)`。Worker 使用同样的写法，将切片声明为 `[]workflows.WorkerOption`。

- **独立装配。** 上例中的 `workflows.NewClient` 只需 `store.ClientStore`，`workflows.NewWorker` 只需 `store.WorkerStore` 和注册表。两个进程可以从相同的配置函数取得通用选项，再各自指定提交队列或领取范围。
- **同进程装配。** 将通用选项传给 Client 后，直接调用 `client.NewWorker(register, workflows.WithQueues("business"))` 即可继承这些设置。传给它的覆盖项只对这个 Worker 生效。内置的 `memory` 和 `gormstore` 同时支持提交与执行。

`WithDefaultQueue` 设置 Client 提交实例的默认队列，初始值为 `default`。`WithQueues` 设置 Worker 可以领取的队列，默认接受所有队列上已注册的定义版本。Worker 的并发上限为 16，租约为 30 秒，每 2 秒扫描到期实例，单批最多 100 条，对应 `WithConcurrency`、`WithLeaseTTL`、`WithSweepInterval` 和 `WithSweepBatchSize`。MySQL 和 PostgreSQL 用数据库时间判断租约，延迟、等待和步骤退避使用 `WithClock` 配置的逻辑时钟。

### 六张通用表

| 默认表名 | 保存的内容 |
| --- | --- |
| `workflow_runs` | 实例、定义版本、队列、状态、唯一键、租约和唤醒时间 |
| `workflow_run_payloads` | 输入、输出、错误详情、传播元数据和预声明的 Token 列表 |
| `workflow_entries` | 按作用域和操作 ID 记录的步骤、等待、尝试次数、结果和唤醒时间 |
| `workflow_attributes` | 用于检索实例的属性，例如租户 ID 或关联单号 |
| `workflow_tokens` | Token 所有者、当前待读序号、截止时间和就绪标记 |
| `workflow_signals` | 投递的消息、事件 ID、FIFO 序号和载荷 |

默认前缀为 `workflow_`。要自定义前缀，创建 Store 时传入 `gormstore.WithPrefix("billing_")`。业务实体通过 RunID 关联。字段与索引见 [GORM 模型](../contrib/gormstore/models.go)。

## 事务与提交后投递

**工作流表和业务表在同一数据库。** 用 `gormstore.Transaction` 提供的事务和上下文构造临时 Client。下例沿用快速上手的 `approval` 和 `decisionToken`。`save` 由应用提供，将 RunID 与单据关联。重复提交同一单据时应能复用已有的关联。

```go
func submit(ctx context.Context, db *gorm.DB, base *gormstore.Store, client *workflows.Client,
	expenseID string, save func(*gorm.DB, workflows.RunID) error) error {
	return gormstore.Transaction(ctx, db, func(txCtx context.Context, tx *gorm.DB) error {
		bound, err := client.WithStore(base.WithTx(tx))
		if err != nil {
			return err
		}
		key := workflows.UniqueKey{Value: expenseID, KeepAfterFinish: true}
		started, err := bound.StartOnce(txCtx, approval, key, expenseID, workflows.WithClaim(decisionToken(expenseID)))
		if err != nil {
			return err
		}
		return save(tx, started.Run.ID())
	})
}
```

回调出错则一起回滚，用绑定 Client 投递 `Signal` 也适用。若业务更新必须伴随有效投递，请在回调内同时检查 `error` 和 `SignalResult.Kind`，在 `SignalNoOwner` 时按业务决定是否返回错误。`WithStore` 沿用原 Client 的配置，绑定的 Client 和句柄只在当前事务内使用。提交后用原 Client 的 `Attach` 和已保存的 RunID 读取结果。

绑定事务里的命令通过保存点执行，最外层托管事务提交后才发出唤醒。直接绑定外部 GORM 事务时，由数据库扫描发现已提交的实例。MySQL 独立写事务采用 `READ COMMITTED`，绑定事务遵循外层隔离级别。若 PostgreSQL 报 `gormstore.ErrSignalSnapshot`，用新事务和原事件 ID 重试。

**业务库和工作流库分开。** 在托管事务的回调中使用 `StartAfterCommit`、`StartOnceAfterCommit`、`SignalAfterCommit` 或 `AfterCommit`，并传入提交后仍能使用的目标 Client。回滚会丢弃登记的回调。提交后的回调沿用事务调用方的上下文。`errors.Is(err, gormstore.ErrAfterCommit)` 表示业务事务已经提交、后续调用出错。`SignalAfterCommit` 只返回调用错误。要区分重复投递和归属失效，在 `AfterCommit` 回调里调用 `client.Signal` 并处理 `Kind`。需要跨进程崩溃可靠投递时，把待投递事件随业务数据写入 outbox，再用稳定的唯一键或消息 ID 重投。

## 接入 Redis、追踪或大载荷

**Redis 加快唤醒。** 有持久化存储和扫描 Worker 就能运行全流程。需要缩短提交或回调后的等待延迟时，引入 `contrib/redisnotifier`。独立部署的 Client 和 Worker 各自用 `WithNotifier(n)` 配置通知器。执行端让通知消费者和扫描器驱动同一个 Worker。下面使用 `github.com/redis/go-redis/v9` 的客户端和 `golang.org/x/sync/errgroup`，队列与上例一致。

```go
func runWithRedis(ctx context.Context, s *gormstore.Store, registry *workflows.Registry, rdb redis.UniversalClient) error {
	n := redisnotifier.New(rdb, redisnotifier.WithQueues("business"))
	worker, err := workflows.NewWorker(s, registry, workflows.WithQueues("business"), workflows.WithNotifier(n))
	if err != nil {
		return err
	}
	group, runCtx := errgroup.WithContext(ctx)
	group.Go(func() error { return worker.Run(runCtx) })
	group.Go(func() error { return n.Run(runCtx, worker) })
	return group.Wait()
}
```

两端使用相同的 Redis 键前缀。通知可能重复或丢失，扫描仍会处理到期实例和过期租约。扫描、Redis 和手动 `Advance` 共用该 Worker 的并发预算。

| 需要的能力 | 装配方式 |
| --- | --- |
| OpenTelemetry | 用 `otelmw.New()` 构造观测组件并检查错误。两端用 `WithPropagator(inst.Propagator())` 传播上下文，Worker 再安装 `WithRunMiddleware(inst.RunMiddleware())` 和 `WithStepMiddleware(inst.StepMiddleware())`。用 `inst.Notifier(n)` 包装发送端通知器可记录唤醒错误。 |
| 压缩或把大载荷放入对象存储 | 创建 `c := codec.New(workflows.JSONCodec{}, codec.WithBlobStore(blobs))`。`blobs` 实现该包的 `BlobStore`。两端用 `WithCodec(c)` 读写载荷，并访问同一对象存储。 |
| 替换编解码器 | Client 用 `WithCodec(newCodec)` 为新实例选择 Codec，独立 Worker 传入同一选项即可识别该 ID。两端用 `WithDecoder(oldCodec)` 注册历史 Codec，以便按已有实例的 Codec ID 读取结果、投递信号和重放。自定义 Codec 可用 `ErrCodecIO` 标记可恢复的 I/O 失败。 |
| 扩展存储 | 按使用方实现 `store.ClientStore` 或 `store.WorkerStore`，批量清理使用 `store.Pruner`。可参考[内存存储测试](../memory/store_test.go)与 [GORM 存储测试](../contrib/gormstore/store_test.go)，为每个用例创建空存储并注入可控的租约时钟。 |

[Redis 通知器](../contrib/redisnotifier/notifier.go) · [观测组件](../contrib/otelmw/instrumentation.go) · [大载荷编解码器](../codec/codec.go)

## 查询与人工操作

一个实例通常从 `pending` 经 `running` 进入 `waiting`，收到信号或定时到期后继续推进，最后进入 `completed`、`failed` 或 `cancelled`。

| 操作 | 返回值与用法 |
| --- | --- |
| `client.Find(ctx, id)` | 返回 `RunInfo, found, err`。可查看状态、版本、队列、错误、属性和下次唤醒时间。 |
| `client.List(ctx, filter)` | 可按定义、队列、状态和属性筛选。把 `page.NextID` 放入下一次的 `Filter.AfterID`，空值表示结束。状态来自用户输入时用 `ParseStatus` 校验。 |
| `client.Journal(ctx, id, page)` | 按顺序查询操作路径、状态、次数和时间。把 `NextAfter` 传给下一次的 `PageRequest.After`，直到返回 0。 |
| `client.WaitingFor(ctx, token)` | 返回正在等待该 Token 的 RunID、待读序号和截止时间。启动时仅预登记 Token，还没有到达读取点时，查询可返回 `found == false`。 |
| `handle.Result(ctx)` | 立即读取结果。运行中返回 `ErrNotReady`，失败或取消可用 `errors.Is` 检查 `ErrRunFailed` 或 `ErrRunCancelled`。结转后的实例优先返回 `ContinuedError`，提供下一代 ID。其他已脱敏实例返回 `ErrPurged`。 |
| `client.Cancel(ctx, id, reason)` | 取消活动实例并记录原因。返回值 `changed` 表示是否发生状态变更。已提交的外部副作用由业务处理。 |
| `client.Retry(ctx, id)` | 人工重启未脱敏的失败实例，保留已完成步骤和已有信号，清除失败步骤供重试。已记录的等待超时也会重放，业务上允许超时后再等一次时应使用新的读取 ID。重新占用唯一键或预登记 Token 发生冲突时返回错误。 |

**载荷与历史保留。** 启动时使用 `WithPurgeData()` 可在进入终态时清除输入、输出、故障详情等载荷。属性和操作时间等运行历史仍可查询，因此属性中只放适合保留和检索的数据。对象存储中的文件使用应用自己的保留策略。需要移除整个终态实例时，调用 `s.Prune(ctx, store.PruneRequest{Before: cutoff, Limit: 100})` 分批清理，在返回 0 时结束。当实例被清理，其保留的唯一键也会释放。

## 测试与排查

在 `components/workflows` 目录下，可以单独运行审批超时用例，也可以运行核心 module 的竞态测试。

```sh
GOWORK=off go test -v ./examples/quickstart -run TestApprovalDeadline
GOWORK=off go test -race ./...
```

GORM、Redis 和 OpenTelemetry 是独立子 module，不在核心的 `./...` 范围内。从仓库根目录运行 `make test-workflows` 可逐个执行全部四个 module 的 vet 与竞态测试；也可以进入所需的 `contrib/gormstore`、`contrib/redisnotifier` 或 `contrib/otelmw` 目录执行 `GOWORK=off go test -race ./...`。依赖安装、本地替换和发布顺序见 [核心与可选适配器](../README.md#核心与可选适配器)。

审批超时测试让独立创建的 Client 和 Worker 共用一组时钟和日志配置。先推进到 `waiting`，将时钟移到 `WakeAt`，再推进一次即可检验超时。上手示例的 Handler 将超时错误直接返回，所以该测试期望 `failed`。核心套件包含内存、ClaimCheck 和运行时测试；适配器套件包含 SQLite、模拟 Redis 和 OpenTelemetry 测试。将 `WORKFLOWS_V2_MYSQL_DSN` 或 `WORKFLOWS_V2_POSTGRES_DSN` 指向相应测试库即可运行同一套 SQL 契约，用例创建并清理随机前缀的表。[示例测试](../examples/quickstart/main_test.go) · [SQLite 重开恢复测试](../contrib/gormstore/workflow_test.go)

| 观察到的现象 | 首先检查 |
| --- | --- |
| 实例一直 `pending` | 确认 `worker.Run` 正在运行，队列、定义名称和版本匹配，`WithDelay` 的时间已到。可用 `worker.RegisteredDefinitions()` 查看已注册版本。 |
| 收到回调后仍然 `waiting` | 对照 `SignalResult.Kind`、RunID、Token 和 `WaitingFor`。已入队的信号可能属于后续读取。基础设施退避期间也可能暂缓推进。 |
| 手动 `Advance` 返回空错误，流程却没完成 | 看 `AdvanceResult.State` 与 `Status`。`AdvanceHeld` 表示其他 Worker 持有租约，`AdvanceNotDue` 表示尚未到期，`AdvanceUnsupported` 表示路由不匹配。业务失败体现在 `StatusFailed` 和实例错误中。 |
| 发布新版后出现重放错误或步骤再次执行 | 按 `Journal` 核对作用域、操作名、结果类型和调用路径。给运行中的版本保留原 Handler，为变更后的流程注册新版本。 |

## 从旧版切换

- 原来带 `WithClient` 前缀的六个通用选项去掉函数名中的 `Client`，例如现在用 `workflows.WithClock(now)` 设置 Client 时钟。`ClientOption` 和 `WorkerOption` 现在是构造选项接口。原先用自定义函数组合多项配置的地方，可将对应选项放入 `[]workflows.ClientOption` 或 `[]workflows.WorkerOption`，再用 `opts...` 传给构造函数。
- `workflows.Option` 已从函数类型改为接口。`[]workflows.Option`、内置 `With…` 和 `WithOptions(opts...)` 可以继续使用。自定义函数用 `workflows.OptionFunc(func(o *workflows.Options) error { … })` 适配，应用单项用 `o.Apply(opt)`。过去用 `*workflows.Option` 表示可选参数的地方，改用零值为 `nil` 的 `workflows.Option`。
- 结转的选项切片统一写成 `[]workflows.StartOption`。升级调用时，去掉旧选项函数名中的 `Next`，例如用 `workflows.WithDelay(delay)` 设置下一代的启动延迟。
- 原 `/v2` 调用方统一使用 `github.com/apus-run/gala/components/workflows`。需要继续读写原型默认表时，在 `gormstore.New` 中显式传 `gormstore.WithPrefix("workflow_v2_")`，部署前运行 `Migrate`。保留现有 Redis 前缀、Codec ID 和工作流定义版本。
- 旧 v1 使用基于调用次序的步骤键和不同的信号、载荷格式。切换前停止旧版新建和人工重试，让既有实例用原发布产物、原表和原回调路由排空。旧终态数据可归档，跨切换仍应生效的业务唯一键需另外保留。
- 默认或自定义前缀与旧 v1 表重名时，迁移会在修改表结构前返回 `gormstore.ErrLegacySchema`。为新模块选择独立前缀，或先完成旧表归档和切换。[兼容性说明](../DESIGN.md#兼容性)
