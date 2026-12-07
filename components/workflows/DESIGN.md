# Gala Workflows 用类型化定义启动实例，并由存储决定何时推进

2026-12-04 · 单模块设计

## 摘要

`components/workflows` 以类型化原型为运行时主体，吸收了旧实现的提交后回调、退避选项、动态 Token 预声明和结转能力。应用使用带版本的 `Ref[In, Out]` 注册和启动工作流，处理函数通过 `Run` 的泛型方法执行持久化步骤。Worker 从存储领取到期实例，Redis 缩短唤醒延迟。存储接口按应用命令、查询、执行和调度拆分，租约校验与写入在同一个事务中完成。

## 核心设计原则

- **低入侵。** 把对 `workflows` 的依赖集中在发起流程、投递事件和编写 Handler 的代码里。业务实体和服务可以保留自己的 Go 类型和方法签名。Handler 在步骤里调用已有服务，把步骤的 `context.Context` 和业务参数传进去，同一个服务仍可独立调用和测试。
- **灵活使用。** 应用决定哪些环节需要持久化，以及何时等待、分支或并行。一个 Handler 可以只调用一个步骤，也可以用普通 Go 函数组合多个阶段。最小装配使用内存存储和同进程 Worker。需要重启恢复或分开部署时，Client 和 Worker 共享持久化存储，Redis 唤醒和追踪分别按需接入。

## 背景与参考

旧版的 `RegisterWithOutput` 能检查处理函数签名，启动请求仍接收名称字符串和独立推断的输入类型，传错类型时会在 Worker 解码阶段失败。`Find` 同时读取实例和完整步骤记录，进度轮询的读量会随运行历史增长。旧版 `Store` 也将公开查询、租约、信号和清理放在同一个接口。

参考源码是本机 `go-framework-0.x/workflow`，所属模块为 `go.laravel.com`。以下做法直接影响 Gala 的设计。

| 参考实现 | 对 Gala 的启发 |
| --- | --- |
| `workflow.go:137,224` 在构造时收集定义，通过 Go 类型和持久名称找到处理函数 | 启动时校验注册表。把输入、输出和持久版本放在同一个类型化引用里 |
| `run.go:223,667,794,850` 在 `Run` 上提供泛型步骤、等待和 Inbox，并检查重复步骤名 | 使用泛型方法和显式操作名。单次等待与顺序收件箱各有独立契约 |
| `advance.go:60,310,327` 一条队列消息推进一个实例一次，恢复扫描补发到期任务 | 将单轮推进和常驻调度分开。任务通知只需携带实例定位信息 |
| `start.go:199,224,366` 区分新建、复用、提交后执行，信号根据投递结果决定是否唤醒 | 用结构化结果表达写入是否发生，在事务提交后发出唤醒提示 |
| `store.go:27` 直接写明租约和信号的原子约束，`run.go:907` 单独记录存储故障 | 将这些约束写入接口并逐个验收。Gala 现有的纪元栅栏、事务释放和重试占键提供实现基础 |

Gala 的 Go 版本与参考模块同为 `1.27`。本机 Go 1.27.3 已验证具体类型上的泛型方法和调用处的类型推断。

Laravel Go 的官方文档用同一个 Handler 表达普通控制流、可重放的步骤和多次事件读取。每次推进都从函数入口执行，因此操作需要稳定的身份。其 Inbox 示例为每次读取设置相对超时。Gala 把这两个约束分别用于可复用片段的命名和跨多次读取的固定截止时间。[Handler 重放规则](https://laravel.com/go/docs/workflows#rules-for-handle) · [Inbox 的读取与超时](https://laravel.com/go/docs/workflows#inboxes)

Laravel 提供提前登记 Token、签名回调地址和可手动推进时间的测试工具。Gala 在传输边界使用 `Client.Signal`，让 HTTP、队列或应用命令共享一种投递协议。回调地址、签名和权限由接入方处理。流程定义的测试可用内存存储、可控逻辑时钟和 `Worker.Advance` 驱动真实重放。[回调与提前投递](https://laravel.com/go/docs/workflows#early-resumes) · [回调地址](https://laravel.com/go/docs/workflows#resume-urls) · [工作流测试](https://laravel.com/go/docs/workflows#running-a-workflow-in-a-test)

## 设计

### 流程组合与扩展边界

`workflows` 为不同业务提供同一套可恢复的执行机制。OA 审批、科技项目、调解和仲裁都是检验这套机制的用例。`Waiting` 可以表示等待人员决定、外部系统回执或定时唤醒。流程所处的业务阶段、谁能办理、什么结果允许进入下一步，都由应用定义。GORM 的五张通用表保存实例、操作日志、属性、令牌和信号，应用通过 `RunID` 关联业务记录。

| 要扩展的内容 | 扩展方式 |
| --- | --- |
| 新流程、路由或轮次 | 注册带版本的 `Ref` 和 Handler，用 Go 的条件和循环组合 `Step`、`WaitFor`、`SleepUntil` 和 `Parallel`。如果路由来自配置，把本轮使用的规则快照放在输入或 `Step` 结果中，使恢复后的实例按同一规则继续。 |
| 多个定义共用的行为 | 把这段流程写成接收 `*workflows.Run` 的普通 Go 函数。调用方传入 `run.Scope(轮次或条目 ID)` 和策略，函数内部可始终用同一组局部操作名。 |
| 存储、唤醒和观测 | 通过 `store.ClientStore`、`store.WorkerStore` 接入持久层，通过 `Notifier` 接入唤醒通道。载荷编码使用 `Codec`，运行和步骤观测使用中间件。 |

例如，用一个 `Inbox` 顺序收集多方回执。调用方给出本轮的来源名单和所需数量。函数用读取序号构造每次 `Next` 的操作 ID，只对名单内的不同来源计数，达到数量后返回。同一个函数既能等任意一方确认，也能等全部到齐。Worker 重新创建时，已记录的回执会按序重放，函数可以据此重建计数。

评估扩展时先看变化发生在哪里。会签人数、立项条件和案件阶段由业务函数表达，存储或通知渠道通过适配器接入。需要新的恢复行为时，再评估现有操作能否正确组合。如果新操作要求多项引擎状态一起提交，就在存储契约中明确原子边界，并用 `storetest` 验证各后端。

### 同一个引用声明持久版本和输入输出类型

应用启动端和 Worker 可以共享轻量定义包。`Ref` 持有版本和 Go 类型，处理函数在 Worker 装配时另行注册。同进程可以用 `client.NewWorker(ref.Bind(handler))` 一次绑定处理函数并继承 Client 配置。多个定义通过注册函数一起装配。独立执行进程使用 `NewWorker(store, registry)`。两条路径在构造时校验配置并固定注册表快照，部署期间可同时注册两个版本。

通用选项 `Option` 同时满足 `ClientOption` 和 `WorkerOption`。业务包可用 `OptionFunc` 把接收 `*Options` 的函数适配为通用选项。共享配置字段私有，`DefaultOptions` 每次创建独立的默认配置，`NewOptions` 在此基础上调用 `Apply`。`Apply` 跳过空选项，按序执行，遇到第一个错误立即返回。嵌套的 `WithOptions` 和三个构造入口都传播该错误。`WithOptions(opts...)` 在组合时复制切片，在每次构造时按组所在的位置执行。

`NewClient` 和 `NewWorker` 分别校验最终配置并保存快照。`client.NewWorker` 继承 Client 的共享配置，再应用本次传入的选项。注册解码器时复制映射，构造回调即使保留了 `*Options`，之后调用 `Apply` 也只会修改手中的配置。应用提供的 Codec、时钟函数和日志器可以由多个实例共用。`WithDefaultQueue` 决定 Client 的默认投递队列，`WithQueues` 决定 Worker 的领取范围，编译器检查专属选项的适用范围。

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

`DefinitionKey` 由稳定业务名称和正整数版本组成。重复注册同一个名称和版本会返回错误。无输出的定义使用 `struct{}`。`Attach` 根据已知 ID 构造句柄，`Result` 读取和核对实例版本，按类型解码完成结果，并分别报告运行中、终态失败和已脱敏等状态。结转后，原句柄返回含下一实例 ID 的 `ContinuedError`，调用方可以用目标版本的引用附加到新实例。

`StartOnce` 的键域是逻辑工作流名称加业务键，跨定义版本共享。命中同一版本返回现有句柄，命中其他版本返回携带现有实例 ID 和定义版本的冲突。`KeepAfterFinish` 选择保留到清理，默认在终态释放。人工重试在状态切换前原子恢复原键，冲突时保留原失败状态。

### 持久化操作通过 Run 方法表达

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
func WithRetry(attempts int, baseDelay time.Duration) StepOption
func WithStepTimeout(timeout time.Duration) StepOption
func WithWaitTimeout(timeout time.Duration) WaitOption
func WithWaitDeadline(deadline time.Time) WaitOption
```

步骤身份由实例、作用域与分支构成的路径、操作种类和显式 ID 决定。`Scope(name)` 向路径追加一个独立编码的分段。重复进入同名作用域得到同一条路径，空名沿用当前路径。作用域共享当前分支的上下文、租约和挂起状态，属性属于整个实例。`Parallel` 创建独立的并发分支。多个作用域先后读取同一 Token 时共享一条 FIFO 消息流。

并行分支使用业务名称，重排参数顺序仍能定位同一条记录。每个作用域内重复使用同类操作 ID 会返回重放错误。将已上线的步骤移入命名作用域会改变日志键与步骤的外部幂等键，应随新定义版本发布，活跃的旧实例继续运行原处理函数。

`Step` 的首次成功和重放都返回经同一 Codec 解码的结果。步骤超时取消该次调用的上下文。当前尝试返回后，Worker 才会调度下一次尝试。每个尝试上下文带有实例 ID、步骤 ID 和尝试编号，稳定的外部幂等键由实例 ID 与步骤身份组成。外部调用成功到日志持久化之间仍可能中断，这种中断会导致步骤再次执行。

`WaitFor` 每次读取一条消息，`Inbox.Next` 组织多条消息的读取。同一个实例内，每个 Token 的消息按 FIFO 消费，先后执行的作用域可以接续读取。超时记录为 `ErrWaitTimeout` 并保留原消费位置，下一次读取可以收到迟到的消息。同一并行组内，一个 Token 只能由一个分支读取，此约束也适用于嵌套分支。

`WithWaitTimeout(d)` 从本次读取首次登记时起算。`WithWaitDeadline(at)` 可让同一阶段的多次读取共用截止时刻，两项同时指定时取较早者。首次登记后按已保存的截止时刻裁决。已入队、接收时间恰好等于截止时刻的消息仍可匹配，即使 Worker 稍后才恢复。`run.CreatedAt()` 提供本代实例的 UTC 创建时间，使用 `WithDelay` 的实例也可以从提交时起算。需要从阶段开始计时时，可以用 `run.Now("opened")` 记录进入该阶段的时间。

GORM 将作用域编码在 `workflow_entries.path` 中，实例时间来自 `workflow_runs.created_at`。等待沿用 `workflow_entries.wake_at` 和 `workflow_tokens.deadline`，由原有的 `Wait` 事务一次写入，第三方 Store 可以直接复用相同契约。

`Parallel` 等待本轮启动的全部分支收敛。已挂起的分支关闭后续持久操作，其他已启动分支仍可以完成并保存自己的结果。Handler 通过返回挂起结果结束本轮。真实业务失败优先于普通挂起。租约丢失会取消执行上下文并停止写回。日志存储故障使本轮可重新推进，步骤业务错误仍由步骤退避策略处理。

`SetAttribute` 按键写入。SQL 实现可以在租约事务内对 `(run_id, name)` 执行 upsert，内存实现按相同契约更新单个键。`Attributes` 返回一次快照。并行分支能够更新不同键，同键的业务合并规则应由工作流显式决定。

`ContinueAsNew` 开始同一逻辑工作流的新一代实例，引用可以指向该工作流的另一个已注册版本。队列和属性默认继承，唯一键随执行链原子交接。`Start`、`StartOnce` 和 `ContinueAsNew` 共用 `StartOption`，结转时传入的选项作用于新一代。新 Inbox 从第一条消息开始，跨代需要的业务状态随新输入传递。

### 信号绑定实例，查询按需读取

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

调用 `Start` 时通过 `WithClaim` 提前登记 Token，信号抵达首次等待前即可入队。安装回调时保存 RunID，重发时复用上游事件的 `MessageID`。投递事务核对活跃实例和 Token 的当前归属，随后用 `(RunID, Token, MessageID)` 去重并分配 FIFO 序号。`SignalResult` 区分已写入、重复投递和归属失效，并给出是否可以立即唤醒。已结束的实例拒绝新增消息。业务端仍在 API 或 Webhook 边界负责鉴权和输入验证。

如果回调涉及的任务要在运行中才确定，可在启动时按唯一业务键登记一个入口 Token，让消息携带任务 ID，由一个 Inbox 读取和分发。直接投递到尚无归属的专用 Token 会返回 `SignalNoOwner`。

`Find` 只返回实例摘要和属性。`Journal` 通过游标读取步骤记录。`WaitingFor` 提供管理员或业务端定位等待者的入口，真正投递时仍以信号事务中的归属检查为准。

以下审批示例把定义、处理函数、启动和回调串起来。`load` 由 Worker 所在应用注入，回调由 API 所在应用调用。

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

### Worker 统一约束单轮推进和调度预算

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

Redis 消费端和定期扫描走同一条 `Advance` 路径，共用同一个 Worker 并发上限。拿到本地执行名额后才领取实例。`Due` 在数据库里先筛队列、已注册定义版本和到期条件，再取有界批次。`Claim` 复核相同条件，拒绝提前到达的消息和已被其他 Worker 持有的请求。`AdvanceResult` 区分已推进、未到期、其他 Worker 持有、已结束、路由不匹配和执行中失去租约。业务进入 `Failed` 体现在结果状态里，基础设施错误通过 `error` 返回。

到期时间和退避使用应用逻辑时钟，租约过期使用 Store 的系统时钟。Claim 返回实例 ID、令牌、纪元和到期时间。Renew 检查租约仍然有效并返回新的截止时间。持久化侧按当前租约做最后一次栅栏校验。Worker 收到失租通知后取消步骤上下文，停掉本轮续租再释放执行名额。

持久化提交后再发唤醒。通知失败计入日志和指标，Client 仍返回已提交的结果。Redis 消息丢失时，扫描仍能发现到期等待、已有信号和过期租约。同库事务使用绑定到业务事务的 GORM Store 写入实例或信号，外层提交后再确认结果并唤醒 Worker。异库业务要求可靠投递时，由业务库的 outbox 转发 `StartOnce` 或 `Signal`。

```mermaid
flowchart LR
    API["业务服务或 Webhook"] --> Client["Client"]
    Client --> Commands["命令与查询接口"]
    Commands --> DB[("工作流存储")]
    Client -. "提交后唤醒" .-> Redis["Redis Notifier"]
    Redis -. "RunID" .-> Worker["Worker.Advance"]
    DB --> Due["按版本和队列扫描"]
    Due --> Worker
    Worker --> Replay["Registry 与 Run 重放"]
    Replay --> Writes["租约、步骤及等待接口"]
    Writes --> DB
```

### 存储接口按使用方拆分，原子操作保持完整

以下签名位于 `workflows/store`。模型也由该包定义，根包提供 `RunID`、`DefinitionKey` 和 `Status` 等公共别名。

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
```

| 操作 | 单次调用的提交边界 |
| --- | --- |
| `Create` | 主记录、唯一键、属性和预声明 Token 一起提交。Client 持有写入结果后才能发通知 |
| `Claim / Renew / Record` | 领取复核可执行条件并递增纪元。续期和步骤写入检查令牌、纪元和过期时间。领取结果包含同一租约下的实例与日志快照 |
| `Wait` | 同时处理 Token 所有权、首次截止时间、目标序号、等待行和日志。已到达或超时时直接写入最终等待结果并清除等待指针。未到达时保存等待状态并返回 |
| `Signal` | 所有权检查、消息去重、FIFO 编号和就绪标记一起提交。提交失败时调用方可以用原消息 ID 重试 |
| `Finish` | 推进结果、释放租约和更新可调度状态一起提交。结转在同一事务中结束旧实例、创建新实例并转移已声明 Token。新实例的日志和 Inbox 从头开始 |
| `Retry / Prune` | Retry 在同一事务恢复唯一键并删除失败步骤，保留完成步骤和历史信号。Prune 在有界批次内锁定并复核终态，再删除主记录和关联数据 |

`WorkerFilter` 的空队列集合匹配所有队列，空定义集合匹配零个实例。`DueRequest.Limit` 必须为正数。`WaitRequest` 带日志键、Token、目标序号和首次截止时间。`WaitResult` 显式区分已到达、未到达与超时。`Outcome` 区分挂起、完成、失败和结转，存储只接受对应分支所需的数据。挂起时同步检查有没有在此轮到达的信号，`FinishResult` 返回最新的唤醒信息。

| 触发 | 实例状态迁移 |
| --- | --- |
| 启动，或人工重试通过校验 | 进入 `Pending` |
| 领取到期实例，或接管过期租约 | `Pending` 或 `Waiting` 进入 `Running`。过期的 `Running` 换发租约 |
| 休眠、信号等待、步骤退避或可恢复存储故障 | `Running` 进入 `Waiting`，保存唤醒条件 |
| 完成、永久失败或取消 | 进入对应终态并释放租约。结转同时让下一实例进入 `Pending` |

Store 保存不透明载荷和编解码器标识。Codec 方法携带执行上下文，便于对象存储 I/O 响应取消。编码在数据库短事务外完成，事务提交载荷或已上传对象的引用。Codec 更新时须保留对应标识的历史解码能力。归档和脱敏策略随实例持久化。

### 包依赖从运行时和适配器指向存储协议

```text
components/workflows/
  go.mod          核心 module，仅依赖标准库
  definition.go   类型化引用、注册表
  client.go       启动、信号、运行句柄和只读查询
  run.go          工作流处理函数的持久化方法
  worker.go       领取、续租、重放及有界调度
  store/          存储模型、命令与执行接口
  internal/
    replay/       操作身份、日志索引和推进状态归并
  memory/         内存存储
  codec/          核心子包：压缩与载荷卸载
  contrib/
    gormstore/    独立 module：数据库事务、迁移和提交后通知
    redisnotifier/ 独立 module：Redis 唤醒提示
    otelmw/       独立 module：OpenTelemetry
  storetest/      存储契约与故障注入
```

`store` 和 `internal/replay` 独立于根包的 Client 和 Worker，GORM 适配器实现 Store 契约。Redis、OpenTelemetry 和 `codec` 通过现有的通知、中间件、上下文传播及编解码扩展点接入。工作流失败通知从已提交的终态发出。需要可重放的业务补偿时，将补偿记录为持久化步骤。

三个适配器子 module 只向核心依赖，核心的生产代码与测试均不依赖它们。`codec` 只使用标准库和核心接口，保留在核心 module。`gormstore` 继续共享 `internal/identifier`，其包路径位于 `workflows` 下，仍满足 Go 的 internal 导入规则；共享函数的变更需同时验证 GORM 适配器。各 module 的测试入口与发布顺序见 [README](README.md#开发验证与发布)。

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

共享存储契约包括租约栅栏、FIFO、信号去重、失败重试、结转和有界清理。GORM 用例覆盖 SQLite 事务故障注入，并提供 MySQL 和 PostgreSQL 接入。Worker 用例覆盖进程重启后的恢复、续租阻塞、丢失通知的恢复扫描与按版本领取。跨库回调用例验证提交后执行和回滚时丢弃回调。
