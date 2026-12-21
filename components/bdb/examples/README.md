# bdb 业务示例

两个示例都使用纯 Go SQLite 驱动，每次演示创建独立的临时数据库。`cmd/server` 装配一个 `bdb.Provider`，服务通过 `bdb.TxValue` 划定事务范围，DAO 使用同一个事务上下文调用 `DB` 和 `SQL`。Bun 负责关联写入和查询，sqlc 负责条件更新和聚合。

## 统一目录结构

```text
<module>/
├── cmd/
│   ├── server/
│   │   ├── main.go         # 服务装配与运行入口
│   │   ├── main_test.go    # HTTP 端到端测试
│   │   └── transaction_test.go # 回滚、重试与提交回调
│   └── gen/
│       └── main.go         # 代码生成（sqlc）与迁移自检入口
├── internal/
│   ├── domain/             # 纯领域实体、值对象、业务错误（零 ORM / bdb 依赖）
│   ├── svc/                # 用例编排与事务边界（bdb.TxValue / AfterCommit）
│   └── repo/               # 仓储实现：domain <-> model 转换、错误归一化（bdb.IsDuplicateKey 等）
│       └── dao/
│           ├── <module>_dao.go # 原子持久化操作（Bun 动态查询/关联加载 + sqlc 高频/聚合 SQL）
│           ├── model/          # Bun 表结构模型（含 bun.BaseModel 与 rel 关系）
│           └── sqlcgen/        # sqlc (sql_package: "database/sql") 生成的强类型 Queries
├── migrations/
│   ├── embed.go            # 导出 migrations.FS 供 cmd/server 与 cmd/gen 复用
│   ├── *.up.sql            # 创建表与索引
│   └── *.down.sql          # 按依赖顺序删除示例表
├── queries/                # sqlc 原生 SQL 源文件
└── sqlc.yaml               # sqlc 配置（out: internal/repo/dao/sqlcgen）
```

DAO 直接接收 `bdb.Provider`，通过 `DB(ctx)` 使用 Bun，私有方法 `queries(ctx)` 通过 `sqlcgen.New(provider.SQL(ctx))` 创建查询对象。示例自带查询代码，运行演示和测试只需 Go。

```go
orderDAO := dao.NewOrderDAO(provider)
orderRepo := repo.NewOrderRepo(orderDAO)
orderSvc := svc.NewOrderService(provider, orderRepo)
```

事务内获取和执行查询时都传入本层回调的上下文。服务使用 `TX` 和 `TxValue` 管理保存点，提交后通知通过 `AfterCommit` 注册。[账本测试](ledger/cmd/server/transaction_test.go) 在请求入口启用 `TrackWrites`，提交后用回调上下文重新获取 Bun 和 sqlc 句柄，核对凭证和收款账户余额。写入前缓存的从库句柄会继续读取原来的从库。

两个列表查询各自创建空切片并配置 `Relation`，再通过 `page.Paginate` 加载关联。需要同时按主键过滤时，可在 [订单 DAO](order/internal/repo/dao/order_dao.go) 的查询上追加 `Where("o.id IN (?)", bun.List(ids))`。单独使用 `WherePK()` 时，传入的非空切片用作主键输入。仓储通过 `result.Map(toOrder)` 或 `result.Map(toEntry)` 转换结果。

| 请求 | 校验与返回值 |
| --- | --- |
| `POST /orders` | 明细为空或数量小于等于零返回 400，库存不足返回 422 |
| `POST /transfers` | 缺少幂等键、键为空或仅含空白字符时返回 400，重复使用有效键返回 409 |
| `GET /orders`、`GET /entries` | 列表包含订单明细或借贷分录，分页偏移量溢出返回 400 |

## 运行方式

以下命令从仓库根目录执行。服务默认用 `httptest` 发送请求并退出，追加 `-demo=false` 可启动 HTTP 服务。订单服务默认监听 `:8081`，账本服务默认监听 `:8082`。

```sh
# 运行业务服务示例
go run ./components/bdb/examples/order/cmd/server
go run ./components/bdb/examples/ledger/cmd/server

# 运行迁移自检 / 代码生成入口（默认 -action=migrate-check）
go run ./components/bdb/examples/order/cmd/gen
go run ./components/bdb/examples/ledger/cmd/gen

# 运行全部端到端集成测试
go test -race -count=1 -v ./components/bdb/examples/...
```

## 示例清单

### 1. 电商下单与库存扣减（`order`）

- **Bun**：订单主表 + 明细表写入、`Relation("Items")` 关联加载、白名单防注入分页（`page.Paginate`）。
- **sqlc**：高并发原子扣库存（`stock >= qty`）、用户积分与会员等级重算（`RETURNING`）。
- **bdb 事务特性**：`TxValue` 混合事务回滚、`IsDuplicateKey` 防重复下单、`AfterCommit` 投递事件。

### 2. 资金账本与复式记账对账（`ledger`）

- **Bun**：复式记账凭证（`journal_entries` + `journal_lines` 借贷分录）关联写入与按 `idempotency_key` 加载、流水白名单分页。
- **sqlc**：条件锁防透支扣款（`DebitAccount`）、入账（`CreditAccount`）、多表 `LEFT JOIN + GROUP BY + CASE WHEN` 聚合对账报表（`GetAccountSummary`）。
- **bdb 事务特性**：`TxValue` 保证借贷双边原子一致、`WithReplica` 读路由、`IsDuplicateKey` 幂等防重、`AfterCommit` 触发账单通知。

## 事务集成测试

[迁移往返测试](migrations_test.go) 分别在独立内存库执行 `Up → Down → Up`，验证两个示例的建表与回滚脚本可以配对使用。

并发用例使用同一启动信号放行 32 个请求。订单测试验证 5 件库存恰好产生 5 笔订单和 5 次回调。账本测试将 16 个幂等键各提交两次，以只能支付 10 笔的余额验证重复请求、透支保护、借贷发生额和回调次数。

| 场景 | 触发回滚 | 重试与提交验证 |
| --- | --- | --- |
| [订单](order/cmd/server/transaction_test.go) | 扣完 5 件库存后，积分账户不存在 | 换成有效用户，复用订单和明细 ID，获取全部 5 件库存，积分升至 3300 |
| [账本](ledger/cmd/server/transaction_test.go) | 扣除 10000 分后，收款账户不存在 | 改正收款账户，复用幂等键，付款方余额为 0，收款方余额为 12500 分 |

两个测试都会检查失败后查不到主记录，回调次数为零。重试由外层 `TX` 包裹，保存点释放后回调仍为零。外层提交后回调恰好执行一次，并能读到订单明细或借贷分录。

[SQLite 事务上下文测试](../driver/sqlite/scope_test.go) 另行覆盖保存点释放、回滚、panic 和外层事务结束后复用旧上下文的情况。

[故障回归测试](../driver/sqlite/failure_test.go) 覆盖 SQLite 自动回滚、保存点清理失败、取消后注册回调和迁移文件缺失。[路由测试](../driver/sqlite/routing_test.go) 验证单条语句部分成功时的读主策略，以及写入前后获取句柄的区别。提交回调失败时应单独处理通知错误，避免重复下单或转账。
