# 编写流程

[快速上手](../README.md#快速上手) · [装配与运行](integration.md)

## 定义与启动

用 `NewRef[In, Out]` 为业务流程指定持久名称、正整数版本和输入输出类型。无需返回业务数据时，`Out` 可以用 `struct{}`。API 进程持有引用就能启动实例。同进程运行一个流程时，用 `client.NewWorker(ref.Bind(handler))`。有多个定义时，向 `client.NewWorker` 传入 `func(*workflows.Registry) error`，在函数里逐个注册并返回注册错误。每个 Worker 在构造时固定自己处理的定义版本。

输入会按实例的 Codec 保存。单据 ID、材料版本和规则快照适合作为输入。数据库连接、HTTP 客户端等依赖在应用启动时装配。

已有 `func(context.Context, In) (Out, error)` 形式的业务方法时，先用 `quote := workflows.Step("quote", pricing.Quote)` 把它作为可重放的步骤。单步流程可以直接用 `ref.Bind(quote)` 注册，多阶段 Handler 可以在其中调用 `quote(run, input)`。把已有的 `run.Step` 改为这种写法时，沿用原作用域、步骤 ID 和结果类型即可读取已有记录。

假设已有投递方法 `service.Send(ctx, itemID, idempotencyKey)`，成功时返回回执 ID。装配 Worker 时调用 `registerDispatch(registry, service.Send)`，将方法作为函数传入。工作流负责记录回执和调度重试，投递服务沿用自己的参数和去重逻辑。

```go
var dispatch = workflows.NewRef[string, string](workflows.DefinitionKey{Name: "dispatch.item", Version: 1})

func registerDispatch(
	registry *workflows.Registry,
	send func(ctx context.Context, itemID, idempotencyKey string) (string, error),
) error {
	handler := workflows.Step("send", func(ctx context.Context, itemID string) (string, error) {
		attempt, ok := workflows.CurrentAttempt(ctx)
		if !ok {
			return "", workflows.Fatal(errors.New("missing workflow attempt"))
		}
		return send(ctx, itemID, attempt.IdempotencyKey)
	}, workflows.WithRetry(4, time.Second), workflows.WithStepTimeout(5*time.Second))
	return registry.Register(dispatch, handler)
}
```

| 启动方式 | 适用场景 |
| --- | --- |
| `client.Start(ctx, ref, input)` | 每次提交都创建独立实例，返回类型化 `Handle`。 |
| `client.StartOnce(ctx, ref, key, input)` | 消息重投、按钮重复提交等需要复用实例的场合。`StartResult.Created` 表示是否新建，两种情况都可从 `StartResult.Run` 取得句柄。 |
| `client.Attach(ref, runID)` | 调用方保存了 RunID，在另一个请求或进程中重新构造句柄。`Result(ctx)` 会核对定义名称和版本。 |

`UniqueKey{Value: businessID}` 的范围是流程名称加业务键，跨定义版本共享。租户内编号应包含租户标识。同一版本命中时返回已有句柄，实例继续使用首次提交的输入。另一版本持有该键时返回 `*store.UniqueConflictError`。默认在终态释放键。如需在完成后仍复用该实例，设置 `KeepAfterFinish: true`，键会保留到实例被清理。

启动时用 `WithQueue` 选择队列，`WithDelay` 延后首次推进，`WithAttributes` 写入可筛选的字符串属性。Handler 可以用 `SetAttribute` 更新属性，`Attributes()` 返回当前快照。对每轮必须稳定的路由依据，使用持久输入或 `Step` 已记录的结果。

## 步骤、重试与重放

每次推进时，Worker 从 Handler 的开头执行。`Step` 记录成功返回的值。`Do` 适合只关心是否成功的动作。查询外部状态、调用服务或发送通知都放进步骤里。普通 Go 的 `if`、`switch` 和循环可以根据输入、已记录的结果和收到的事件决定下一步。

外部服务成功后、步骤日志提交前，Worker 仍可能中断。上例从 `CurrentAttempt(ctx)` 取出 `attempt.IdempotencyKey`，交给服务端去重。同一步骤重试时这个键稳定，`Attempt.Number` 记录尝试次数。步骤超时通过上下文传递给调用，请把步骤收到的 `ctx` 继续传给数据库或 HTTP 客户端。

| 情况 | 如何处理 |
| --- | --- |
| 步骤返回临时错误 | 默认最多尝试 3 次，含首次执行，退避从 1 秒开始。上例的 `WithRetry(4, time.Second)` 允许最多 4 次。退避期间实例挂起。 |
| 服务指定了下次可重试的时间间隔 | 在步骤中返回 `workflows.RetryAfter(err, delay)` 覆盖本次延迟。可用 `WithMaxTries`、`WithBackoff` 或 `WithStepRetry` 定义策略。 |
| 参数错误等永久故障 | 步骤返回 `workflows.Fatal(err)` 停止自动重试。耗尽次数或永久失败后，步骤返回 `*workflows.StepFailedError`。 |
| 业务作出拒绝决定 | 在 Handler 里把拒绝作为输出或分支处理，例如返回 `false, nil`。Handler 最终返回普通错误会将实例置为 `failed`。 |
| 需要记录终态失败 | 注册时传入 `WithOnFailed`。Worker 在失败状态持久化后调用它。需要随流程恢复的补偿动作写入流程步骤。 |

遇到 `Step`、`Sleep`、`WaitFor`、`Inbox.Next` 或 `Parallel` 返回的错误，通常直接向外返回。正常挂起也经这条路径交还执行权。统一用 `Fatal` 包装这些错误会把挂起变成失败。要专门处理等待超时，可以用 `errors.Is(err, workflows.ErrWaitTimeout)`，其余错误继续返回。

## 组合流程片段

**顺序和条件。** 直接调用接收 `*workflows.Run` 的普通 Go 函数。`run.Scope(id)` 让函数内部可以复用 `"check"`、`"receipts"` 等局部名称。用稳定的轮次或条目 ID 建立作用域。相同作用域内，同一类操作的 ID 每轮执行只能到达一次。作用域与所在分支共享实例、属性和挂起状态。

**并行检查。** 用 `Parallel` 为每项工作提供唯一且稳定的分支名，分支内使用传入的 `child`。下面的函数并行检查一批具有不同 ID 的条目。一个分支等待重试时，其他分支已保存的结果可供下次重放。

```go
func checkItems(run *workflows.Run, ids []string, check func(context.Context, string) error) error {
	branches := make([]workflows.Branch, 0, len(ids))
	for _, id := range ids {
		branches = append(branches, workflows.Branch{
			Name: id,
			Handle: func(child *workflows.Run) error {
				return child.Do("check", func(ctx context.Context) error { return check(ctx, id) })
			},
		})
	}
	return run.Parallel("items", branches...)
}
```

`Parallel` 在当前 Worker 中执行分支，等本轮所有分支返回后再交回控制权。需要“任意一方”或“满足数量就继续”时，可让一个 Inbox 接收各方的事件，在同一读取者内根据名单和阈值结束循环。同一并行组的不同分支读取不同的 Token。

## 等待和回调

一次性决定使用 `WaitFor`。同一实例连续接收多条事件时，使用 `Inbox` 和 `Next`。Token 的类型参数应与消息值的类型一致。API 与 Handler 可共享快速上手里的 `decisionToken` 函数。Token 在活跃实例间有唯一归属，名称应包含能区分业务对象或轮次的标识。

**接收提前到达的回调。** 若回调可能在首次等待前送达，启动实例时传 `WithClaim(token)`。批量登记字符串形式的 Token 用 `WithClaimRaw(tokens...)`。如果任务要在运行中才确定，可预先登记一个入口 Token，让消息载荷携带任务 ID。普通的 `WaitFor` 与 Inbox 首次读取会登记所用 Token。

**从 API 投递。** 先校验调用者身份、业务权限及载荷，再调用 `client.Signal(ctx, workflows.Signal[T]{RunID: id, Token: token, MessageID: eventID, Value: value})`。重投同一个事件时复用事件 ID。先检查 `error`，再检查结果的 `Kind`。

| 投递结果 | 调用方如何解释 |
| --- | --- |
| `SignalStored` | 事件已入队。同一 Token 按 FIFO 顺序读取，`Ready` 表示当前等待已经就绪并可发出唤醒提示。 |
| `SignalDuplicate` | 活跃实例仍持有该 Token，且已接收过相同消息 ID。可按已接收处理，保留第一次写入的值。 |
| `SignalNoOwner` | 未写入事件。核对 RunID、Token、实例状态和预登记时机。实例进入终态后再次投递也会得到此结果。 |

**在多个阶段复用同一段流程。** 把本轮来源名单固定在输入或步骤结果里，下面的函数按不同来源收齐回执。即使同一来源送来两个不同事件 ID，也只算一次。

```go
func awaitAll(run *workflows.Run, token workflows.Token[string], sources []string, deadline time.Time) error {
	pending := make(map[string]struct{}, len(sources))
	for _, source := range sources {
		pending[source] = struct{}{}
	}
	inbox := run.Inbox("receipts", token)
	cutoff := workflows.WithWaitDeadline(deadline)
	for i := 0; len(pending) > 0; i++ {
		source, err := inbox.Next(strconv.Itoa(i), cutoff)
		if err != nil {
			return err
		}
		delete(pending, source)
	}
	return nil
}
```

调用方使用 `awaitAll(run.Scope(batch.ID), batch.Token, batch.Sources, deadline)`。读取序号在重放时定位原读取记录，名单则由历史回执重新计算。若两个批次都可能提前收到回执，分别预登记它们的 Token。

| 业务场景 | 怎样复用这些操作 |
| --- | --- |
| OA 审批 | 单人决定用 `WaitFor`。多人会签把本轮审批人 ID 传给 `awaitAll`。若需区分同意和拒绝，消息中同时携带审批人和决定，由 Handler 选择分支。 |
| [项目申报到验收](../DESIGN.md#项目申报到验收) | 申报材料校验可用 `checkItems`。审核和立项分别等候决定，评审用一个 `Inbox` 汇总专家意见。复评和整改复验分别使用新的 `Scope` 与 Token。 |
| 调解、仲裁案件办理 | 每轮材料交换分配一个 Token。用 `Inbox` 收集各方回执，以业务系统提供的参与方名单和截止时间判断何时进入下一阶段。 |

## 定时与截止时间

| 意图 | 用法 |
| --- | --- |
| 延迟推进 | `run.Sleep("cooldown", delay)` 或 `run.SleepUntil("release", at)`。到期时间持久化，Worker 可以在等待期间推进其他实例。 |
| 单次读取最多等一段时间 | 向 `WaitFor` 或 `Inbox.Next` 传 `WithWaitTimeout(d)`，从该次读取首次登记时起算。 |
| 多次读取共享截止时刻 | 每次读取都传 `WithWaitDeadline(at)`。与相对超时同时配置时取较早者，已登记的读取沿用已存截止时间。 |
| 固定时间或随机标识以供重放 | `run.CreatedAt()` 是本代实例的 UTC 创建时间。用 `run.Now("opened")` 记录阶段开始时间，用 `run.NewID("request")` 取得可重放的 ID。 |

在截止时刻已入队的消息仍可匹配，即使 Worker 稍后才推进。若读取已记录为超时，重放会在同一位置再次返回 `ErrWaitTimeout`。迟到的消息留在该 Token 的序列中，后续用新的读取 ID 可以继续接收。

## 版本与结转

改动会影响历史日志键、步骤输出类型或执行路径时，用同一逻辑名称注册新的定义版本。先部署能处理新旧版本的 Worker，再把新提交指向新版。旧实例由原版本 Handler 推进。给已有步骤新增 `Scope` 也会改变日志键和外部幂等键。

长流程可以在一个阶段结束时返回 `run.ContinueAsNew(ref, nextInput, opts...)`，在同一逻辑名称下创建新一代实例。新实例有独立 RunID、日志和 Inbox，可切到另一已注册版本，唯一键随提交原子交接。把下一代需要的业务状态放入 `nextInput`。结转和首次启动使用同一组 `StartOption`。例如，`WithQueue` 指定下一代的队列，`WithClaim` 预登记它的 Token，`WithPurgeData` 从下一代起启用终态脱敏。

原句柄读取结果会返回 `*workflows.ContinuedError`。从其中取 `NextRunID`，用目标版本的 `ref` 调用 `client.Attach` 即可继续跟踪。

分页示例把 `WithDelay(time.Minute)` 放进 `[]workflows.StartOption`。第一页通过 `client.Start(ctx, pages, 1, opts...)` 启动，第二页通过 `run.ContinueAsNew(pages, page+1, opts...)` 结转。每一代各延迟一分钟。示例推进逻辑时钟，输出最后的页码和累计等待时间 `2 2m0s`。在模块目录运行 `go test -v ./examples/quickstart -run '^Example_continuation$'` 即可验证。[可运行示例](../examples/quickstart/main_test.go)
