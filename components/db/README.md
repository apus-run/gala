# Gala DB

业务服务通常只需创建一个 `db.Provider`，在启动时用 `registry` 迁移模型，再用 `store.Store[T]` 读写数据。这两个包随 `components/db` 发布。需要链式查询的项目可以另外引入 `repo` 模块。

[快速开始](#快速开始) · [事务与读写路由速查](#事务与读写路由速查) · [租户列表](#按租户列出活跃用户) · [批量写入](#停用账户与批量导入) · [JSON 列](#读写-json-列) · [跨表事务](#注册用户并写入事件) · [提交后回调](#提交成功后再发通知) · [旧项目升级](#独立模块与旧项目升级) · [写后读主](#写后读主) · [运行测试](#运行测试)

## 快速开始

以下示例使用 SQLite 内存库。准备 Go 1.27 或更高版本，启用 cgo 并安装 C 编译器。

**已经检出 Gala 源码**：在仓库根目录运行下面的命令，即可体验一次完整的事务写入。示例建表、插入用户，并在事务提交后的回调中读回用户。输出包含 `PASS: ExampleAfterCommit`，表示实际读取结果与示例中的 `已提交用户: 林溪` 一致。[查看完整示例](./example_test.go)

```sh
go test -run '^ExampleAfterCommit$' -v -count=1 ./components/db
```

[业务示例与验证用例](./examples/README.md)可以直接运行。活动报名演示扣减名额和提交后通知，测试会让 8 位会员并发抢最后一个名额。成员列表示例按租户和 JSON 标签筛选、排序分页，并展示停用成员前后的查询结果。

```sh
go run ./components/db/examples/booking
go run ./components/db/examples/members
go test -race -count=1 ./components/db/examples/...
```

**在自己的项目中接入**：下面的程序演示 Registry 迁移和 Store 的增查。要试用当前工作树中的全部 API，可在 **Gala 仓库的上一级目录** 执行以下命令，使示例项目直接引用本地源码。

```sh
mkdir db-demo
cd db-demo
go mod init example.com/db-demo
go work init . ../gala/components/db ../gala/components/db/page ../gala/components/db/where
```

已有工作区的项目可用 `go work use` 添加上述目录。只需体验下面的基础 CRUD，也可按[独立模块安装说明](#独立模块与旧项目升级)选择已打标签的版本。

将下面的程序保存为业务项目的 `main.go`。它迁移用户表、创建一条记录，再按租户和主键读回。

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/registry"
	"github.com/apus-run/gala/components/db/store"
	"github.com/apus-run/gala/components/db/where"
	"gorm.io/driver/sqlite"
)

type User struct {
	ID       uint
	TenantID string
	Name     string
	Active   bool
}

func main() {
	if err := run(context.Background()); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	p, err := db.NewDB(sqlite.Open("file:gala-demo?mode=memory&cache=shared"))
	if err != nil {
		return err
	}
	defer p.Close()

	models := registry.NewRegistry()
	models.Register(&User{})
	if err := models.Migrate(p.DB(ctx)); err != nil {
		return err
	}

	users := store.NewStore[User](p)
	user := User{TenantID: "north", Name: "林溪", Active: true}
	if err := users.Create(ctx, &user); err != nil {
		return err
	}
	saved, err := users.Get(ctx, where.F("tenant_id", user.TenantID, "id", user.ID))
	if err != nil {
		return err
	}
	fmt.Println(saved.ID, saved.Name, saved.Active)
	return nil
}
```

在 `main.go` 所在目录运行：

```sh
go run .
# 1 林溪 true
```

在服务里，启动时创建 Provider 和 Store，处理 HTTP 请求时把 `r.Context()` 传给 Store，服务退出时关闭 Provider。接 MySQL 或 PostgreSQL 时，把构造函数的参数换成相应驱动的 `mysql.Open(dsn)` 或 `postgres.Open(dsn)`。[两种驱动的接入示例](./integration/integration_test.go)

## 事务与读写路由速查

下列 API 对应当前工作树，使用本地工作区即可运行。这一版将原有的 `TransactionValue` 更名为 `TxValue`。

| 我想做什么 | 调用方式 | 行为 |
| --- | --- | --- |
| 创建用户并返回主键 | [`db.TxValue(ctx, p, fn)`](#从事务返回用户主键) | 成功时返回回调的值，TX 返回错误时返回该类型的零值和错误。 |
| 提交后发送通知 | [`db.AfterCommit(txCtx, notify)`](#提交成功后再发通知) | 同一连接最外层提交后执行。保存点回滚会丢弃该层登记的通知。 |
| 在事务期间独立查询 | [`db.Outside(txCtx)`](#在事务期间独立读取) | 用返回的上下文获取新会话，保留请求的值、取消信号和截止时间。 |
| 某个库写入后，在这次请求里读主 | [`ctx = db.TrackWrites(ctx)`](#同一请求内读回刚写入的数据) | 每个 Provider 独立跟踪，回滚批次的写入标记会丢弃。 |
| 从请求开始就读主 | [`ctx = db.ReadFromWriter(ctx)`](#同一请求内读回刚写入的数据) | 把返回的 ctx 传给后续查询，对所有 Provider 生效。 |
| 测试提交后回调，并在用例结束时回滚 | [`testDB := db.AsCommitted(tx)`](#在可回滚的测试中运行回调) | 业务使用 testDB，测试持有外层事务并负责回滚。 |

### SQLite 写锁等待

通过 `db.NewDB` 创建的 Provider 在开启 SQLite 最外层事务时遇到 `SQLITE_BUSY`，会通过 [Gala Retry](../retry) 每隔 5 毫秒重试，等待预算约 3 秒。`p.TX` 和 `db.TxValue` 遵循同一规则。上下文取消或到期会提前结束等待。获取写锁后，业务回调仍使用调用方原有的上下文和截止时间。

并发写入时可用 `_txlock=immediate` 让 SQLite 在 `BEGIN` 阶段申请写锁。为让短截止时间生效，创建连接时应关闭驱动内部的锁等待，否则单次驱动调用可能超过上述预算。

| SQLite 驱动 | 连接参数 |
| --- | --- |
| `github.com/glebarez/sqlite` | `?_txlock=immediate&_pragma=busy_timeout(0)` |
| `gorm.io/driver/sqlite` | `?_txlock=immediate&_busy_timeout=0` |

只有业务回调尚未执行时才能重试。嵌套保存点、业务 SQL、提交和提交后回调的错误都会直接返回。其他数据库保持原有行为。[写锁竞争测试](integration/sqlite_test.go) · [重试边界测试](sqlite_test.go)

### 从事务返回用户主键

沿用快速开始中的 `User` 和 `p`。在事务函数内使用参数 `txCtx` 执行 SQL。Go 会根据回调推断结果类型；末尾的选项会传给 `p.TX`。

```go
func createUserID(ctx context.Context, p db.Provider, user User) (uint, error) {
	return db.TxValue(ctx, p, func(txCtx context.Context) (uint, error) {
		if err := p.DB(txCtx).Create(&user).Error; err != nil {
			return 0, err
		}
		return user.ID, nil
	}, db.WithMaster())
}
```

调用方用 `id, err := createUserID(ctx, p, user)` 接收结果，先检查 `err`。在同一连接的嵌套事务里，返回的 ID 仍要等外层提交才会持久化。如果提交后回调失败，结果也是 `0, err`，此时要检查 `db.ErrAfterCommit` 再决定重试哪一步。[提交后错误处理](#提交成功后再发通知)

在仓库根目录运行完整 SQLite 示例：

```sh
go test -run '^ExampleTxValue$' -v -count=1 ./components/db
```

### 在事务期间独立读取

需要在事务中查询此前已提交的用户时，可调用 `p.DB(db.Outside(txCtx), db.WithMaster()).First(&saved, id)`。`Outside` 会移除上下文中所有 Provider 的事务，独立查询可能需要连接池中的另一条连接。要读取本事务刚写入的用户，继续传 `txCtx`。事务函数返回后，再使用原 `txCtx` 查询同一库或注册回调会得到 `db.ErrTransactionEnded`。[独立读取测试](./tx_hooks_test.go)

## 按租户列出活跃用户

假设接口收到 `GET /users?offset=0&limit=10&sort=name&q=林`。下面的函数沿用上例的 `User`，参数 `tenantID` 是认证层已确认的租户标识，`q` 来自 `r.URL.Query()`。需要额外导入 `net/url` 和 `github.com/apus-run/gala/components/db/page`。

```go
func listActiveUsers(ctx context.Context, users *store.Store[User], tenantID string, q url.Values) (page.Page[*User], error) {
	var result page.Page[*User]
	window, err := page.ParsePagination(q)
	if err != nil {
		return result, err
	}
	order := "id"
	if sort := q.Get("sort"); sort != "" {
		order = sort + ",id"
	}
	columns, err := (where.Sortable{"id": "id", "name": "name"}).Parse(order)
	if err != nil {
		return result, fmt.Errorf("userlist: bad request: %w", err)
	}
	opts := where.F("tenant_id", tenantID, "active", true).
		O(window.Offset).L(window.Limit).S(columns...)
	if keyword := q.Get("q"); keyword != "" {
		opts.Q("name LIKE ?", "%"+keyword+"%")
	}
	total, rows, err := users.List(ctx, opts)
	if err != nil {
		return result, fmt.Errorf("userlist: list users: %w", err)
	}
	return page.NewPage(rows, total, window), nil
}
```

排序允许 `name`、`-name` 和 `id` 等白名单写法。同名用户之间按主键排序，同一份数据翻页时有确定的顺序。响应中的 `items` 是当前页，`total` 是该租户符合筛选条件的总数。分页默认从偏移 0 取 20 条，显式 `limit` 的范围是 1 到 100。HTTP 层可用 `errors.Is` 匹配 `page.ErrInvalidPagination` 和 `where.ErrInvalidSort`，返回 400。

“加载更多”接口可以用同一份筛选和排序条件调用 `users.ListSimple(ctx, opts)`，直接返回 `page.SimplePage[*User]`。它省去计数查询，每页最多返回 100 条，通过多取一行设置 `has_more`。当 `has_more` 为真时，下一次请求使用响应中的 `offset + limit` 作为偏移。

使用 `ListSimple` 或 `Sole` 的服务，在启动时为每个参与查询的 GORM 实例注册一次 `store.ListSimplePlugin`。沿用快速开始中的 `p` 和 `ctx` 即可完成注册。

```go
if err := p.DB(ctx).Use(store.ListSimplePlugin{}); err != nil {
	return err
}
```

直接使用 `gorm.Open` 的服务可以在返回的 `*gorm.DB` 上调用同一个 `Use` 方法。缺少插件时，`ListSimple` 会在发送分页 SQL 前返回 `store.ErrListSimplePluginRequired`，`Sole` 会返回 `errors.ErrUnsupported`。普通 `List` 和 CRUD 可以直接使用。注册后，会话、scope 或查询回调生成的 `Raw(...)` 都会在执行前被拦截。

通常一次查询就能判断是否还有下一页。回调把 SQL 的 `LIMIT` 限制在页大小以内时，响应采用实际的 `offset` 和 `limit`。只有结果填满该页，Store 才按主查询最终的筛选、绑定参数和排序补查一行。两次读取复用调用方的事务，事务外使用主查询选中的同一个读库。若回调固定了偏移量，导致补查无法定位下一行，`ListSimple` 会返回错误。

在 `READ COMMITTED` 隔离级别下，同一事务内的两条 `SELECT` 也可能看到不同的已提交数据。例如，第一页按名称升序读到 `b`、`c` 后，另一事务插入 `a` 并提交，补查的 `OFFSET 2` 就可能再次读到 `c`，使 `has_more` 为真。需要两次普通读取共享快照时，可以在 MySQL InnoDB 或 PostgreSQL 的 `REPEATABLE READ` 事务中调用 `ListSimple`。

GORM 也会对额外读取的探测行执行模型的 `AfterFind`。即使该行不在本页的 `items` 中，它的钩子返回错误时，整个 `ListSimple` 调用也会返回该错误。

如果接口约定 `page` 和 `size`，先用 `page.ParsePageParams` 校验参数，再用 `page.FromPage` 计算偏移并检查溢出。响应需要总页数和上下页标记时，用 `page.NewMeta(params, total)` 生成分页元数据。查询单条详情时用 `users.Get(ctx, where.F("tenant_id", tenantID, "id", id))`，未找到时可用 `errors.Is(err, gorm.ErrRecordNotFound)` 映射为 404。[两种分页参数的示例](./page/http_example_test.go) · [实库分页用例](./integration/integration_test.go)

按业务键查找唯一用户时，可以调用 `users.Sole(ctx, where.F("tenant_id", tenantID, "name", name))`。没有匹配行时返回 `nil, gorm.ErrRecordNotFound`，恰好一行时返回该用户，同一租户内出现重名时返回 `nil, store.ErrMultipleRows`。两种错误都可以用 `errors.Is` 判断。`Sole` 忽略列表的 `Limit` 和 `Offset`，用一条模型查询最多取两行。回调用 `Raw` 替换这条查询时，`Sole` 会在驱动执行前返回 `nil, errors.ErrUnsupported`。使用 `Sole` 前需在启动阶段注册 `store.ListSimplePlugin`。

<details>
<summary>已有 GORM 会话上的分页与排序规则</summary>

`where.F(...)` 只添加过滤条件，沿用会话已有的条数和偏移。要从头取数用 `where.O(0)`，要清除条数限制用 `where.L(0)`。`Store.List` 始终返回全部匹配行的总数，未指定正数条数时最多取 `page.DefaultSize` 行。显式排序和 GORM scope 提供的排序优先，普通模型默认按主键各列依次降序。分组或聚合结果需要稳定分页时，通过 `Orders` 指定结果列的顺序。

</details>

## 停用账户与批量导入

停用账户只需改一列。把租户和用户 ID 放在同一条更新的条件里，再用 `UpdateFields` 把 `active` 设为 `false`。没有匹配行时这个方法也返回成功，适合只关心最终状态的接口。

```go
func disableUser(ctx context.Context, users *store.Store[User], tenantID string, id uint) error {
	filter := where.F("tenant_id", tenantID, "id", id)
	return users.UpdateFields(ctx, filter, map[string]any{"active": false})
}
```

| 业务操作 | Store 方法 | 写入行为 |
| --- | --- | --- |
| 导入一批新用户 | `users.CreateBatch(ctx, rows)`，其中 `rows` 是 `[]User` | 每 100 行插入一批，生成的主键写回切片。默认事务下，后续批次失败会回滚此前批次。 |
| 保存一个完整用户 | `users.Update(ctx, &user)` | 按完整主键更新，普通字段的零值也会写入。值相同也算成功。模型无主键或任一主键分量为零时返回 `gorm.ErrPrimaryKeyRequired`，记录不存在时返回 `gorm.ErrRecordNotFound`。 |
| 只改指定字段 | `users.UpdateFields(ctx, filter, fields)` | map 中的 `false`、`0`、`""` 都会写入，省略的字段保留原值。业务主键允许零值时也可以传显式条件。 |
| 给多条已有记录分别改名 | `users.PatchBatchByID(ctx, patches)` | 每个补丁含单列主键和结构体。默认跳过零值字段，任一主键未命中会返回 `gorm.ErrRecordNotFound` 并撤销整批。 |

后台任务可以对已确认归属的主键构造不同的补丁。假设第二条记录已删除，第一条的姓名也会恢复原值。

```go
func renameUsers(ctx context.Context, users *store.Store[User], firstID, secondID uint) error {
	return users.PatchBatchByID(ctx, []store.Patch[User]{
		{ID: firstID, Values: User{Name: "林溪"}},
		{ID: secondID, Values: User{Name: "周宁"}},
	})
}
```

若显式开启 GORM 的 `SkipDefaultTransaction`，需要整批回滚的导入应放进 `p.TX`，并把 `CreateBatch` 的错误返回给事务回调。`PatchBatchByID` 在已有事务内会建立保存点，调用方可以接住批次错误，继续提交外层事务中的其他写入。[零值更新和回滚用例](./store/store_test.go)

## 读写 JSON 列

从 `github.com/apus-run/gala/pkg/sqljson` 导入 `sqljson`。JSON 列使用 Go 1.27 的 `encoding/json/v2`。结构体用 `sqljson.Value[T]` 包装，切片和 map 可以直接索引。需要延迟解析的文档用 `sqljson.Raw` 保存。

```go
type Ticket struct {
	ID       uint                    `json:"id"`
	Steps    sqljson.Array[string]   `json:"steps" gorm:"type:json;not null"`
	Labels   sqljson.Map[string]     `json:"labels" gorm:"type:json;not null"`
	Settings sqljson.Value[Settings] `json:"settings,omitzero" gorm:"type:json"`
	Payload  *sqljson.Raw            `json:"payload" gorm:"type:text"`
}

type Settings struct {
	Theme string         `json:"theme"`
	Extra jsontext.Value `json:",embed"`
}

func newTicket(body []byte) (Ticket, error) {
	payload, err := sqljson.ParseRaw(body)
	if err != nil {
		return Ticket{}, err
	}
	settings := sqljson.New(Settings{Theme: "dark"})
	ticket := Ticket{Labels: make(sqljson.Map[string]), Settings: settings, Payload: &payload}
	ticket.Steps = append(ticket.Steps, "review")
	ticket.Labels["source"] = "webhook"
	return ticket, nil
}
```

读取时可以直接用 `ticket.Steps[0]` 和 `ticket.Labels["source"]`。当 `ticket.Settings.Valid` 为 true 时，用 `ticket.Settings.V.Theme` 读取主题。零值 `sqljson.Array`、`sqljson.Map`、`sqljson.Raw` 分别编码为 `[]`、`{}`、`null`，这三种类型用指针表示可空列。原始文档在解析时复制并校验，写入数据库时再次校验。

### 可空列与业务零值

`sqljson.Value[T]` 的零值写入 SQL `NULL`。`sqljson.New(v)` 会设置 `Valid = true`，即使 `v` 为 `0` 或 `false` 也会写入该值。

```go
var quota sqljson.Value[*int]    // SQL NULL，Valid 为 false
quota = sqljson.New(new(0))      // JSON 数字 0，Valid 为 true
quota = sqljson.New((*int)(nil)) // JSON null，Valid 为 true
```

`Scan(nil)` 清空 `V` 并将 `Valid` 置为 false。`Scan` 失败时两个字段都保留原值。模型编码为 JSON 时直接输出列值，两种空值都输出 `null`。使用 `json:",omitzero"` 可省略 `Valid` 为 false 的字段，保留有效的零值和 JSON null。

用 `json.Unmarshal` 接收请求时，解码器可能在读到尾部非法内容前已经写入部分字段。需要保留原对象时，先解码到临时变量，整份文档验证成功后再赋值。

从 `github.com/apus-run/gala/pkg/optional` 导入 `optional`。处理 PATCH 时，用 `optional.PatchField[sqljson.Value[Settings]]` 接收字段。省略字段时跳过该列，显式传入 `null` 时清空字段并写入 SQL `NULL`。嵌套值继承调用方的 JSON v2 选项，包括 `json.RejectUnknownMembers(true)`。给 `UpdateFields` 传入 `sqljson.New(settings)` 会替换整列。[三种数据库的读写用例](./integration/json_test.go)

示例中的 `Extra` 使用 `encoding/json/jsontext.Value` 接住未知字段，读出并修改 `Theme` 后写回时会保留这些字段。不同版本的服务共同读写订单快照时，可以用这个方式保留新字段。

### JSON 列的存储约定

`Value()` 和 `Scan()` 共享固定的存储选项。以下约定描述应用交给驱动的 JSON 文本。原生 JSON 列可以重新排版、重排键或转换数字。[固定字节测试](../../pkg/sqljson/value_test.go)

| 数据 | 存储约定 |
| --- | --- |
| 普通切片和 map | nil 写入 JSON `null`，已初始化的空集合写入 `[]` 或 `{}`。普通 `[]byte` 遵循 v2 的二进制编码规则。 |
| `sqljson.Array`、`sqljson.Map` | 零值写入 `[]`、`{}`，包括嵌套在结构体中的字段。 |
| map 键 | 使用 `json.Deterministic(true)` 排序。自定义编码方法负责自身的输出顺序。 |
| 结构体字段 | 读取时优先匹配精确名称，兼容大小写差异。未知字段默认忽略，可用 `json:",embed"` 保留。 |
| `time.Duration` | 以有符号整数纳秒读写。例如 1.5 秒存为 `1500000000`。 |
| `sqljson.Raw` | 校验完整 JSON，保留传入文本中的空白与键顺序。 |

接口层的 `json.Marshal` 和 `json.Unmarshal` 沿用 v2 调用选项。例如普通 nil 切片默认输出 `[]`，需要输出 `null` 时传入 `json.FormatNilSliceAsNull(true)`。接口中的 `time.Duration` 也需要明确约定格式。

使用 `errors.As(err, &failure)` 提取 `var failure *sqljson.Error`。日志中可记录 `failure.Type` 和 `failure.Op`。底层 `failure.Err` 可能包含原始数据。四种列类型用 `%v`、`%+v`、`%#v` 打印时只显示摘要，显式调用 `sqljson.Raw.String()` 可读取原文。

| 场景 | 存储方式 |
| --- | --- |
| 大整数 ID | 选用 `int64` 或 `uint64`。解码到 `any` 的数字默认为 `float64`，可能丢失精度。 |
| 状态码数组 | `sqljson.Array[State]` 支持以 `uint8` 为底层类型的枚举，数据库和 JSON 接口默认使用数字数组。 |
| 可空标量 | 需要区分 JSON `null` 和数字 `0` 时用 `sqljson.Value[*int]`。`sqljson.Value[int]` 扫描 JSON `null` 后得到有效的 `0`，写回时会存成数字 `0`。 |
| 精确金额 | 用 `pkg/numeric.Decimal` 编码为 JSON 字符串，或用整数存储最小货币单位。MySQL 原生 JSON 和 SQLite 顶层数值都可能对高精度小数取近似值。 |
| Webhook 验签原文 | 需要保留合法 JSON 的空格、换行和键顺序时，使用 `sqljson.Raw` 搭配容量足够的文本列。原生 JSON 列可能重新格式化内容。任意二进制原文可用字节列保存。 |

支付回调可在同一事务中按订单 ID 和旧状态更新，仅当 `RowsAffected == 1` 时写入回执。回执表以订单 ID 为主键，写入失败时回滚状态变更。这里假设每笔订单只允许成功支付一次。[订单快照、租户隔离和并发回调用例](./integration/json_order_test.go)

`db.NewDB` 在默认日志、自定义 Logger 和 `Debug()` 的 SQL 追踪中保留参数占位符。敏感值应作为参数传入。直接写入 SQL 字符串的文本、驱动错误信息和后续手工替换的会话 Logger 由调用方管理。

### 查询和原子更新 JSON 路径

导入 `github.com/apus-run/gala/components/db/jsonexpr`。下面的语句在数据库中检查旧主题并更新同一个键。两个请求同时修改不同键时，各自从数据库当前行计算新值。

```go
func changeTheme(ctx context.Context, tickets *store.Store[Ticket], id uint, old, next string) error {
	theme := jsonexpr.At("settings", "theme")
	filter := where.F("id", id).C(theme.Equal(old))
	return tickets.UpdateFields(ctx, filter, map[string]any{"settings": theme.Set(next)})
}
```

旧值不匹配时，`UpdateFields` 返回成功且没有匹配行。需要判断是否命中时可用 GORM 的 `RowsAffected`。同一条件可传给 `repository.WhereExpr(theme.Equal(old))` 或 `g.Where(theme.Equal(old))`。

`Set`、`Equal`、`Contains` 共用 `sqljson.Value` 的存储编码。SQLite 比较绝对值达到 2⁵³ 的整数时，使用 JSON 原始数字文本精确匹配，避免相邻 ID 转为浮点数后误命中。请将此类 ID 存为十进制整数，带小数点或指数的写法视为不同值。需要保留顶层大整数的原文时使用 TEXT 列。

| 业务操作 | 表达式 |
| --- | --- |
| 检查键是否存在，包含 JSON null | `theme.Exists()` |
| 只匹配 JSON null | `theme.Equal(nil)` |
| 判断步骤数组是否直接包含某个标量 | `jsonexpr.At("steps").Contains("review")` |
| 至少有两个步骤 | `gorm.Expr("? >= ?", jsonexpr.At("steps").Length(), 2)` |
| 替换第一个数组元素 | `jsonexpr.At("steps", 0).Set("review")` |
| 将主题设为 JSON null 或删除该键 | `theme.Set(nil)` 或 `theme.Remove()` |

路径中的字符串表示对象键，点是键名的一部分，非负整数表示从零开始的数组下标。列名使用表结构中的标识符。路径和值通过参数绑定。对象可以新增键，父路径缺失、列为 SQL `NULL` 或数组下标越界时保留原值。每个更新表达式修改一列中的一个路径。已在 SQLite、MySQL 8.4 和 PostgreSQL 18 上验证，PostgreSQL 覆盖 JSON 和 JSONB 列。[查询与并发更新用例](./integration/jsonexpr_test.go)

## 注册用户并写入事件

注册成功时，用户表和注册事件表各写一条记录。启动时把 `User` 和 `SignupEvent` 都注册到同一个 Registry，再调用 `Migrate`。两次写入使用同一个 Provider，并传入回调的 `txCtx`。事件创建失败时，返回的错误也会撤销刚插入的用户。

```go
type SignupEvent struct {
	ID     uint
	UserID uint `gorm:"uniqueIndex"`
}

func registerUser(ctx context.Context, p db.Provider, user User) error {
	users := store.NewStore[User](p)
	events := store.NewStore[SignupEvent](p)

	return p.TX(ctx, func(txCtx context.Context) error {
		if err := users.Create(txCtx, &user); err != nil {
			return err
		}
		return events.Create(txCtx, &SignupEvent{UserID: user.ID})
	}, db.WithMaster())
}
```

`db.WithMaster()` 让这次事务从写库开启。服务层也可以事先构建两个 Store，再把它们传给业务函数。`db.NewDB` 开启 GORM 的错误翻译，遇到唯一键冲突时可用 `errors.Is(err, gorm.ErrDuplicatedKey)` 识别。

## 提交成功后再发通知

沿用快速开始中的 `User`。把通知注册到写入时的 `txCtx` 上；事务回滚时，登记的通知随之丢弃。下面的 `notify` 由业务方提供，参数是回调上下文和已提交的用户 ID。

```go
func createAndNotify(ctx context.Context, p db.Provider, user *User, notify func(context.Context, uint) error) error {
	return p.TX(ctx, func(txCtx context.Context) error {
		if err := p.DB(txCtx).Create(user).Error; err != nil {
			return err
		}
		id := user.ID
		return db.AfterCommit(txCtx, func(readCtx context.Context) error {
			return notify(readCtx, id)
		})
	}, db.WithMaster())
}
```

- **使用回调参数。** `readCtx` 保留注册时上下文的值、截止时间和取消信号，可用于 `p.DB(readCtx)` 查询。原来的 `txCtx` 在事务函数返回后失效。事务外调用 `AfterCommit` 会立即执行回调并返回它的错误。
- **处理保存点回滚。** 同一连接上的嵌套 `p.TX` 成功后，回调仍等待最外层提交。若 GORM 回滚 `CreateInBatches` 的隐式保存点，该批次登记的回调和写入标记一起丢弃，外层可以继续提交。
- **区分写入失败与通知失败。** `errors.Is(err, db.ErrAfterCommit)` 表示有事务已提交，但随后执行的回调报错。此时重试整笔注册操作可能重复写入。多个 Provider 嵌套时，用 `var committed *db.AfterCommitError` 和 `errors.As(err, &committed)` 取出 `committed.Prov`，确认哪个库已提交；`committed.Err` 汇总回调错误。不同库独立提交，内层错误传出仍会使外层回滚。

若业务通过 `db.WithTransaction(tx)` 传入自行管理提交的事务，`AfterCommit` 在该 `Provider.TX` 中注册会返回 `db.ErrUnmanagedTransaction`。由持有 `tx` 的调用方在提交成功后发通知。[可运行的提交后读取示例](./example_test.go) · [事务边界与错误处理测试](./tx_hooks_test.go)

## 独立模块与旧项目升级

升级到计划发布的 `v0.18.3` 时，将 `db.TransactionValue(ctx, p, fn, opts...)` 改为 `db.TxValue(ctx, p, fn, opts...)`。参数和返回值保持一致。

`store` 和 `registry` 的导入路径分别是 `github.com/apus-run/gala/components/db/store` 和 `github.com/apus-run/gala/components/db/registry`。下列三个包各有自己的 `go.mod`。

| 模块（省略前缀 `github.com/apus-run/gala/`） | 职责 | 运行时依赖 |
| --- | --- | --- |
| `components/db/page` | 解析 HTTP 分页参数，生成分页结果 | Go 标准库 |
| `components/db/where` | 为 Store 或 GORM 查询组合筛选、排序和分页条件 | `page`、GORM |
| `components/db/repo` | 兼容原有链式查询、分页和批量操作 | `db`、`page`、GORM |

以下命令安装已打标签的 `v0.18.2`，可运行快速开始中的 Store 示例。`AfterCommit`、`TrackWrites` 和 `AsCommitted` 示例对应当前源码，试用时请使用前面的本地工作区。

```sh
go get github.com/apus-run/gala/components/db@v0.18.2 gorm.io/driver/sqlite@v1.6.0
```

旧项目沿用原导入路径。升级到拆分版本时，把父模块与用到的子模块一起升级，避免 Go 从旧父模块和新子模块同时找到同一个包。继续使用链式仓储的项目可执行下面的命令。使用前面的本地工作区时，执行 `go work use ../gala/components/db/repo` 即可。

```sh
go get github.com/apus-run/gala/components/db@v0.18.2 github.com/apus-run/gala/components/db/repo@v0.18.2
```

例如，已有的列表服务可以继续按租户筛选，按主键倒序返回第一页。启动时用 `repo.New[User](p)` 构造仓储，处理构造错误后把它传给列表服务。查询在 `Execute(ctx)` 时取得当前请求的会话。

```go
func firstPage(ctx context.Context, users *repo.Repository[User], tenantID string) (*page.Meta, []User, error) {
	return users.Where("tenant_id", tenantID).
		OrderBy("id", "desc").
		Paginate(1, 20).
		Execute(ctx)
}
```

<details>
<summary>链式查询、计数和受限写入的规则</summary>

用 `orders, err := repo.New[Order](ordersDB)` 构造仓储，在初始化时处理错误。模型由泛型 `T` 指定，可以是结构体或指向结构体的一层指针。通常使用 `Order`，这样单条查询返回 `*Order`。记录条件用主键参数或 `Where` 表达。

普通方法、链式查询的终结方法和分页的 `Execute(ctx)` 都按传入的 ctx 获取句柄。在 `ordersDB.TX` 回调中，把 `txCtx` 传给同一个仓储，单条和批量操作都会加入该事务。`DeleteBatch` 收到空 ID 列表时直接成功返回。

多租户动态筛选可用 `r.Where("tenant_id", tenant).WhereExpr(clause.Or(filters...))`。条件组与租户条件通过 AND 连接，单项 OR 仍受租户条件限制。没有候选条件时，空 `clause.Or()` 会返回 nil，执行时会报错。若希望查询租户下的全部记录，应明确跳过该组。

仓储的按 ID 方法要求模型恰有一个主键列，其他模型调用时返回 `repo.ErrInvalidID`。复合主键可通过完整条件定位，例如 `r.Where("tenant_id", tenant).Where("number", number)`。

事务句柄自带的条件会和指定主键取交集。链式写入、按主键写入和 `Store.Delete` 都在嵌套 GORM scope 生效后确定目标。仓储链上显式指定的 `Limit` 和 `Offset` 各自优先，省略的部分沿用 scope。`Limit(2).Limit(0)` 读取和写入都是零行。

含 JOIN、`Limit` 或正数 `Offset` 的写入按完整主键定位，支持复合主键。投影支持列、通配符、简单算术和 `AS` 别名。可以按列或别名排序，需要稳定顺序时加上主键作为最后的排序列。SQL 函数、去重、分组或其他无法确认目标行的投影会在写入前返回错误。需要按聚合结果修改数据时，先确定目标主键，再显式按键写入。GORM 默认仍要求显式写入条件。

`Count` 统计查询结果的行数，包含投影值为 `NULL` 的行。`Select(...).Distinct()` 的总数按去重后的行数计算。`Exists` 按相同的投影和偏移判断是否还有记录。两者都沿用 GORM 查询回调追加的筛选条件。按字段分组可用 `GroupBy("region", "status")`。原生 `GROUP BY` 表达式沿用查询的投影，按列位置分组时请保持原来的列顺序，在严格分组模式下应显式选取分组列或聚合值。

MySQL 联表可以选取同名列。遇到通配符等列数无法直接确定的投影时，组件先用 `LIMIT 0` 读取列信息，再由数据库完成统计。分页保留筛选条件和排序，由 `Paginate(page, perPage)` 决定取数范围，总数覆盖所有页。即使查询链或 GORM scope 已设置偏移，第一页也从第一条匹配记录开始。

</details>

## 写后读主

### 同一请求内读回刚写入的数据

配置 GORM DBResolver 后，在请求入口调用一次 `db.TrackWrites`，把**返回的 ctx** 传给同一请求中的 Provider、Store 或仓储。某个 Provider 成功写入后，该请求接下来通过它发起的读取会走主库。托管事务在最外层提交后设置标记，提交后回调也能用它读到刚写入的数据。

```go
func createAndRead(ctx context.Context, users *store.Store[User], user *User) (*User, error) {
	ctx = db.TrackWrites(ctx)
	if err := users.Create(ctx, user); err != nil {
		return nil, err
	}
	return users.Get(ctx, where.F("tenant_id", user.TenantID, "id", user.ID))
}
```

单次查询可显式使用 `db.WithMaster()`。若整个请求需要从一开始就对所有 Provider 读主，用 `ctx = db.ReadFromWriter(ctx)`。外部事务由调用方提交时，也可在提交成功后用它设置后续读取的路由。[主从路由测试](./sticky_test.go)

### 跳转到下一请求后读主

新的 HTTP 请求有自己的上下文。需要读到上一次请求提交的数据时，用 `p.DB(ctx, db.WithMaster())` 执行这次查询。其他查询继续使用 `p.DB(ctx)`。如果已经在事务里，把 `txCtx` 传给 Provider、Store 或仓储，即可沿用同一条连接。

例如，注册成功后会跳转到用户详情页。注册处理器拥有前面 `registerUser` 的最外层事务，可以在成功返回后，把提交时间写入当前用户的服务端 session。两个请求共用逻辑库键 `const usersDBKey = "accounts:users"`。

```go
if err := registerUser(r.Context(), p, user); err != nil {
	return err
}
session.SaveWriteIfNewer(usersDBKey, time.Now())
```

详情处理器将 `session.LastWrite(usersDBKey)` 传给业务查询。下面的例子在提交后的两秒内读主。首次访问时，session 返回零时间，查询沿用默认路由。

```go
func findUser(ctx context.Context, p db.Provider, tenantID string, id uint, lastWrite time.Time) (*User, error) {
	var opts []db.Option
	if !lastWrite.IsZero() && time.Now().Before(lastWrite.Add(2*time.Second)) {
		opts = append(opts, db.WithMaster())
	}

	var user User
	err := p.DB(ctx, opts...).Where("tenant_id = ? AND id = ?", tenantID, id).Take(&user).Error
	if err != nil {
		return nil, err
	}
	return &user, nil
}
```

读主窗口由业务按副本延迟决定。自动提交的写入在成功返回后登记，嵌套事务由最外层提交方登记。并发请求更新同一个 session 时保留较新的时间。如果一组 Store 查询都需要读主，可以用 `p.TX(ctx, fn, db.WithMaster())` 开启事务，再把回调的 `txCtx` 传给这些查询。[实库路由测试](./integration/integration_test.go) · [与 sqlx 共享写入标记](../../pkg/scope/database.md)

### 写事务的路由

`Store.Update` 在同一事务里写入关联并复查主记录。主记录缺失时返回 `gorm.ErrRecordNotFound`，已执行的关联写入一起回滚。`Repository.UpdateBatch` 遇到缺失的 ID 时返回 `repo.ErrRecordNotFound` 并回滚整批。这两个方法在已有事务中使用独立保存点，即使调用方关闭 GORM 的自动嵌套事务，也可以接住错误并继续外层事务。

`Store.Update` 和仓储批量事务在开启事务前处理 Provider 的 GORM scopes，按命名库、会话指定的表或模型表名选库。显式开启写事务可用 `p.TX(ctx, fn, db.WithMaster())`。使用命名写库时，先取 `route := p.DB(ctx).Clauses(dbresolver.Use("orders"))`，再调用 `p.TX(ctx, fn, db.WithTransaction(route), db.WithMaster())`。

## 运行测试

### 在可回滚的测试中运行回调

需要测试提交后回调且希望保留回滚隔离时，先在测试中开启 GORM 事务 `tx`，再将 `db.AsCommitted(tx)` 作为 Provider 传给被测代码。该 Provider 最外层的 `TX` 成功时执行回调，回调可读到测试数据；清理时由测试调用 `tx.Rollback()`。[完整测试示例](./tx_hooks_test.go)

例如，在已建表的测试库上复用前面的 `createAndNotify`：

```go
func checkSignupNotification(t *testing.T, p db.Provider) {
	t.Helper()
	ctx := t.Context()
	tx := p.DB(ctx).Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	t.Cleanup(func() { tx.Rollback() })

	var notified uint
	user := User{Name: "林溪"}
	err := createAndNotify(ctx, db.AsCommitted(tx), &user, func(_ context.Context, id uint) error {
		notified = id
		return nil
	})
	if err != nil || user.ID == 0 || notified != user.ID {
		t.Fatalf("注册结果: id=%d, notified=%d, err=%v", user.ID, notified, err)
	}
}
```

### 运行模块测试

从仓库根目录运行以下命令会对父模块、三个子模块以及集成测试模块逐个执行 `go vet` 和带竞态检测的测试。

```sh
GOWORK=off bash scripts/test-modules.sh components/db -count=1
```

MySQL 和 PostgreSQL 用例会重建测试表。用仓库提供的 Compose 配置启动专用测试库，按文件开头的命令设置 `GALA_DB_MYSQL_DSN` 和 `GALA_DB_POSTGRES_DSN` 后，再运行上述测试。缺少某个 DSN 时，测试会跳过对应数据库。[测试库配置](./integration/docker-compose.yml) · [跨数据库写入与分页用例](./integration/store_write_test.go)

设置好两个 DSN 后，从仓库根目录运行以下命令，可在两个数据库上单独复跑零值更新、批量插入与补丁回滚，以及用户和注册事件的跨表事务。每个用例都通过另一个连接池读回已提交的数据。[写入回归用例](./integration/store_write_regression_test.go)

```sh
(cd components/db/integration && GOWORK=off go test -race -count=1 -v -run '^TestStoreWriteRegressions$' .)
```

### 复现 JSON 列的边界问题

配置好专用测试库后，在仓库根目录重复运行订单、批量导入、连接复用和原子更新场景。保留失败输出中的 `-test.shuffle` 种子，复跑时用 `-shuffle=<种子>` 还原用例顺序。

```sh
go test -race -shuffle=on -count=30 -run '^Test(JSON|StoreJSON)' ./components/db/integration
go test -run '^$' -fuzz '^FuzzValueReuse$' -fuzztime=1m ./pkg/sqljson
go test -run '^$' -fuzz '^FuzzRawScan$' -fuzztime=1m ./pkg/sqljson
```

反馈业务问题时，请提供 Go 和数据库版本、列类型、字段声明、调用入口及脱敏后的最小输入。若只在复用对象时出错，请同时附上前一次输入和两次读回的 `Valid`、`V` 预期值与实际值。
