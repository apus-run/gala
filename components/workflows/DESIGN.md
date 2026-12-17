# Gala Workflows 设计

一张报销单可能只需等一次审批，一个科研项目从申报到验收则要经历多轮审核、专家评审和整改。应用提交工作后可以先返回受理结果。等待期间，Worker 可以处理其他任务。决定到达后，Worker 从处理函数入口重新执行，读回已保存的步骤结果，继续推进。

**应用决定业务规则，存储决定实例能否推进。** 带版本的 `Ref[In, Out]` 将启动端和处理函数关联起来。Client 提交命令，Worker 取得租约后执行，Store 保存进度。需要在进程重启后继续审批时，使用持久化存储。

[业务架构](#业务架构) · [项目申报到验收](#项目申报到验收) · [技术架构](#技术架构) · [审批时序](#审批时序) · [实例生命周期](#实例生命周期) · [定义与重放](#定义与重放) · [调度与存储](#调度与存储) · [运行与排障](#运行与排障) · [背景与参考](#背景与参考) · [理由与取舍](#理由与取舍) · [兼容性](#兼容性) · [验证](#验证)

## 业务架构

![同一张单据从申请、审批到流程完成，应用根据决定交财务处理或通知申请人](docs/business-architecture.svg)

图中沿用[快速上手](examples/quickstart/main.go)的 42 号报销单和 `expense.approval@1`。示例在内存中演示了审批通过。驳回分支、权限校验、更新单据、交财务处理和通知申请人是接入应用可以实现的业务行为。

### 从申请到办结

| 参与者 | 负责的业务决定 | 与工作流的交接 |
| --- | --- | --- |
| 申请人与报销服务 | 校验单据、金额和提交权限，决定一次申请能否重复发起 | 调用 `StartOnce`，将返回的 `RunID` 与单据关联。提交成功只表示流程已受理 |
| 审批人与回调服务 | 确定办理人、校验身份及审批轮次，保存决定和审计记录 | 用已保存的 `RunID`、约定的 Token 和上游事件 ID 调用 `Signal`。已入队的决定仍需由流程读取 |
| 流程定义 | 决定等待谁、等多久、超时后升级还是结束，如何合并多人意见 | Handler 通过 `WaitFor` 或 `Inbox.Next` 读取决定，按业务规则返回结果或进入下一阶段 |
| 财务与通知服务 | 根据最终决定更新单据、安排付款或通知申请人 | 读取 `Handle.Result` 的返回值。若必须确保后续动作可恢复，可把它们写成独立的幂等步骤或用业务发件箱投递 |
| 运营与支持 | 处理超时、撤销、人工重试和补偿 | 通过 `Find`、`Journal` 和 `WaitingFor` 定位问题。应用授权后再执行 `Cancel` 或 `Retry` |

**审批驳回也可以是一次成功执行。** 示例的 Handler 正常返回 `false, nil` 时，实例与返回 `true, nil` 时一样进入 `completed`。如果没有按时收到决定，示例直接返回 `ErrWaitTimeout`，实例进入 `failed`。要把超时表达为「已过期」或「转交上级」，应在 Handler 里显式处理这个错误。

业务单据、审批待办、人员权限和审批意见由应用维护。工作流日志记录可重放操作，同一操作多次尝试会更新同一条记录。需要保留每次审批动作或每次外部调用时，应用应单独记录审计明细。

### 哪个标识解决哪个问题

| 业务问题 | 标识和示例 | 约束 |
| --- | --- | --- |
| 这张单据是否已经提交 | `DefinitionKey.Name` 与 `UniqueKey.Value`，如 `expense.approval` 和 `42` | 同一存储内的同名流程跨版本、跨队列共享唯一键。同版本命中复用原实例，新的输入不会覆盖旧输入。示例用 `KeepAfterFinish: true` 保留到清理 |
| 哪个流程处理这次申请 | `RunID` | 标识一代实例。人工重试沿用原 ID，结转产生新 ID |
| 回调发往哪个接收点 | `Token[bool]("expense/42/decision")` | 同一存储中的一个 Token 同时只能归属一个活动实例。预声明后可接收先于等待到达的消息 |
| 上游是否在重发同一决定 | `MessageID`，如 `decision-42-1` | 在 `(RunID, Token)` 内去重。重发沿用原 ID，新决定使用新 ID。相同 ID 不会覆盖原消息 |
| 恢复后是否要再执行业务调用 | 操作路径、种类和显式 ID，如 `load-expense` | 同一实例内已完成的操作可重放。对外调用可用 `CurrentAttempt(ctx)` 提供的稳定幂等键 |

多租户应用应在鉴权后确定租户，并把租户和必要的审批轮次编码进业务键与 Token。队列用于调度，属性可用于检索，二者都不会自动隔离租户。回调处理器应核对单据与实例的绑定关系，不能仅凭请求中的 Token 授予办理权限。

### 流程组合与扩展边界

审批流程可以复用于项目管理、调解和仲裁。业务差异主要体现在办理人、轮次和进入下一阶段的条件上。

| 要扩展的内容 | 扩展方式 |
| --- | --- |
| 新流程、路由或轮次 | 注册带版本的 `Ref` 和 Handler，用 Go 的条件和循环组合 `Step`、`WaitFor`、`SleepUntil` 和 `Parallel`。如果路由来自配置，把本轮使用的规则快照放在输入或 `Step` 结果中，使恢复后的实例按同一规则继续。 |
| 多个定义共用的行为 | 把这段流程写成接收 `*workflows.Run` 的普通 Go 函数。调用方传入 `run.Scope(轮次或条目 ID)` 和策略，函数内部可始终用同一组局部操作名。 |
| 存储、唤醒和观测 | 通过 `store.ClientStore`、`store.WorkerStore` 接入持久层，通过 `Notifier` 接入唤醒通道。载荷编码使用 `Codec`，运行和步骤观测使用中间件。 |

评估扩展时先看变化发生在哪里。会签人数、立项条件和案件阶段由业务函数表达，存储或通知渠道通过适配器接入。需要新的恢复行为时，再评估现有操作能否正确组合。如果新操作要求多项引擎状态一起提交，就在存储契约中明确原子边界，并用存储契约测试验证各后端。

## 项目申报到验收

项目负责人提交科研项目申请 `A-17`，管理部门审核材料，批准立项后生成项目号 `P-083`。项目执行期间，专家评审阶段成果。结题时，验收小组对照立项任务书逐项核验。**审核看申请是否合格，评审看阶段成果，验收看约定的目标是否兑现。**

![项目从申报、审核、立项、评审到验收，包含材料补正、不予立项、成果复评和整改复验](docs/project-lifecycle.svg)

[可运行示例](examples/project/README.md)用一个流程实例跟踪一次申请，补正、复评、复验沿用同一 `RunID`。审批权限、专家名单、票数要求和超时处置由项目管理应用决定。[流程定义](examples/project/project.go) · [回调演示](examples/project/main.go) · [单元测试](examples/project/project_test.go)

### 五个阶段如何衔接

| 阶段与责任人 | 业务记录和决定 | 工作流如何推进 |
| --- | --- | --- |
| **申报** · 项目负责人 | 保存申报书、附件版本、申报单位和批次，取得申请号 | 用 `单位/批次/申请号` 作为 `StartOnce` 的业务键，保存返回的 `RunID`。补交材料通过信号告知原实例 |
| **审核** · 项目管理部门 | 核验资格与材料完整性。通过后送立项，缺件时列出补正清单 | 每版材料用独立的 `Scope`。用 `WaitFor` 收取审核决定。退回时等待新版本，再次审核并保留前一版记录 |
| **立项** · 立项决策人 | 批准后下达任务书，明确经费、交付物和验收指标。不予立项则记录理由并办结 | 等待批复。在幂等的 `Step` 中按申请号建档，返回项目号和任务书版本。未获批准可正常返回「未立项」 |
| **评审** · 专家组 | 项目负责人提交阶段成果。专家独立给出意见，汇总后通过或要求修改 | 用 `Step` 固定本轮成果版本、名单、规则和截止时间。由一个 `Inbox` 收齐意见。需要修改时，等新成果提交后开启下一轮 |
| **验收** · 验收小组 | 核对任务书、交付物和评审报告，给出通过、整改或不通过的结论 | 用 `WaitFor` 收取小组结论。整改后等待整改报告，再开启复验。最终以幂等步骤归档验收结论，返回业务结果 |

申请号在立项之前就已存在，适合关联整个流程。项目号在立项之后才产生，可写入 `project_id` 属性供查询。业务表还应保留申请号、项目号和实例 ID 的关联。签章文件、专家原始意见和验收凭证由业务系统归档，流程记录其版本或引用。

### 专家意见怎样计票

假设这一轮要求三位专家全部提交，至少两票同意才通过。每人只计首次有效意见。下面的规则用于演示，项目可按自己的评审制度调整。

| 收到的事件 | 处理方式 | 有效意见数 / 同意票 |
| --- | --- | --- |
| 甲同意，消息 `m1` | 保存意见并计票 | 1 / 1 |
| 回调服务重发 `m1` | 同一实例和 Token 下，存储按 `MessageID` 去重 | 1 / 1 |
| 甲换用 `m2` 再次提交 | 消息可以入队。流程读到后发现甲已经投过票，跳过这条意见 | 1 / 1 |
| 乙不同意，消息 `m3` | 保存第二位专家的意见，继续等待丙 | 2 / 1 |
| 期间 Worker 重启，随后丙同意，消息 `m4` | 重放此前读取记录，重建待评名单，再计入丙的一票。三人到齐，本轮通过 | 3 / 2 |

回调服务从已验证身份取得专家 ID，校验其所属项目、评审轮次和办理权限。将名单与截止时间作为输入或步骤快照交给 Handler。每次 `Next` 都使用相同的绝对截止时间，重复提交不会延长本轮期限。

<details>
<summary>查看可重放的三人评审函数</summary>

```go
package project

import (
	"errors"
	"strconv"
	"time"

	"github.com/apus-run/gala/components/workflows"
)

type Opinion struct {
	ExpertID string
	Approve  bool
}

type Round struct {
	ID       string
	Token    workflows.Token[Opinion]
	Experts  [3]string
	Deadline time.Time
}

func review(run *workflows.Run, round Round) (bool, error) {
	pending := make(map[string]bool, len(round.Experts))
	for _, id := range round.Experts {
		if id == "" || pending[id] {
			return false, errors.New("评审专家名单无效")
		}
		pending[id] = true
	}
	if round.ID == "" || round.Deadline.IsZero() {
		return false, errors.New("缺少评审轮次或截止时间")
	}

	inbox := run.Scope("review-"+round.ID).Inbox("opinions", round.Token)
	cutoff := workflows.WithWaitDeadline(round.Deadline)
	yes := 0
	for read := 1; len(pending) > 0; read++ {
		vote, err := inbox.Next(strconv.Itoa(read), cutoff)
		if err != nil {
			return false, err
		}
		if !pending[vote.ExpertID] {
			continue
		}
		delete(pending, vote.ExpertID)
		if vote.Approve {
			yes++
		}
	}
	return yes >= 2, nil
}
```

</details>

`read` 按实际读取的消息数递增，包含未计票的重复意见。因此上例有四次读取、三份有效意见。若到期仍未收齐，函数返回 `ErrWaitTimeout`，上层可转交项目管理员处理。正常挂起及其他错误应继续向外返回。

### 退回后怎样避免串用旧决定

假设 `P-083` 首次验收要求整改。负责人补交报告后，项目进入第二轮验收。此时收到一条仍指向第一轮任务的「通过」回调，如何避免它让项目提前结题？

1. **分开办理轮次。** 两轮分别使用 `acceptance-1`、`acceptance-2` 作用域，等待操作都可命名为 `decision`。Token 也要带轮次，例如 `org7/P-083/acceptance/2`。只换作用域仍会沿用同一 Token 的消息队列。
2. **按原任务路由。** 回调服务从业务任务记录取出原 `RunID` 和 Token，先核对任务是否仍在办理。旧任务关闭后拒绝继续办理。即使旧 Token 仍归当前实例所有，投往它的消息也不会满足第二轮等待。
3. **新一轮独立裁决。** 用新的验收任务、报告版本和截止时间收取复验结论。第一轮整改意见仍可追溯，立项建档步骤直接复用已经保存的结果。

如果轮次在启动时尚未确定，先持久化办理任务，再让接入服务按任务 ID 路由。需要接收早到事件时，可在启动时用 `WithClaim` 预声明一个项目入口 Token，由单一 `Inbox` 按任务和轮次分发。详见[等待和回调](docs/authoring.md#等待和回调)。

## 技术架构

![Client 通过命令和查询接口读写存储，Worker 经到期扫描或可选 Redis 提示领取租约、执行定义并写回进度](docs/architecture.svg)

图中的两组 Store 接口操作同一份实例数据。一次审批可以由 API 进程创建，由一台 Worker 登记等待，再由另一台 Worker 读到决定后完成。持久化的是输入、操作结果、等待条件和实例状态，恢复时由当前持租者按定义重建控制流。

| 职责 | 入口 | 设计约束 |
| --- | --- | --- |
| 声明与注册 | [Ref、Registry](definition.go) | 提交端只依赖类型化引用。执行端以名称和版本注册 Handler，Worker 构造时固定注册表快照 |
| 提交与查询 | [Client](client.go)、[查询](query.go) | 通过 `ClientStore` 写入命令、查询进度。提交端无需加载业务处理函数 |
| 发现与领取 | [Worker](worker.go)、[领取条件](store/model.go) | 扫描、手动推进和 Redis 消费共用本地并发名额。存储复核队列、定义版本、就绪条件和当前租约 |
| 执行与恢复 | [Run](run.go)、[步骤](step.go)、[信号](signal.go)、[重放日志](internal/replay/journal.go) | Handler 从入口执行。运行时按操作身份复用结果，新增进度在有效租约下写入 |
| 保存状态 | [存储契约](store/store.go)、[内存](memory/store.go)、[GORM](contrib/gormstore/store.go) | 两种实现都提供提交和执行接口。内存依赖同一个 Store 实例，跨进程共享与重启恢复使用同一数据库和表配置 |
| 唤醒与观测 | [Redis](contrib/redisnotifier/notifier.go)、[OpenTelemetry](contrib/otelmw/instrumentation.go) | 可选。唤醒提示只定位实例，运行和步骤中间件记录执行情况。业务结果以存储中提交的状态为准 |

[核心模块](go.mod)只依赖标准库。GORM、Redis 和 OpenTelemetry 各自是独立的 Go 模块。部署时先选择存储，再决定是否引入唤醒和观测。详见[装配指南](docs/integration.md)和[包依赖图](docs/architecture.md#3-包依赖与模块职责)。

## 审批时序

[示例](examples/quickstart/main.go)手动调用两次 `Advance`。下图省略可选的 Redis 通知。替换成常驻的 `Worker.Run` 后，每次领取和写回仍遵守相同规则。

```mermaid
sequenceDiagram
    participant A as 报销应用
    participant C as Client
    participant S as 工作流存储
    participant W as Worker
    A->>C: StartOnce，单号 42
    C->>S: Create，预声明审批 Token
    S-->>C: 返回实例 ID
    C-->>A: 返回句柄，应用保存关联
    W->>S: Claim，领取实例
    S-->>W: 输入、日志与租约
    W->>S: Wait，登记待读序号 1 和截止时间
    W->>S: Finish，挂起并释放租约
    Note over A,W: 等待审批期间，Worker 可以推进其他实例
    A->>C: Signal，决定为 true
    C->>S: 校验归属，去重并保存消息
    S-->>C: SignalStored，读取条件就绪
    C-->>A: 决定已入队
    W->>S: 再次 Claim，取得新租约
    Note over W: 从 Handler 入口重放
    W->>S: Wait，读取第 1 条消息
    S-->>W: 记录并返回 true
    W->>S: Finish，保存结果并完成实例
    A->>C: 读取 Handle.Result
    C->>S: Find，查询实例
    S-->>C: 返回定义版本和结果
    C-->>A: true，审批通过
```

### 回调和等待谁先到

| 回调抵达时机 | 存储如何处理 | 应用应如何理解 |
| --- | --- | --- |
| 已在启动时 `WithClaim`，尚未执行 `WaitFor` | 信号可提前入队。第一次等待时可以直接读到结果 | `WaitingFor` 此时可能查不到等待者。预声明保证归属，实例仍须满足启动时间 |
| 已登记等待，尚未提交挂起 | 信号和等待分别在存储中提交。挂起时 `Finish` 再检查就绪条件 | 即使第一次提示落在旧租约内，后续扫描仍能发现已就绪的实例 |
| 恰好在截止时间收到 | 对已入队的目标序号，`ReceivedAt` 等于截止时间仍可匹配，即使 Worker 稍后才读取 | 以 Client 记录的接收时刻裁决，处理服务应保持时钟一致 |
| 消息迟到或本次超时已记入日志 | 这次读取的超时结果保持不变，消费序号不前移 | 仍在运行的流程可用新的操作 ID 再读，迟到的消息可能成为下一次读取的结果 |
| Token 未登记、已经转移或实例已结束 | `SignalNoOwner`，不追加新消息 | 核对实例代次和业务绑定。不能仅依据 `err == nil` 判断送达 |

同一个活动实例重复收到相同消息时返回 `SignalDuplicate`。`SignalResult.Ready` 表示是否可以发出即时唤醒提示，流程是否完成仍须查询实例。归属、去重和截止时间分别由[信号写入](contrib/gormstore/commands.go)、[等待事务](contrib/gormstore/execution.go)和[等待裁决](store/model.go)保证。

## 实例生命周期

`Status` 描述这一代实例的执行进度。业务阶段可以记录在应用表，或将适合检索的阶段名写入属性。处于 `waiting` 的单据可能在等人、等时间，也可能在等待一次重试。

```mermaid
stateDiagram-v2
    direction LR
    state "活动实例" as Active {
        state "待领取" as Pending
        state "持租执行" as Running
        state "等待" as Waiting
        [*] --> Pending
        Pending --> Running : 到期领取
        Running --> Waiting : 挂起或退避
        Waiting --> Running : 就绪后领取
    }
    state "已完成" as Completed
    state "已失败" as Failed
    state "已取消" as Cancelled
    Running --> Completed : 返回结果或结转
    Running --> Failed : 未处理的错误
    Failed --> Pending : 人工重试
    Active --> Cancelled : 取消
```

- **接管。** Worker 异常退出后，实例可以保持 `running`。租约到期后其他 Worker 可重新领取，递增纪元并重放日志，原持有者无法再写入。
- **取消。** `Cancel` 对 `pending`、`running` 和 `waiting` 均有效。取消与正常完成竞争时，以先提交的终态为准。外部服务已经完成的动作需要业务方另行补偿。
- **人工重试。** 仅未脱敏的 `failed` 实例可恢复到 `pending`。存储重新占用唯一键与启动时预声明的 Token，冲突则整次回滚。清除失败步骤后，完成结果、已记录的等待超时和历史信号仍会重放。
- **结转。** `ContinueAsNew` 在一个事务中把当前实例标记为 `completed` 并设置 `ContinuedTo`，同时创建新的 `pending` 实例。新实例使用新的 `RunID`、日志和消息序号。需要沿用的 Token 应通过新一代的 `WithClaim` 显式声明。

## 定义与重放

### 核心设计原则

- **低入侵。** 把对 `workflows` 的依赖集中在发起流程、投递事件和编写 Handler 的代码里。业务实体和服务可以保留自己的 Go 类型和方法签名。Handler 在步骤里调用已有服务，把步骤的 `context.Context` 和业务参数传进去，同一个服务仍可独立调用和测试。
- **灵活使用。** 应用决定哪些环节需要持久化，以及何时等待、分支或并行。一个 Handler 可以只调用一个步骤，也可以用普通 Go 函数组合多个阶段。最小装配使用内存存储和同进程 Worker。需要重启恢复或分开部署时，Client 和 Worker 共享持久化存储，Redis 唤醒和追踪分别按需接入。

### 同一个引用声明持久版本和输入输出类型

应用启动端和 Worker 可以共享轻量定义包。`Ref` 持有版本和 Go 类型，处理函数在 Worker 装配时另行注册。同进程可以用 `client.NewWorker(ref.Bind(handler))` 一次绑定处理函数并继承 Client 配置。多个定义通过注册函数一起装配。独立执行进程使用 `NewWorker(store, registry)`。两条路径在构造时校验配置并固定注册表快照，部署期间可同时注册两个版本。

通用选项 `Option` 同时满足 `ClientOption` 和 `WorkerOption`。业务包可用 `OptionFunc` 把接收 `*Options` 的函数适配为通用选项。共享配置字段私有，`DefaultOptions` 每次创建独立的默认配置，`NewOptions` 在此基础上调用 `Apply`。`Apply` 跳过空选项，按序执行，遇到第一个错误立即返回。嵌套的 `WithOptions` 和三个构造入口都传播该错误。`WithOptions(opts...)` 在组合时复制切片，在每次构造时按组所在的位置执行。

`NewClient` 和 `NewWorker` 分别校验最终配置并保存快照。`client.NewWorker` 继承 Client 的共享配置，再应用本次传入的选项。注册解码器时复制映射，构造回调即使保留了 `*Options`，之后调用 `Apply` 也只会修改手中的配置。应用提供的 Codec、时钟函数和日志器可以由多个实例共用。`WithDefaultQueue` 决定 Client 的默认投递队列，`WithQueues` 决定 Worker 的领取范围，编译器检查专属选项的适用范围。

<details>
<summary>定义、注册、启动和共享选项的主要签名</summary>

```go
type DefinitionKey = store.DefinitionKey // Name string, Version uint32
type RunID = store.RunID

type Ref[In, Out any] struct{ /* private */ }
type Handle[Out any] struct{ /* private */ }

type StartResult[Out any] struct {
	Run     Handle[Out]
	Created bool
}

type UniqueKey struct {
	Value           string
	KeepAfterFinish bool
}

func NewRef[In, Out any](key DefinitionKey) Ref[In, Out]
func (r Ref[In, Out]) Bind(handle func(*Run, In) (Out, error), opts ...RegisterOption[In]) func(*Registry) error
func NewRegistry() *Registry
func (r *Registry) Register[In, Out any](
	ref Ref[In, Out],
	handle func(*Run, In) (Out, error),
	opts ...RegisterOption[In],
) error

func NewClient(s store.ClientStore, opts ...ClientOption) (*Client, error)
func (c *Client) WithStore(s store.ClientStore) (*Client, error)
func (c *Client) NewWorker(register func(*Registry) error, opts ...WorkerOption) (*Worker, error)
func NewWorker(s store.WorkerStore, r *Registry, opts ...WorkerOption) (*Worker, error)

type Option interface {
	ClientOption
	WorkerOption
	apply(*Options) error
}
type OptionFunc func(*Options) error
type Options struct{ /* private */ }

func DefaultOptions() *Options
func NewOptions(opts ...Option) (*Options, error)
func (o *Options) Apply(opts ...Option) error
func (o *Options) Validate() error
func WithOptions(opts ...Option) Option
func WithClock(now func() time.Time) Option
func WithLogger(logger *slog.Logger) Option
func WithCodec(codec Codec) Option
func WithDecoder(codec Codec) Option
func WithNotifier(notifier Notifier) Option
func WithPropagator(propagator MetadataPropagator) Option

func (c *Client) Start[In, Out any](
	ctx context.Context, ref Ref[In, Out], input In, opts ...StartOption,
) (Handle[Out], error)

func (c *Client) StartOnce[In, Out any](
	ctx context.Context, ref Ref[In, Out], key UniqueKey, input In, opts ...StartOption,
) (StartResult[Out], error)

func (c *Client) Attach[In, Out any](ref Ref[In, Out], id RunID) Handle[Out]
func (h Handle[Out]) ID() RunID
func (h Handle[Out]) Result(ctx context.Context) (Out, error)

func WithQueue(name string) StartOption
func WithDelay(delay time.Duration) StartOption
func WithClaim[T any](token Token[T]) StartOption
func WithClaimRaw(tokens ...string) StartOption
func WithAttributes(attrs map[string]string) StartOption
func WithPurgeData() StartOption
func WithOnFailed[In any](fn func(context.Context, In, error) error) RegisterOption[In]
```

</details>

`DefinitionKey` 由稳定业务名称和正整数版本组成。重复注册同一个名称和版本会返回错误。无输出的定义使用 `struct{}`。`Attach` 根据已知 ID 构造句柄，`Result` 读取和核对实例版本，按类型解码完成结果，并分别报告运行中、终态失败和已脱敏等状态。结转后，原句柄返回含下一实例 ID 的 `ContinuedError`，调用方可以用目标版本的引用附加到新实例。

`StartOnce` 的键域是逻辑工作流名称加业务键，跨定义版本共享。命中同一版本返回现有句柄，命中其他版本返回携带现有实例 ID 和定义版本的冲突。`KeepAfterFinish` 选择保留到清理，默认在终态释放。人工重试在状态切换前原子恢复原键，冲突时保留原失败状态。

### 持久化操作通过 Run 方法表达

流程中的条件分支和循环会在每轮重新计算。影响控制流的时刻、随机 ID、查询结果和外部响应应通过 `Now`、`NewID`、`Step` 等操作固定下来。要复用一段逻辑，给每轮分配稳定作用域。详见[编写流程](docs/authoring.md)。

<details>
<summary>步骤、定时、等待、并行和结转的主要签名</summary>

```go
type Token[T any] string
type Inbox[T any] struct{ /* private */ }
type Branch struct {
	Name   string
	Handle func(*Run) error
}

type RetryPolicy struct {
	MaxAttempts int
	Backoff     func(attempt int) time.Duration
}

func (r *Run) Context() context.Context
func (r *Run) ID() RunID
func (r *Run) CreatedAt() time.Time
func (r *Run) Scope(name string) *Run
func Step[In, Out any](id string, fn func(context.Context, In) (Out, error), opts ...StepOption) func(*Run, In) (Out, error)
func (r *Run) Step[T any](id string, fn func(context.Context) (T, error), opts ...StepOption) (T, error)
func (r *Run) Do(id string, fn func(context.Context) error, opts ...StepOption) error
func (r *Run) Sleep(id string, delay time.Duration) error
func (r *Run) SleepUntil(id string, at time.Time) error
func (r *Run) Now(id string) (time.Time, error)
func (r *Run) NewID(id string) (string, error)
func (r *Run) WaitFor[T any](id string, token Token[T], opts ...WaitOption) (T, error)
func (r *Run) Inbox[T any](id string, token Token[T]) *Inbox[T]
func (i *Inbox[T]) Next(id string, opts ...WaitOption) (T, error)
func (r *Run) Parallel(id string, branches ...Branch) error
func (r *Run) SetAttribute(key, value string) error
func (r *Run) Attributes() map[string]string
func (r *Run) ContinueAsNew[In, Out any](
	ref Ref[In, Out], input In, opts ...StartOption,
) error

func WithStepRetry(policy RetryPolicy) StepOption
func WithMaxTries(attempts int) StepOption
func WithBackoff(backoff func(attempt int) time.Duration) StepOption
func WithRetry(attempts int, baseDelay time.Duration) StepOption
func WithStepTimeout(timeout time.Duration) StepOption
func WithWaitTimeout(timeout time.Duration) WaitOption
func WithWaitDeadline(deadline time.Time) WaitOption
```

</details>

步骤身份由实例、作用域与分支构成的路径、操作种类和显式 ID 决定。`Scope(name)` 向路径追加一个独立编码的分段。重复进入同名作用域得到同一条路径，空名沿用当前路径。作用域共享当前分支的上下文、租约和挂起状态，属性属于整个实例。`Parallel` 创建独立的并发分支。多个作用域先后读取同一 Token 时共享一条 FIFO 消息流。

并行分支使用业务名称，重排参数顺序仍能定位同一条记录。每个作用域内重复使用同类操作 ID 会返回重放错误。将已上线的步骤移入命名作用域会改变日志键与步骤的外部幂等键，应随新定义版本发布，活跃的旧实例继续运行原处理函数。

`Step` 的首次成功和重放都返回经同一 Codec 解码的结果。步骤超时取消该次调用的上下文。当前尝试返回后，Worker 才会调度下一次尝试。每个尝试上下文带有实例 ID、步骤 ID 和尝试编号，稳定的外部幂等键由实例 ID 与步骤身份组成。外部调用成功到日志持久化之间仍可能中断，这种中断会导致步骤再次执行。

例如财务接口已受理付款，Worker 却在 `Record` 提交前退出。接管者读不到完成结果，会再次调用财务接口。步骤可调用 [`attempt, ok := workflows.CurrentAttempt(ctx)`](middleware.go) 取出尝试信息，把 `attempt.IdempotencyKey` 传给下游，并由下游持久化去重。尝试编号会随重试改变，不能作为同一笔付款的幂等键。

`WaitFor` 每次读取一条消息，`Inbox.Next` 组织多条消息的读取。同一个实例内，每个 Token 的消息按 FIFO 消费，先后执行的作用域可以接续读取。超时记录为 `ErrWaitTimeout` 并保留原消费位置，下一次读取可以收到迟到的消息。同一并行组内，一个 Token 只能由一个分支读取，此约束也适用于嵌套分支。

`WithWaitTimeout(d)` 从本次读取首次登记时起算。`WithWaitDeadline(at)` 可让同一阶段的多次读取共用截止时刻，两项同时指定时取较早者。首次登记后按已保存的截止时刻裁决。已入队、接收时间恰好等于截止时刻的消息仍可匹配，即使 Worker 稍后才恢复。`run.CreatedAt()` 提供本代实例的 UTC 创建时间，使用 `WithDelay` 的实例也可以从提交时起算。需要从阶段开始计时时，可以用 `run.Now("opened")` 记录进入该阶段的时间。

GORM 将作用域编码在 `workflow_entries.path` 中，实例时间来自 `workflow_runs.created_at`。等待使用 `workflow_entries.wake_at` 和 `workflow_tokens.deadline`，由 `Wait` 事务一次写入，第三方 Store 可以直接复用相同契约。

`Parallel` 等待本轮启动的全部分支返回。已挂起的分支不能继续执行持久化操作，其他已启动分支仍可以完成并保存自己的结果。Handler 通过返回挂起结果结束本轮。真实业务失败优先于普通挂起。租约丢失会取消执行上下文并停止写回。日志存储故障使本轮可重新推进，步骤业务错误仍由步骤退避策略处理。

`SetAttribute` 按键写入。SQL 实现可以在租约事务内对 `(run_id, name)` 执行 upsert，内存实现按相同契约更新单个键。`Attributes` 返回一次快照。并行分支能够更新不同键，同键的业务合并规则应由工作流显式决定。

`ContinueAsNew` 只能在并行分支外调用，每轮推进最多结转一次。目标引用必须沿用同一个工作流名称，版本可以不同。应在结转前部署能领取目标版本的 Worker。队列和属性默认继承，唯一键随执行链原子交接。`Start`、`StartOnce` 和 `ContinueAsNew` 共用 `StartOption`，结转时传入的选项作用于新一代。新 Inbox 从第一条消息开始，跨代需要的业务状态随新输入传递。

### 信号绑定实例，查询按需读取

<details>
<summary>信号、查询、取消和重试的主要签名</summary>

```go
type Signal[T any] struct {
	RunID     RunID
	Token     Token[T]
	MessageID string
	Value     T
}

func (c *Client) Signal[T any](ctx context.Context, req Signal[T]) (SignalResult, error)
func (c *Client) WaitingFor[T any](ctx context.Context, token Token[T]) (WaitInfo, bool, error)
func (c *Client) Find(ctx context.Context, id RunID) (RunInfo, bool, error)
func (c *Client) List(ctx context.Context, filter Filter) (RunPage, error)
func (c *Client) Journal(ctx context.Context, id RunID, page PageRequest) (JournalPage, error)
func (c *Client) Cancel(ctx context.Context, id RunID, reason string) (bool, error)
func (c *Client) Retry(ctx context.Context, id RunID) (bool, error)
```

</details>

如果回调涉及的任务要在运行中才确定，可在启动时按唯一业务键登记一个入口 Token，让消息携带任务 ID，由一个 Inbox 读取和分发。直接投递到尚无归属的专用 Token 会返回 `SignalNoOwner`。

`Client.Find` 返回实例摘要和属性。`Journal` 通过游标读取步骤记录。`WaitingFor` 提供管理员或业务端定位等待者的入口，真正投递时仍以信号事务中的归属检查为准。

### 从单次等待扩展到单据校验

下面的 `expense.approval@2` 在等待前增加了读取单据的步骤。它的输入输出类型、Token 名称和超时规则都与快速示例的 `@1` 不同。这里从首次登记等待起算 48 小时，`@1` 从实例创建起算 24 小时。`load` 由 Worker 所在应用注入，回调由 API 所在应用调用。

<details>
<summary>查看第二版审批的定义、启动与回调示例</summary>

```go
package approvals

import (
	"context"
	"errors"
	"time"

	"github.com/apus-run/gala/components/workflows"
)

type Input struct{ ExpenseID string }
type Decision struct{ Approved bool }
type Expense struct{ Open bool }

var Approval = workflows.NewRef[Input, Decision](
	workflows.DefinitionKey{Name: "expense.approval", Version: 2},
)

func token(expenseID string) workflows.Token[Decision] {
	return workflows.Token[Decision]("expense/" + expenseID + "/approval")
}

func Register(r *workflows.Registry, load func(context.Context, string) (Expense, error)) error {
	loadExpense := workflows.Step("load-expense", load)
	return r.Register(Approval, func(run *workflows.Run, in Input) (Decision, error) {
		expense, err := loadExpense(run, in.ExpenseID)
		if err != nil {
			return Decision{}, err
		}
		if !expense.Open {
			return Decision{}, workflows.Fatal(errors.New("expense is closed"))
		}
		return run.WaitFor("wait-approval", token(in.ExpenseID), workflows.WithWaitTimeout(48*time.Hour))
	})
}

func Start(ctx context.Context, client *workflows.Client, expenseID string) (workflows.Handle[Decision], error) {
	started, err := client.StartOnce(
		ctx, Approval, workflows.UniqueKey{Value: expenseID}, Input{ExpenseID: expenseID},
		workflows.WithQueue("expenses"), workflows.WithClaim(token(expenseID)),
	)
	return started.Run, err
}

func Deliver(
	ctx context.Context, client *workflows.Client, id workflows.RunID,
	expenseID, eventID string, decision Decision,
) (workflows.SignalResult, error) {
	return client.Signal(ctx, workflows.Signal[Decision]{
		RunID: id, Token: token(expenseID), MessageID: eventID, Value: decision,
	})
}
```

</details>

重放时，`load-expense` 会返回之前记录的快照。审批期间若允许单据被撤销或金额发生变化，应在最终写入时再次核对业务状态和版本。继续使用相同单号发起另一轮审批时，还要确定唯一键的保留策略和旧回调的处理方式。

## 调度与存储

### 扫描与定向唤醒

`Worker.Run` 启动时立即扫描，之后默认每 2 秒扫描一批，每批最多 100 条。手动 `Advance`、Redis 消费和扫描拿到的是候选实例 ID。三条路径先取得同一个 Worker 的执行名额，再调用存储的 `Claim`。默认最多同时推进 16 个实例，单个 Handler 内的 `Parallel` 分支数量由流程定义控制。

<details>
<summary>Worker 入口与通知接口</summary>

```go
func (w *Worker) Advance(ctx context.Context, id RunID) (AdvanceResult, error)
func (w *Worker) Run(ctx context.Context) error

type Wakeup struct {
	RunID RunID
	Queue string
	At    time.Time
}

type Notifier interface {
	Notify(ctx context.Context, wakeup Wakeup) error
}
```

</details>

[Worker](worker.go) 的队列过滤为空时接受所有队列，未注册任何定义时不领取工作。[Redis 消费者](contrib/redisnotifier/notifier.go)默认只读 `default` 队列。上面的第二版示例发往 `expenses`，若要接收该队列的提示，还须为通知器配置 `redisnotifier.WithQueues("expenses")`。

- **即时提示。** 提交后，Client 可以为新建实例、就绪信号和成功的人工重试发出通知。Worker 也可以根据 `FinishResult.Wakeup` 安排下一次推进。Redis 就绪列表只保存实例 ID。
- **延迟提示。** Redis 有序集合按实例 ID 保留较早的提示，默认每 500 毫秒检查到期项。默认超过 5 分钟的提示会被跳过。因此，即使启用了 Redis，24 小时审批期限仍要靠存储扫描发现。有效信号可单独触发即时唤醒。
- **重复或遗漏。** 存储复核队列、版本、到期时间、信号和租约。提前或重复的提示不能提前执行步骤。通知失败由[运行时](config.go)记录警告，已提交的命令仍然有效。需要通知错误指标时，用 [OpenTelemetry 适配器](contrib/otelmw/instrumentation.go)包装通知器。

### 两套时钟和一份租约

应用逻辑时钟决定实例创建时间、延迟启动、步骤退避、消息接收时间和等待截止时间。存储的系统时钟决定租约是否有效。默认租期 30 秒，Worker 每隔约三分之一租期续租。独立计时器跟踪本地执行期限，续租 I/O 阻塞时也能取消步骤上下文。

`Claim` 在一次原子操作中返回实例、日志快照和租约。租约包含实例 ID、随机令牌、递增纪元和过期时间。续租或写入必须同时满足实例正在运行、令牌与纪元匹配、租约尚未到期。普通续租错误会记录警告并在剩余时间内继续尝试。确认失租或本地期限到达时停止本轮执行。即便旧 Worker 在取消后继续运行，存储也会拒绝失效的写入。

### 业务事务与提交后通知

| 场景 | 写入方式 | 故障边界 |
| --- | --- | --- |
| 单据和流程共用数据库 | 在 [`gormstore.Transaction`](contrib/gormstore/transaction.go) 中用 `client.WithStore(s.WithTx(tx))` 绑定临时 Client，传入回调的上下文，将单据关联与 `StartOnce` 或 `Signal` 一起提交 | 内层命令使用保存点，最外层托管事务提交后才通知。回滚时丢弃对应通知。事务外用原 Client 和 `Attach` 读取结果 |
| 接入已有外部 GORM 事务 | 用 `WithTx` 绑定已有事务，或由 `NewWithSession` 按上下文解析会话 | 未接入托管提交回调时，依靠 Worker 扫描发现已提交工作 |
| 业务库和工作流库分离 | [提交后回调](contrib/gormstore/after_commit.go)使用事务结束后仍可用的 Client。要求崩溃后可恢复时，业务事务同时写入发件箱，由独立任务按原业务键或事件 ID 重投 | `ErrAfterCommit` 表示业务事务已经提交、后续回调失败。进程在提交与回调之间退出会留下投递缺口 |

要求业务写入必须伴随有效的信号投递时，在事务内同时检查 `SignalResult.Kind` 和 `error`，明确如何处理 `SignalNoOwner`。`SignalAfterCommit` 只报告调用错误，需要判断归属时应在 `AfterCommit` 回调里直接调用 `Signal`。详见[事务与提交后投递](docs/integration.md#事务与提交后投递)。

### 存储接口按使用方拆分，原子操作保持完整

[接口](store/store.go)和[模型](store/model.go)位于 `workflows/store`，根包提供 `RunID`、`DefinitionKey` 和 `Status` 等公共别名。

<details>
<summary>存储模型与接口签名</summary>

```go
type DefinitionKey struct {
	Name    string
	Version uint32
}

type WorkerFilter struct {
	Queues      []string
	Definitions []DefinitionKey
}

type ClaimRequest struct {
	RunID      RunID
	Filter     WorkerFilter
	LogicalNow time.Time
	TTL        time.Duration
}

type DueRequest struct {
	Filter     WorkerFilter
	LogicalNow time.Time
	Limit      int
}

type Lease struct {
	RunID     RunID
	Token     string
	Epoch     uint64
	ExpiresAt time.Time
}

type CommandStore interface {
	Create(ctx context.Context, req CreateRequest) (CreateResult, error)
	Signal(ctx context.Context, req SignalRequest) (SignalResult, error)
	Cancel(ctx context.Context, req CancelRequest) (bool, error)
	Retry(ctx context.Context, req RetryRequest) (bool, error)
}

type QueryStore interface {
	Find(ctx context.Context, id RunID) (RunRecord, bool, error)
	List(ctx context.Context, filter Filter) (RunPage, error)
	Journal(ctx context.Context, id RunID, page PageRequest) (JournalPage, error)
	WaitingFor(ctx context.Context, token string) (WaitRecord, bool, error)
}

type ExecutionStore interface {
	Claim(ctx context.Context, req ClaimRequest) (Claim, error)
	Renew(ctx context.Context, lease Lease, ttl time.Duration) (Lease, error)
	Record(ctx context.Context, lease Lease, entry Entry) error
	Wait(ctx context.Context, lease Lease, req WaitRequest) (WaitResult, error)
	SetAttribute(ctx context.Context, lease Lease, key, value string) error
	Finish(ctx context.Context, lease Lease, outcome Outcome) (FinishResult, error)
}

type DueScanner interface {
	Due(ctx context.Context, req DueRequest) ([]DueRun, error)
}

type Pruner interface {
	Prune(ctx context.Context, req PruneRequest) (int64, error)
}

type ClientStore interface {
	CommandStore
	QueryStore
}

type WorkerStore interface {
	ExecutionStore
	DueScanner
}

type SignalTargetStore interface {
	SignalCodecID(ctx context.Context, id RunID) (codecID string, active bool, err error)
}

type CommitScheduler interface {
	AfterCommit(ctx context.Context, notify func(context.Context))
}
```

</details>

| 操作 | 单次调用的提交边界 |
| --- | --- |
| `Create` | 主记录、载荷、唯一键、属性和预声明 Token 一起提交。Client 持有写入结果后才能发通知 |
| `Claim / Renew / Record` | 领取时复核可执行条件并递增纪元。续期和步骤写入检查令牌、纪元和过期时间。领取结果包含同一租约下的实例与日志快照 |
| `Wait` | 同时处理 Token 所有权、首次截止时间、目标序号、等待行和日志。已到达或超时时直接写入最终等待结果并清除等待指针。未到达时保存等待状态并返回 |
| `Signal` | 所有权检查、消息去重、FIFO 编号和就绪标记一起提交。提交失败时调用方可以用原消息 ID 重试 |
| `Finish` | 推进结果、释放租约和更新可调度状态一起提交。结转在同一事务中结束旧实例、创建新实例并为它保留显式声明的 Token。新实例的日志和 Inbox 从头开始 |
| `Cancel` | 复核实例仍处于活动状态，写入取消原因与结束时间，释放租约和 Token，按保留策略处理唯一键与载荷 |
| `Retry` | 恢复唯一键和预声明 Token 并删除失败步骤，保留完成步骤和历史信号 |
| `Prune` | 在有界批次内锁定并复核终态，再删除主记录和关联数据 |

`DueRequest.Limit` 必须为正数。`WaitRequest` 带日志键、Token、目标序号和首次截止时间。`WaitResult` 显式区分已到达、未到达与超时。`Outcome` 区分挂起、完成、失败和结转，存储只接受对应分支所需的数据。挂起时同步检查有没有在此轮到达的信号，`FinishResult` 返回最新的唤醒信息。

### 六张表分别保存什么

[GORM 模型](contrib/gormstore/models.go)将频繁更新的调度字段和大载荷分开。默认表名由 [DefaultTableNames](contrib/gormstore/tables.go) 生成，部署时显式执行 `Migrate(ctx)`。核心模块的内存实现通过锁保护相同的状态转换。

| 表 | 关联与用途 |
| --- | --- |
| `workflow_runs` | 以实例 ID 定位，包含定义版本、队列、状态、唯一键、租约纪元、下次唤醒时间和下一代实例 ID |
| `workflow_run_payloads` | 按实例保存输入、输出、错误详情、传播元数据和预声明 Token。扫描和续租可以单独访问主表 |
| `workflow_entries` | 按实例与操作身份定位步骤和等待记录，保存尝试次数、结果、截止时间和读取序号。更新同一操作保留原序号 |
| `workflow_attributes` | 按实例与属性名保存可检索字段，如单号、阶段和部门 |
| `workflow_tokens` | 保存 Token 的当前归属、待读序号、截止时间与就绪标记，终态释放归属 |
| `workflow_signals` | 按实例、Token 和消息 ID 防重，按序号读取。未脱敏的失败实例保留信号供人工重试 |

[Codec](codec/codec.go) 可以压缩载荷或把大对象托管到外部存储。实例记录 Codec ID。升级时，提交端和执行端都应保留历史解码器，让此前的信号、步骤结果和最终输出仍可读取。

### 包依赖从运行时和适配器指向存储协议

<details>
<summary>核心模块与独立适配器的目录结构</summary>

```text
components/workflows/
  go.mod          核心 module，仅依赖标准库
  definition.go   类型化引用、注册表
  client.go       启动、信号、运行句柄和人工操作
  query.go        实例与操作日志的分页查询
  run.go          作用域、并行分支和结转
  step.go         步骤、退避和持久定时
  signal.go       单次等待和顺序收件箱
  worker.go       领取、续租、重放及有界调度
  store/          存储模型、命令与执行接口
  internal/
    identifier/   实例 ID、租约令牌和哈希
    replay/       操作身份、日志索引和读取顺序
  memory/         内存存储
  codec/          压缩与载荷卸载
  contrib/
    gormstore/    数据库事务、迁移和提交后通知
    redisnotifier/ Redis 唤醒提示
    otelmw/       OpenTelemetry
```

</details>

三个适配器依赖核心，核心的生产代码和测试均不依赖它们。`gormstore` 与核心共享 `internal/identifier`。各模块的测试入口与发布顺序见 [README](README.md#开发验证与发布)。

## 运行与排障

### 先判断本轮推进，再判断业务结果

`Advance` 只负责推进一轮。先检查调用错误，再看 `AdvanceResult.State`。当 `State == AdvanceApplied` 时，`Status` 才描述本轮提交后的状态。`AdvanceApplied` 和 `StatusFailed` 可以同时出现。读取 [`Handle.Result`](client.go) 时，运行中的实例立即返回 `ErrNotReady`，不会阻塞到审批结束。

| 现象 | 核对内容与处置 |
| --- | --- |
| 一直处于 `pending` | 对照实例队列、定义名称和版本，查看 `RegisteredDefinitions()`。`AdvanceUnsupported` 表示路由不匹配，`AdvanceNotDue` 表示领取条件尚未满足 |
| 收到回调后仍是 `waiting` | 按 `RunID` 查询 `Journal`，对照 `WaitingFor` 的序号与截止时间、信号投递结果和步骤退避。检查定期扫描是否在运行 |
| 长时间处于 `running` | `AdvanceHeld` 表示已有有效租约。核对步骤依赖和续租情况。`AdvanceLeaseLost` 表示此次推进已经失去写入权，等待有效持有者继续 |
| 收到 `AdvanceEnded` | 用 `Find` 区分已结束与实例不存在。若有 `ContinuedTo`，用下一代的定义和 ID 调用 `Attach` |
| 步骤多次调用外部服务 | 检查步骤键、尝试编号和 `StepInfo.Replayed`，区分中间件观察到的重放与真正的外部请求。核对下游是否按稳定幂等键去重 |
| 部署后出现重放或解码错误 | 确认旧版本的 Handler、操作路径和历史 Codec 仍可用。影响操作身份或载荷结构的变更使用新版本，先部署能处理它的 Worker |

### 什么时候重试

| 故障位置 | 默认处置 |
| --- | --- |
| 步骤返回普通错误 | 默认最多尝试 3 次，含首次。两次重试分别等待 1 秒和 2 秒。`RetryAfter` 可指定本次等待时间，`Fatal` 结束当前步骤的自动重试。Handler 可处理最终错误或返回失败 |
| 步骤超时 | `WithStepTimeout` 取消本次调用的上下文，业务函数需主动响应。当前调用返回后才能记录结果并安排下一次尝试 |
| 操作日志暂时写入失败或载荷读取遇到可恢复错误 | 若 `Finish` 仍能提交，实例挂起并设置 1 秒基础设施退避，期间就绪信号也不能绕过退避。若未能提交，租约到期后可接管 |
| 实例进入 `failed` | 注册的 `WithOnFailed` 在失败提交后执行，回调出错会记录日志。可靠补偿应作为可恢复的业务操作设计。修复根因后再决定是否调用 `Retry` |

### 查询与数据留存

按定义、队列、状态或属性调用 `List`，用 `NextID` 继续翻页。已知实例后，`Find` 返回摘要，`Journal` 用 `NextAfter` 逐页读取操作。详细示例见[查询与人工操作](docs/integration.md#查询与人工操作)。

- **终态脱敏。** `WithPurgeData()` 在终态清除输入、输出、错误详情等载荷，仍保留属性与操作时间。普通已脱敏实例读取结果返回 `ErrPurged`，已结转实例优先返回 `ContinuedError`。属性不宜存放敏感审批意见。
- **整批清理。** 运维程序通过 `store.Pruner` 按截止时间和批量上限清除终态实例。清理会释放保留的唯一键。若一笔报销永久只允许支付一次，支付端还应保留自己的业务约束。外部对象存储另设留存策略。

## 背景与参考

旧版的 `RegisterWithOutput` 能检查处理函数签名，启动请求仍接收名称字符串和独立推断的输入类型，传错类型时会在 Worker 解码阶段失败。`Find` 同时读取实例和完整步骤记录，进度轮询的读量会随运行历史增长。旧版 `Store` 也将公开查询、租约、信号和清理放在同一个接口。

原型设计参考了 `go-framework-0.x/workflow`，所属模块为 `go.laravel.com`。以下做法直接影响 Gala 的设计。

| 参考实现 | 对 Gala 的启发 |
| --- | --- |
| `workflow.go:137,224` 在构造时收集定义，通过 Go 类型和持久名称找到处理函数 | 启动时校验注册表。把输入、输出和持久版本放在同一个类型化引用里 |
| `run.go:223,667,794,850` 在 `Run` 上提供泛型步骤、等待和 Inbox，并检查重复步骤名 | 使用泛型方法和显式操作名。单次等待与顺序收件箱各有独立契约 |
| `advance.go:60,310,327` 一条队列消息推进一个实例一次，恢复扫描补发到期任务 | 将单轮推进和常驻调度分开。任务通知只需携带实例定位信息 |
| `start.go:199,224,366` 区分新建、复用、提交后执行，信号根据投递结果决定是否唤醒 | 用结构化结果表达写入是否发生，在事务提交后发出唤醒提示 |
| `store.go:27` 直接写明租约和信号的原子约束，`run.go:907` 单独记录存储故障 | 将这些约束写入接口并逐个验收。Gala 现有的纪元栅栏、事务释放和重试占键提供实现基础 |

本模块的 [go.mod](go.mod) 声明 Go 1.27。`Client`、`Registry` 和 `Run` 使用泛型方法，调用处可以从引用或函数签名推断类型。

Laravel Go 的官方文档用同一个 Handler 表达普通控制流、可重放的步骤和多次事件读取。每次推进都从函数入口执行，因此操作需要稳定的身份。其 Inbox 示例为每次读取设置相对超时。Gala 把这两个约束分别用于可复用片段的命名和跨多次读取的固定截止时间。[Handler 重放规则](https://laravel.com/go/docs/workflows#rules-for-handle) · [Inbox 的读取与超时](https://laravel.com/go/docs/workflows#inboxes)

Laravel 提供提前登记 Token、签名回调地址和可手动推进时间的测试工具。Gala 在传输边界使用 `Client.Signal`，让 HTTP、队列或应用命令共享一种投递协议。回调地址、签名和权限由接入方处理。流程定义的测试可用内存存储、可控逻辑时钟和 `Worker.Advance` 驱动真实重放。[回调与提前投递](https://laravel.com/go/docs/workflows#early-resumes) · [回调地址](https://laravel.com/go/docs/workflows#resume-urls) · [工作流测试](https://laravel.com/go/docs/workflows#running-a-workflow-in-a-test)

## 理由与取舍

| 决策 | 对调用方和实现的影响 |
| --- | --- |
| 泛型注册引用与参考包的结构体反射注册 | 反射能直接接收业务结构体，签名检查在注册时发生。类型化引用需要显式声明输入输出，错误在编译时暴露，持久版本也独立于 Go 包名和结构体名 |
| 显式挂起和参考包的 `runtime.Goexit` | `Goexit` 能从挂起操作直接结束 goroutine，同时让执行器负责区分退出原因并等待所有任务。显式返回要求 Handler 传播错误，让步骤、并行分支和中间件共享可检查的控制流 |
| Redis 提示和参考包的内部队列 Job | 持久队列能复用现成的重试与运维设施。Gala 的可选 Redis 提示需要保留数据库扫描，换来纯内存或单库运行与同一套领取规则 |
| 库版本与业务定义版本分开 | `DefinitionKey.Version` 约束业务流程的日志重放。一个模块中的 Worker 可以同时注册需要继续推进的业务定义版本 |

## 兼容性

原型的源码收拢到 `components/workflows`，应用统一使用该导入路径。原型实例继续使用已经写入的定义版本、日志键和 Codec ID。GORM 默认表前缀为 `workflow_`。要继续读取以原型默认前缀建表的数据，显式配置 `gormstore.WithPrefix("workflow_v2_")`。Redis 前缀 `wf:v2:` 及对象存储键格式沿用原型配置。

| 旧 v1 调用 | 当前调用 |
| --- | --- |
| `RegisterWithOutput(w, name, fn)` | `registry.Register(ref, fn)`，由 `Ref` 同时声明输入、输出与版本 |
| `Start(ctx, client, name, in)` | `client.Start(ctx, ref, in)`，返回类型化句柄 |
| `Step(run, name, fn)`、`WaitFor(run, name, token)` | `run.Step(name, fn)`、`run.WaitFor(name, token)` |
| `Resume(ctx, client, token, value)` | `client.Signal(ctx, Signal[T]{…})`，包含目标 RunID 和事件 ID |
| `Client.Find` 加载完整步骤 | `client.Find` 读取实例，`client.Journal` 分页读取步骤 |
| `Worker.RunSweeper` 与通知消费者分别驱动 | `worker.Run` 扫描，两种触发方式共用 `worker.Advance` 的执行预算 |
| `Client.Prune` | 运维程序调用 `store.Pruner` 批量清理 |

旧 v1 日志依赖调用次序和分支下标，信号记录也缺少消息 ID 和读取者绑定。切换前停止旧版新建和人工重试，用已有的发布产物及回调路由排空旧版实例，再切换到当前模块。长期等待的实例由业务确认继续排空或按检查点重建。旧版终态表可归档，仍须保留的永久唯一键由业务侧持久化。

## 验证

在仓库根目录运行 `make test-workflows`。它逐个进入[核心模块](go.mod)和三个独立适配器，执行 `go vet` 和带竞态检测的测试。仅运行核心目录的 `go test ./...` 会跳过三个子模块。

```sh
cd components/workflows
GOWORK=off go run ./examples/quickstart
GOWORK=off go test -v ./examples/quickstart -run '^TestApprovalDeadline$'
```

第一条 Go 命令应先看到 `waiting`，再看到 `completed` 和审批通过 `true`。第二条把逻辑时钟推进到截止时刻，验证缺少审批决定时的失败路径。

| 设计约束 | 可执行依据 |
| --- | --- |
| 申请、回调、超时与结转 | [快速上手测试](examples/quickstart/main_test.go) |
| 保序、重复命令、并发领取、租约、重试、结转与清理 | [内存与 SQL 后端的共用契约测试](contrib/gormstore/store_test.go) |
| 并行分支重排、跨作用域读取、延迟消息和稳定幂等键 | [Worker 测试](worker_test.go) |
| 续租阻塞、执行期限延长与对象存储 I/O 恢复 | [恢复测试](recovery_test.go) |
| SQLite 关闭后重开、事务中途出错、业务回滚与跨库提交后投递 | [重启恢复](contrib/gormstore/workflow_test.go) · [原子性](contrib/gormstore/atomicity_test.go) · [提交后回调](contrib/gormstore/after_commit_test.go) |
| 提示消费、延迟唤醒和观测 | [Redis 测试](contrib/redisnotifier/notifier_test.go) · [OpenTelemetry 测试](contrib/otelmw/instrumentation_test.go) |

MySQL 和 PostgreSQL 的契约用例按专用测试库环境变量启用，详见[测试与排查](docs/integration.md#测试与排查)。
