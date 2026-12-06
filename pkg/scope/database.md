# GORM 写入后，用 sqlx 或 database/sql 读取

字符串形式的 `databaseKey` 采用 **`命名空间:名字`**。例如 `commerce:orders` 中，`commerce` 是业务域，`orders` 是该域内的逻辑库名。不同业务域可以各自使用 `orders`，例如 `commerce:orders` 和 `billing:orders` 会分别跟踪写入。

访问同一逻辑库的仓储共用一个稳定的完整键。即使 GORM 和 sqlx 各自创建连接池，只要使用同一请求的 `ctx` 和同一个键，就能取得同一个跟踪对象。

仅在一个工作单元内跟踪同一个连接池时，登记和查询也可以共用主库的 `*sql.DB` 指针。跨请求的 session 读写统一使用稳定的 `命名空间:名字`。

```go
reqCtx, _ := scope.WatchDatabaseWrites(ctx, primary, readPrimary) // primary 是 *sql.DB
signals := scope.DatabaseWritesFor(reqCtx, primary)
```

### 在请求入口设置读主偏好

下面的 `session` 是应用已有的服务端会话存储。以下代码共用包级常量 `const ordersDBKey = "commerce:orders"`。写请求和读请求都经过这个入口，首次登记决定当前工作单元的读主偏好，下游仓储只按键查询。

```go
last := session.LastWrite(ordersDBKey) // 首次访问返回 time.Time{}
readPrimary := !last.IsZero() && scope.Now(r.Context()).Before(last.Add(2*time.Second))
ctx, writes := scope.WatchDatabaseWrites(r.Context(), ordersDBKey, readPrimary)
defer func() {
    if writes.Written() {
        session.SaveWriteIfNewer(ordersDBKey, scope.Now(ctx))
    }
}()
next.ServeHTTP(w, r.WithContext(ctx))
```

延迟回写会在处理器返回或 panic 时执行。外层 session 中间件应在回写之后持久化，按同一 session、同一逻辑库原子保留较新的时间。后续请求单纯读主时，`Written()` 仍为 `false`，窗口按原定时间到期。

### 在最外层提交成功后标记写入

这里的 `p` 是普通 Gala `db.Provider`。创建订单的服务拥有最外层事务，因此能判断订单是否已提交。若这段操作被移到一个更大的事务内，也要把标记移到那个事务的提交处。

```go
err := p.TX(ctx, func(txCtx context.Context) error {
    return p.DB(txCtx).Create(order).Error
}, db.WithMaster())
if err == nil {
    scope.DatabaseWritesFor(ctx, ordersDBKey).MarkWritten()
}
return err
```

由 sqlx 或原生 `database/sql` 执行写入时，标记时机相同：自动提交的写入成功后即可标记；显式事务要等含写入的最外层事务提交成功。回滚、只读事务和空操作都跳过标记。

### 查询时按信号选择连接

这段 sqlx 仓储代码使用 PostgreSQL。入口要求读主，或本请求刚提交过写入，就选主库；其余请求走副本。仓储可用于未启用跟踪的请求，两个方法对 nil 都返回 `false`。

```go
signals := scope.DatabaseWritesFor(ctx, ordersDBKey)
reader := replica // primary 和 replica 均为 *sqlx.DB
if signals.ReadFromWriter() || signals.Written() {
    reader = primary
}
return reader.GetContext(ctx, &status, "SELECT status FROM orders WHERE id = $1", id)
```

原生 `database/sql` 仓储用同一个判断选出 `*sql.DB`，查询写成 `reader.QueryRowContext(ctx, query, id).Scan(&status)`。GORM 业务仓储可以封装下面的选择，再用返回的会话查询订单。在已有事务中传入 `txCtx`，查询沿用该事务的连接。

```go
func orderReader(ctx context.Context, p db.Provider) *gorm.DB {
	signals := scope.DatabaseWritesFor(ctx, ordersDBKey)
	if signals.ReadFromWriter() || signals.Written() {
		return p.DB(ctx, db.WithMaster())
	}
	return p.DB(ctx)
}
```
