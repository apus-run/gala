# bdb

`bdb.Provider` 让 Bun 和 sqlc 在同一个事务里工作。业务代码用 `DB(ctx)` 构造 Bun 查询，用 `SQL(ctx)` 取得 sqlc 执行器，用 `TX` 指定事务范围。应用退出时调用 `Close` 关闭全部连接池。

```go
type Provider interface {
    DB(ctx context.Context, opts ...Option) bun.IDB
    SQL(ctx context.Context, opts ...Option) DBTX
    TX(ctx context.Context, fn func(context.Context) error, opts ...TxOption) error
    Close() error
}
```

## 安装与建连

主模块只直接依赖 Bun。根据数据库选择 `driver/sqlite`、`driver/mysql` 或 `driver/postgres` 子模块。以 SQLite 为例，在应用模块中执行

```sh
go get github.com/apus-run/gala/components/bdb/driver/sqlite
```

```go
p, err := bdb.NewDB(ctx, sqlite.New(), "file:app.db",
    bdb.WithReplicas("file:app.db?mode=ro"),
    bdb.WithPool(25, 5, 30*time.Minute, 5*time.Minute),
    bdb.WithHooks(bdb.NewLogHook(slog.Default(), bdb.LogHookOptions{
        SlowThreshold: 150 * time.Millisecond,
    })),
)
if err != nil {
    return err
}
defer p.Close()
```

`NewDB` 逐个打开并检查主库和从库，任一节点失败时关闭已打开的池。`bdb.Ping(ctx, p)` 可用于健康检查。`root, ok := bdb.Unwrap(p)` 返回主库 `*bun.DB`，通过 `root.DB.Stats()` 可查看底层连接池。该句柄绕过事务与读路由，适合初始化和诊断。

| 选项类型 | 接收方 | 常用选项 |
| --- | --- | --- |
| `OpenOption` | `NewDB` | `WithReplicas`、`WithPool`、`WithHooks` |
| `Option` | `DB`、`SQL` | `WithMaster`、`WithReplica` |
| `TxOption` | `TX`、`TxValue` | `WithReadOnly`、`WithIsolation`、`WithTxOptions` |

## 事务与提交回调

以下片段使用 [order 示例](examples/order/internal/repo/dao/order_dao.go) 的表模型与 sqlc 查询。将 `sql_package` 设为 `"database/sql"` 后，`sqlcgen.New` 可以直接接收 `p.SQL(txCtx)`。

```go
orderID, err := bdb.TxValue(ctx, p, func(txCtx context.Context) (uuid.UUID, error) {
    if _, err := p.DB(txCtx).NewInsert().Model(order).Exec(txCtx); err != nil {
        return uuid.Nil, err
    }
    q := sqlcgen.New(p.SQL(txCtx))
    affected, err := q.DeductSKUStock(txCtx, sqlcgen.DeductSKUStockParams{
        SkuID: skuID,
        Qty:   quantity,
    })
    if err != nil {
        return uuid.Nil, err
    }
    if affected == 0 {
        return uuid.Nil, domain.ErrInsufficientStock
    }
    id := order.ID
    return id, bdb.AfterCommit(txCtx, func(outCtx context.Context) error {
        return publishOrderCreated(outCtx, id)
    })
})
```

- 只需要返回错误时用 `p.TX(ctx, fn)`。在回调中获取和执行查询都要传入该层的 `txCtx`。两种执行器共享同一个 `*sql.Tx`，事务内的选库参数由当前事务覆盖。
- 同一 Provider 的嵌套 `TX` 使用保存点。内层成功后将回调和写入标记合并到父层，回滚时丢弃。各 goroutine 应在回调返回前结束，同一事务上的保存点操作应串行执行。
- 保存点清理失败时，bdb 在返回外层回调前立即回滚根事务，使已取得的 SQL 执行器和 Bun 事务都失效。即使调用方捕获内层错误并返回 `nil`，外层 `TX` 仍返回失败。此时应结束本次操作，避免在已恢复自动提交的连接上继续写入。
- SQLite 的 `ON CONFLICT ROLLBACK` 可能在一次语句冲突时终止整个事务。bdb 在物理连接上监听回滚，此次语句保留原始错误。继续使用该事务执行 SQL、Bun 查询、预编译语句或开启嵌套事务时会收到事务已结束的错误。即使回调吞掉冲突，`TX` 也会失败，丢弃待执行回调和读主标记。普通语句级 `ABORT` 和 `ROLLBACK TO` 允许外层事务继续。
- 需要提交回调或写后读追踪时，各层统一使用 `Provider.TX` 或 `bdb.TxValue`。Bun 原生的 `BeginTx`、`RunInTx` 和手写保存点由调用方管理。原生保存点回滚时，使用外层上下文注册的回调和写入标记仍属于外层事务。
- **上下文只在所属回调内有效。** 保存点释放或回滚、外层事务提交或回滚后，使用该上下文重新获取的执行器会在执行或 `Scan` 时返回 `bdb.ErrTransactionEnded`。跨事务调用时重新获取执行器。`bdb.Outside(ctx)` 显式移除所有事务，保留值、取消信号和截止时间。
- `AfterCommit` 在最外层成功提交后，按注册顺序同步执行回调，包括父子层交错注册的回调。每个回调收到去掉事务的注册上下文。根事务已经回滚或创建它的上下文已取消时，新注册返回 `bdb.ErrTransactionEnded`。事务外注册时立即执行。
- `TxValue` 在任何错误下返回结果类型的零值。遇到 `bdb.ErrAfterCommit` 时，`bdb.IsRetryable(err)` 返回 `false`，避免因通知失败重放已提交的写入。用 `errors.As` 提取 `*bdb.AfterCommitError`，核对 `Prov` 后单独处理通知失败。不同 Provider 独立提交，内层已提交时外层仍可能回滚。

`IsDuplicateKey`、`IsForeignKey` 和 `IsRetryable` 会检查包装错误与 `errors.Join` 的各个分支。只要包含 `ErrAfterCommit`，整笔事务就会被判定为不可重试。

### 只读与隔离级别

`p.TX(ctx, fn, bdb.WithReadOnly())` 优先选择从库，向驱动传递 `sql.TxOptions.ReadOnly`。只读作用域内开启读写事务会返回 `bdb.ErrReadOnlyTx`。保存点继承外层事务的数据库访问模式和隔离级别。

MySQL 和 PostgreSQL 由服务端执行只读限制。SQLite 的可写连接仍允许直接执行写入。需要强制只读时，用 `file:app.db?mode=ro` 打开连接。若读操作可能因写后读追踪或从库缺失而回到可写主库，可将只读 DSN 作为独立 Provider 的主连接。

`WithIsolation` 只修改隔离级别，可与 `WithReadOnly` 任意排序。驱动和数据库决定可用的隔离级别。`WithTxOptions` 会覆盖此前设置的全部事务选项，需要叠加单项设置时将它放在最前面。

```go
err := p.TX(ctx, readReport, bdb.WithReadOnly(), bdb.WithIsolation(sql.LevelSerializable))
```

## 读路由与写后读

默认访问主库。`WithReplica()` 在可用从库间轮询，未配置从库时回到主库。每次事务外的 `DB` 或 `SQL` 调用独立选库。

**路由在获取句柄时确定。** DAO 可以长期持有 `Provider`。每次操作都用当前上下文获取 Bun 会话或创建 sqlc 的 `Queries`。写入之前拿到的从库句柄仍指向原来的从库，提交回调中也应重新获取句柄。

```go
ctx = bdb.TrackWrites(ctx)
if err := saveOrder(ctx); err != nil {
    return err
}
return p.DB(ctx, bdb.WithReplica()).NewSelect().Model(order).WherePK().Scan(ctx)
```

在请求入口调用 `TrackWrites`，并将返回的上下文传给读写操作。成功写入后，同一请求对该 Provider 的从库读和只读事务优先走主库。事务内的标记在外层提交后、回调执行前生效。其他 Provider 独立跟踪。`ReadFromWriter(ctx)` 可显式要求共享此追踪器的所有 Provider 读主库。

驱动层按 SQL 文本识别读操作。去掉语句末尾的分号后，如果文本仍含分号，bdb 会按可能部分成功的批量操作处理。即使执行报错，后续读取也会优先访问主库。字符串和注释里的分号也可能触发该策略。需要整批原子执行时，用 `TX` 包裹并返回执行错误，回滚会丢弃写入标记。带 `RETURNING` 的语句可能在 `Scan` 前就被标记。

SQLite 的 `FAIL` 冲突策略可以在单条语句报错时保留前面已修改的行。该策略可能由表约束指定，因此开启 `TrackWrites` 后，SQLite 写语句返回约束错误时会保守地标记读主，即使实际影响行数为零。事务内的标记仍需等到提交才生效。

## 分页与迁移

从 `github.com/apus-run/gala/components/bdb/page` 引入分页工具。白名单将外部排序键映射到可信列名，`Default` 由应用提供固定 SQL。默认每页 20 条，最多 100 条。

```go
var orders []model.Order
q := p.DB(ctx).NewSelect().Model(&orders).Relation("Items")
result, err := page.Paginate[model.Order](ctx, q,
    page.Request{Page: 1, PageSize: 20, SortBy: req.SortBy, SortDir: req.SortDir},
    page.SortWhitelist{
        Allowed: map[string]string{"created_at": "created_at", "order_no": "order_no"},
        Default: "created_at DESC, id DESC",
    },
)
```

`Paginate` 在查询副本上设置排序和分页，结果从 `result.Items` 读取。普通查询直接传 `NewSelect()`。已绑定的模型须为 `*[]T`，并按用途选择以下写法。

- `WherePK()` 使用非空切片提供主键。分页将筛选输入与扫描结果分开，列表和总数使用相同的主键集合。
- 加载一对多或多对多关联时，Bun 要求直接扫描到绑定模型。请绑定空切片，按主键筛选时使用 `Where("o.id IN (?)", bun.List(ids))`。查询副本共享绑定的切片，分页结束后恢复原值。请串行复用同一查询，并发调用应各自创建查询和目标切片。

`NormalizeWithMax` 会同时限制默认值和显式指定的页大小。为兼容三返回值接口，`Normalize` 和 `NormalizeWithMax` 将溢出的偏移量限制在 `math.MaxInt`。`Paginate` 在执行 SQL 前返回 `page.ErrOffsetOverflow`。仓储可用 `result.Map(toOrder)` 按顺序转换记录，保留分页信息，空页的 `items` 仍为 JSON 数组。

从 `github.com/apus-run/gala/components/bdb/migrate` 引入迁移工具。`migrations.FS` 是应用嵌入的 SQL 文件系统。迁移使用主库，`Up` 和 `Down` 持有迁移锁，`Status` 返回迁移状态。

```go
mg, err := migrate.New(p, migrations.FS)
if err != nil {
    return err
}
group, err := mg.Up(ctx)
```

`migrate.New` 在发现文件时检查每个版本的正向迁移。只有 `.down.sql` 的版本会直接返回带版本号的错误。`Down` 在迁移锁内检查数据库最后一个已应用的迁移组。如果任一版本缺少对应的回滚操作，整组执行前就会返回 `migrate.ErrIrreversibleMigration`，保留原有表和迁移记录。可用 `errors.Is` 识别该错误，补齐对应版本的 `.down.sql` 后重新构建迁移器。

迁移默认在每个文件执行成功后更新记录。失败的 `Up` 保持待执行，失败的 `Down` 保持已应用。解锁失败也会返回错误，若迁移本身同时失败，两项错误都可通过 `errors.Is` 或 `errors.As` 检查。重试前先核对 `Status` 和实际表结构。普通 SQL 文件可能有部分语句已生效，支持事务性 DDL 时可使用 Bun 的 `.tx.up.sql` 和 `.tx.down.sql`。需要沿用执行前标记的行为时，向 `migrate.New` 传入 Bun 的 `WithMarkAppliedOnSuccess(false)`。

## 驱动与观测

`hook.go` 直接在 `database/sql/driver` 层观测 Bun、sqlc 和事务操作。`QueryHook` 提供 `BeforeQuery` 和 `AfterQuery`。当驱动返回 `driver.ErrSkip` 时，`database/sql` 会回退到预编译执行，监控代码可根据 `ev.Skipped` 避免重复上报。

SQLite 适配器使用 `modernc.org/sqlite.NewConnector` 并在每条连接上应用 PRAGMA。bdb 占用连接级回滚钩子，应用再次注册 `RegisterRollbackHook` 会覆盖自动回滚保护。驱动包装器支持 `Unwrap() driver.Conn`，因此 `modernc.org/sqlite.Limit` 等工具可通过 `*sql.Conn` 访问原生连接。

`NewLogHook` 默认记录方言、节点、操作、耗时和错误类型。`LogAllQueries` 控制记录范围。SQL 正文、绑定参数和驱动错误原文分别通过 `LogSQL`、`LogArgs`、`LogErrorText` 独立开启。Bun 可能已经把参数展开到 SQL 中，驱动错误也可能包含业务值。自定义 Hook 仍可访问原始 `QueryEvent`。

```go
type MyMetricsHook struct{}

func (MyMetricsHook) BeforeQuery(ctx context.Context, _ *bdb.QueryEvent) context.Context {
	return ctx
}

func (MyMetricsHook) AfterQuery(_ context.Context, ev *bdb.QueryEvent) {
	if ev.Skipped {
		return
	}
	observeQueryDuration(string(ev.Dialect), ev.Role, ev.Operation, ev.Duration, ev.Err)
}
```

## `sqlc.yaml` 推荐配置

```yaml
version: "2"
sql:
  - engine: "postgresql" # 或 "mysql" / "sqlite"
    queries: "internal/repo/queries/"
    schema: "migrations/"
    gen:
      go:
        package: "sqlcgen"
        out: "internal/repo/sqlcgen"
        sql_package: "database/sql"
        emit_interface: true
        emit_empty_slices: true
        emit_pointers_for_null_types: true
```

## 方言生产注意事项

- **PostgreSQL（`pgx/v5/stdlib`）**：经过 PgBouncer Transaction Pooling 时，通过 `postgres.New(postgres.WithQueryExecMode(pgx.QueryExecModeSimpleProtocol))` 关闭服务端 prepared statement。
- **MySQL（`go-sql-driver/mysql`）**：驱动自动开启 `ParseTime=true`。建议在 DSN 中指定 `charset=utf8mb4&loc=Local`，高并发短查询可通过 `mysql.WithInterpolateParams(true)` 减少一次 RTT。
- **SQLite（`modernc.org/sqlite`）**：主库由 `bdb` 自动限制为 `MaxOpenConns(1)`。驱动在每条新建物理连接上自动注入 `PRAGMA foreign_keys=ON`、`busy_timeout` 及文件库 `journal_mode=WAL`。读多写少场景可将同一文件以 `file:app.db?mode=ro` 传入 `WithReplicas` 实现单写多读。

## 代码结构

| 文件或目录 | 职责 |
| --- | --- |
| `types.go`、`options.go` | Provider、DBTX、会话和事务选项、建连配置 |
| `db.go`、`node.go` | 会话查找、连接池生命周期、主从路由、失效句柄 |
| `tx.go`、`tx_hooks.go` | 事务、保存点、上下文有效期和提交回调 |
| `sticky.go` | 按请求和 Provider 跟踪写入 |
| `hook.go` | 驱动拦截、查询事件与慢查询日志 |
| `dialect.go`、`driver/` | 驱动接口和三个独立的驱动模块 |
| `errors.go` | `IsNotFound`、`IsDuplicateKey`、`IsForeignKey`、`IsRetryable` |
| `page/`、`migrate/` | 分页与 SQL 迁移 |
| `examples/` | 订单和账本示例及端到端测试 |

## 旧接口迁移

| 旧写法 | 新写法 |
| --- | --- |
| `bdb.Client` | `bdb.Provider` |
| `bdb.New(ctx, bdb.WithDriver(d), bdb.WithDSN(dsn), ...)` | `bdb.NewDB(ctx, d, dsn, ...)` |
| `Bun(ctx)`、`DBTX(ctx)` | `DB(ctx)`、`SQL(ctx)` |
| `WithinTx`、`WithinTxValue` | `TX`、`bdb.TxValue` |
| `WithinReadOnlyTx(ctx, fn)` | `TX(ctx, fn, bdb.WithReadOnly())` |
| `client.Ping(ctx)`、`client.SQLDB()` | `bdb.Ping(ctx, p)`、`bdb.Unwrap(p)` 返回的主库句柄的 `DB` 字段 |
| `client.Dialect()` | `drv.Dialect()` |
| `AfterCommitError.Client` | `AfterCommitError.Prov` |
| `bdb.PageRequest`、`bdb.PageResult[T]`、`bdb.Paginate` | `page.Request`、`page.Result[T]`、`page.Paginate` |
| `bdb.NewMigrator` | `migrate.New` |

## 验证

从仓库根目录运行全部五个 Go 模块的竞态测试。设置 `BDB_TEST_MYSQL_DSN` 和 `BDB_TEST_POSTGRES_DSN` 可启用真实数据库测试。请使用专用测试库。两个驱动都通过会话临时表验证提交、回滚、保存点和提交回调。MySQL DSN 需要指定默认数据库并允许创建临时表。PostgreSQL 测试还验证隔离级别、数组参数、查询超时和连接恢复，断连用例只终止测试自身的数据库会话。

```sh
go test -race -count=1 ./components/bdb/... ./components/bdb/driver/mysql/... ./components/bdb/driver/postgres/... ./components/bdb/driver/sqlite/... ./components/bdb/examples/...
golangci-lint run -c ./scripts/lint/.golangci.yaml ./components/bdb/... ./components/bdb/driver/mysql/... ./components/bdb/driver/postgres/... ./components/bdb/driver/sqlite/... ./components/bdb/examples/...
```

[订单和账本示例](examples/README.md) 使用独立的临时 SQLite 文件。

## 子模块发布

核心包、三个驱动和示例分别使用独立的 Go 模块。首次发布按核心包、驱动、示例的顺序打标。驱动的 `require` 应指向同批核心版本，示例还需引用对应的 SQLite 驱动版本。开发时由根目录 `go.work` 解析本地源码。发布验证时从仓库外设置 `GOWORK=off`，分别只引入一个驱动并编译，确认每个驱动都能独立拉取核心依赖。
