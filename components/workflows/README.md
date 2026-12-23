# Gala Workflows

`workflows` 的核心原则是**低入侵、灵活使用**。像 `pricing.Quote(ctx, input)` 这样返回结果和错误的业务方法，可以用 `workflows.Step("quote", pricing.Quote)` 直接作为流程 Handler。流程也可以有多个步骤，在需要人工确认、外部回调或定时时挂起。Worker 恢复时从函数入口执行，已完成的步骤从日志读取结果。

## 快速上手

使用 Go 1.27 或更新版本，从 Gala 仓库根目录运行下面的示例。它在同一个进程中用内存存储发起报销审批、接收回调并读取结果。

```sh
cd components/workflows
GOWORK=off go run ./examples/quickstart
```

终端会显示两次推进后的状态和最终决定。

```text
首次推进 waiting
再次推进 completed
审批通过 true
```

流程本身只有一次等待。输入是单据 ID，输出是审批决定，`decisionToken` 由流程和回调处理器共用。

```go
var approval = workflows.NewRef[string, bool](workflows.DefinitionKey{Name: "expense.approval", Version: 1})

func decisionToken(expenseID string) workflows.Token[bool] {
	return workflows.Token[bool]("expense/" + expenseID + "/decision")
}

func approve(run *workflows.Run, expenseID string) (bool, error) {
	deadline := run.CreatedAt().Add(24 * time.Hour)
	return run.WaitFor("decision", decisionToken(expenseID), workflows.WithWaitDeadline(deadline))
}
```

1. **注册和装配。** 用 `workflows.NewClient(memory.New())` 创建提交端，再用 `client.NewWorker(approval.Bind(approve))` 注册审批流程并创建执行端。两者共享存储、编解码器和时钟。
2. **发起和挂起。** `client.StartOnce` 返回 `StartResult`，应用保存 `started.Run.ID()` 以供回调定位实例。示例保留业务唯一键，重复提交同一单据会复用已有实例，直到实例被清理。第一次 `worker.Advance` 运行到 `WaitFor`，记录等待条件并释放执行名额。
3. **投递和恢复。** 回调用 `client.Signal` 提交 RunID、Token、事件 ID 和决定。再次推进后，`started.Run.Result(ctx)` 返回 `true`。示例手动推进方便看清顺序，常驻服务用 `worker.Run(ctx)` 自动领取可执行实例。

API 和 Worker 分开创建时，将时钟、日志等共享配置放入 `[]workflows.Option`，用 `shared := workflows.WithOptions(opts...)` 组合一次。两端分别传入 `shared`，Client 可追加 `WithDefaultQueue` 指定提交队列，Worker 可追加 `WithQueues` 指定领取范围。需要在构造时执行业务检查时，用 `workflows.OptionFunc` 定义自己的选项，返回的错误会直接交给调用方。[快速上手源码](examples/quickstart/main.go) · [共享配置与审批超时示例](examples/quickstart/main_test.go) · [装配指南](docs/integration.md#共享构造选项)

## 项目全周期示例

[项目示例](examples/project/README.md)在同一个实例中完成申报、审核、立项、评审和验收。它展示了材料补正、专家投票去重、复评和整改复验。进入 `components/workflows` 后运行以下命令。

```sh
GOWORK=off go run ./examples/project
GOWORK=off go test -race -count=1 -cover ./examples/project
```

## 在自己的服务中引用

模块路径为 `github.com/apus-run/gala/components/workflows`。Gala 仓库的 `go.work` 已包含此模块。要在独立服务中试用本地源码，假设服务目录与 `gala` 并列，在服务自己的 Go 模块中执行下面两行。

```sh
go mod edit -replace=github.com/apus-run/gala/components/workflows=../gala/components/workflows
go get github.com/apus-run/gala/components/workflows@v0.0.0
```

这里的 `v0.0.0` 由本地 `replace` 解析。将 `Ref`、输入输出类型和生成 Token 的函数放在 API 与 Worker 都能导入的包里。业务处理函数及其数据库、HTTP 等依赖在 Worker 启动时注册。

## 核心与可选适配器

核心 module 只依赖标准库，包含运行时、`store` 契约、`memory` 和 `codec`。GORM、Redis 和 OpenTelemetry 分别由 `contrib/` 下的三个独立子 module 提供，按需引入，现有 import 路径保持不变。

| 子 module（相对于核心路径） | 依赖与用途 |
| --- | --- |
| `contrib/humantask` | 同库人工待办、办理记录和信号投递，含 [科研项目复评示例](contrib/humantask/README.md#科研项目复评) |
| `contrib/gormstore` | GORM 持久化、事务与迁移；数据库驱动由应用选择，模块测试覆盖 SQLite、MySQL 和 PostgreSQL |
| `contrib/redisnotifier` | Redis 唤醒提示；不影响数据库扫描恢复 |
| `contrib/otelmw` | OpenTelemetry 追踪、指标和上下文传播 |

[flowgraph](contrib/flowgraph/README.md) 提供版本化的流程图定义和运行日志投影，供前端绘制节点、连线和已观测的进度。该包随核心 module 发布。

在 Gala 仓库内，`go.work` 已包含核心与可选子 module。外部服务试用本地适配器时，除上面的核心 `replace` 外，还需给所用子 module 添加替换，例如：

```sh
go mod edit -replace=github.com/apus-run/gala/components/workflows/contrib/gormstore=../gala/components/workflows/contrib/gormstore
go get github.com/apus-run/gala/components/workflows/contrib/gormstore@v0.0.0
```

依赖 module 自身的 `replace` 不会传递到应用，所以核心和适配器的替换都应写在应用的 `go.mod` 中。

### 开发验证与发布

从仓库根目录运行 `make test-workflows`，会关闭 workspace，逐个执行核心与各子 module 的 `go vet` 和竞态测试。仅在核心目录执行 `go test ./...` 不包含独立子 module。

真实服务测试使用 `WORKFLOWS_V2_MYSQL_DSN`、`WORKFLOWS_V2_POSTGRES_DSN` 和 `WORKFLOWS_V2_REDIS_ADDR`。请指向专用测试环境。GORM 用例使用独立表前缀，Redis 通知器用例使用随机键前缀并在结束后清理。未提供对应地址时，SQL 测试仍覆盖 SQLite，Redis 使用 miniredis。

发布有新核心依赖的适配器时，先发布对应的 `components/workflows` 版本，再更新适配器的 `require`。发布适配器前，关闭 workspace 检查依赖解析、测试和示例运行。此顺序也适用于依赖新 `flowgraph` 包的 [humantask](contrib/humantask/README.md)。

## 按任务查阅

| 我想做什么 | 从这里开始 |
| --- | --- |
| 把已有 Go 服务接入流程、避免重复启动、重试外部调用 | [定义与启动](docs/authoring.md#定义与启动) · [步骤与重试](docs/authoring.md#步骤重试与重放) |
| 并行检查、跨阶段复用、收齐多方回执 | [组合流程片段](docs/authoring.md#组合流程片段) · [等待和回调](docs/authoring.md#等待和回调) |
| 把 API 和 Worker 分开部署，接入 SQL、Redis 或追踪 | [装配与运行](docs/integration.md) |
| 让业务写入和工作流命令一起提交 | [事务与提交后投递](docs/integration.md#事务与提交后投递) |
| 查询进度、取消或重试实例、排查卡住的流程 | [查询与人工操作](docs/integration.md#查询与人工操作) · [测试与排查](docs/integration.md#测试与排查) |
| 发布新版定义、迁移已有工作流 | [版本与结转](docs/authoring.md#版本与结转) · [从旧版切换](docs/integration.md#从旧版切换) |
| 接入固定席位审批、验证升级和清理 | [v0.21.5 独立接入验收与上线清单](docs/approval-v0.21.5-acceptance.md) |

租约、重放和原子提交的设计见[架构设计](DESIGN.md)和[存储契约](store/store.go)。

延伸阅读 · [Laravel Go Workflows](https://laravel.com/go/docs/workflows)
