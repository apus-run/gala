# 版本管理

## v0.21.1 更新说明

本批次发布 Gala 根模块与 `components/luo`。

- Gala 将服务启动、注册、任务管理和停机协调提取至独立的生命周期实现，保留现有公开接口和启停顺序。传输服务启动时的监听操作使用调用方上下文。
- Luo 修复 `HandleRoot` 和 `HandleRootFunc` 在空基础路径或 `/` 下误匹配子路径的问题。需要兜底路由的调用方可以通过 `Handle("/")` 注册。
- golangci-lint 配置迁移到 v2.15.0，并修复根模块 lint 检查发现的问题。

## v0.21.0 升级说明

本批次发布根模块及 43 个子模块。除 `plugins/transport/mcp` 使用 `v0.21.1` 外，其余均为 `v0.21.0`。整仓开发和测试使用 Go 1.27.5。

- 新增 [Webhooks](components/webhooks/README.md) 及其数据库、MQ、Redis 适配器，新增 [WASM](components/wasm/README.md) 和 [出站请求防护](pkg/ssrf/README.md)。[MCP](plugins/transport/mcp/README.md) 支持工具级鉴权，[crypt](pkg/crypt/README.md) 支持附加认证数据和按作用域派生密钥。
- [RDB 脚本](components/rdb/script/DESIGN.md) 随 `components/rdb` 发布。[rmap](components/rmap/README.md) 的写入只发送一次。收到 `script.ErrNoScript` 时先核对业务状态，补载仅供后续请求使用。追踪 Hook 若包装了驱动错误，自动补载会跳过。
- [DB](components/db/README.md) 只在进入事务回调前重试 SQLite 外层事务的忙锁错误。`components/db/repo` 和 `components/db/integration` 依赖同批发布的 `components/db` 和 `components/retry`。

**测试代码的兼容性变更**

下列测试辅助包已移除。使用这些包的项目应先将所需的测试辅助函数移入自己的 `_test.go`，再升级对应模块。路径均相对于 `github.com/apus-run/gala/`。

- `registry/registrytest`、`components/rdb/rdbtest`、`components/authn/store/storetest`、`components/workflows/storetest`
- `components/fileserver/fileservertest`、`components/mail/mailtest`、`components/observe/metrics/metricstest`、`components/observe/tracing/tracingtest`

## 标签

```
根模块:  v0.18.0
子模块:  components/db/v0.18.0
```

## 发布

```bash
./scripts/release.sh v0.18.0 --yes
```

## 使用

```bash
go get github.com/apus-run/gala/components/db@v0.18.0
```

## 基础模块迁移（候选版本 v0.20.0）

以下路径均以 `github.com/apus-run/gala/` 开头。升级时同步修改业务代码和测试中的导入路径。使用 Go 1.27 或更高版本。

| 原路径 | 新模块 | 使用场景 |
| --- | --- | --- |
| `pkg/lang/types` 中的 JSON 类型、`pkg/lang/sqlutils.JSONColumn` | `pkg/sqljson` | JSON 列、可空值和原始文档 |
| `pkg/lang/numeric` | `pkg/numeric` | 精确十进制计算 |
| `pkg/lang/number` | `pkg/number` | 格式化数字和金额，依赖 `pkg/numeric` |
| `pkg/lang/date` | `pkg/date` | 日历日期、时间戳和相对时间 |
| `pkg/lang/safego` | `pkg/safego` | goroutine、panic 恢复和有界任务池 |
| `pkg/lang/optional` | `pkg/optional` | `optional.Value[T]` 统一表示可选值和可空 SQL 标量，`optional.PatchField[T]` 记录字段是否传入 |
| `pkg/lang/result` | `pkg/result` | 结果组合，`R.Option()` 返回 `optional.Value[T]` |

从已发布的旧版迁移时，`types.DateTime` 改用 `date.DateTime`，`sqlutil.JSONColumn[T]` 改用 `sqljson.Value[T]`，读取字段由 `Val` 改为 `V`。原 `JsonArray`、`JsonMap`、`KV` 和 `JsonRaw` 分别使用 `sqljson.Array[T]`、`sqljson.Map[any]`、`sqljson.Map[any]` 和 `sqljson.Raw`。[存储格式和空值约定](components/db/README.md#读写-json-列)

### 存量数据

1. 先抽查旧表的 SQL NULL、空文本和非法 JSON。旧的数组和对象列可能将空值视为空集合，新版可空列用指针或 `sqljson.Value`。按业务含义将空文本修正为合法 JSON 或 SQL NULL，保留原始备份。
2. 旧 `JsonArray[byte]` 可能写入 Base64 字符串，例如 `"AQI="`。`sqljson.Array[byte].Scan` 同时接受旧字符串和数字数组，写回时统一为 `[1,2]`。先更新读取端，再开启新写入。涉及数组路径查询时，先用 `Scan` 读取旧行，经 `Value` 分批回写并核对。嵌套文档中的 Base64 字段需在迁移时单独转换。
3. `date.ParseDateTime` 和 `DateTime.Scan` 对非法日期返回错误。文本仅接受 `date.DefaultDateLayout`、RFC3339、`time.DateTime` 和 `time.DateOnly`。无时区的时间按 UTC 解析。请先转换使用时区缩写或其他格式的旧文本。空字符串和 nil 仍表示零值。

`pkg/lang` 保留集合操作、转换和小型辅助包。`maputils`、`sliceutils`、`conv` 的公开返回值使用新模块的类型。查找结果使用 `optional.Value[T]`，可失败的转换使用 `result.R[T]`。`timeutils` 保留秒精度时间运算，`TimeToOffset` 按给定时刻和地点计算偏移，同名时区缩写也能区分。`diff` 与 `field` 共同维护差异路径，继续随 `pkg/lang` 发布。

### 调用行为

- `safego.Run` 和 `RunE` 在开发与 release 构建中都返回错误。`NewPool` 返回 `*safego.Pool`。原来声明为 `IPool` 的字段可改用该指针或调用方自己的小接口。零值池串行执行。任务池等待已启动的任务结束，运行期间新增任务进入下一批。并发执行同一个池会返回错误。`Exec` 遇错停止派发，`ExecAll` 继续执行并返回首个错误。
- `opt.Optional[T]` 和 `of.O[T]` 合并为 `optional.Value[T]`。导入 `pkg/optional` 后，用 `optional.New(v)` 构造有效值，`optional.Value[T]{}` 表示缺失，`optional.FromPtr(p)` 转换指针。用 `Valid` 或 `Get()` 判断是否存在。`Ptr()` 返回指向值副本的指针。原 `GetMap`、`PtrMap` 改用 `optional.Map(v, f).Get()`、`optional.Map(v, f).Ptr()`。需要保留有效零值时使用 `json:",omitzero"`。
- 可选值的文本接口以空文本和 `null` 表示缺失。有效值编码为这两种文本时会返回错误，避免往返后丢失状态。需要保留这两种字符串时使用 JSON 或 SQL 标量。JSON 请求中的 `PatchField`、`Value` 和 `result.R` 都继承外层的 v2 编解码选项。
- `repo.NewGormRepository[T](p)` 改为 `repo.New[T](p)`，返回 `(*repo.Repository[T], error)`。查询和分页分别返回 `*repo.Query[T]` 和 `*repo.PaginatedResult[T]`。旧接口的使用方可以在业务包中声明仅包含实际调用方法的小接口。
- `WhereExpr` 以 AND 追加一组带括号的条件。即使 `clause.Or` 只有一项，也不会与前一个条件做 OR。传入 nil 时，执行查询或写操作会收到 `gorm.ErrInvalidData`。需要顶层 OR 时使用 `OrWhere`。
- 新模块使用 `encoding/json/v2`。结果类型保留显式的零值和空字符串。`sqljson.Value[T].Scan` 遇到 SQL NULL 时清空状态，扫描失败保留上次有效值。
- `conv.DebugJsonToStr` 和 `diff.ObjectDiff` 使用 JSON v2 并固定 map 键顺序。普通 nil 切片和 map 按 v2 默认值显示为空集合。`value.AnyValue.JSONScan` 保留大小写兼容，重复 JSON 键会返回错误。
- `timeutils.StopTimer` 支持重复停止和停止已到期的计时器。`Date.AdvanceDay` 跳过缺少目标日的月份，跨月后从零时开始。目标日超出 1 至 31 时保持原值。
- `must.ShouldErr` 在 `release` 构建中返回首个原始错误，支持 `errors.Is` 和 `errors.As`。开发构建沿用原有行为，捕获首次 panic 后仍会在 5 秒后触发独立的 panic。
- `diff.ObjectReflectDiff` 对循环引用仅报告是否相等，不展开完整差异路径。`ptr.IsNull[any](nil)` 返回 true，空 `value.AnyValue` 的 `AsString` 返回错误。
- `components/mq/rmq` 只使用 Apache 官方 v2 正式版，目前为 `v2.1.2`。该版本在真实 broker 下仍有消费队列数据竞争，暂停此模块的生产发布。待上游发布修复版本后，升级并通过[真实 broker 竞态验收](components/mq/README.md#rocketmq)再纳入发布清单。

### 验收和发布顺序

在仓库根目录运行 `make test-lang`，逐模块执行 `go vet` 和带竞态检测的测试。仓库内的相对路径 `replace` 用于联调，外部项目按 `require` 中的版本解析依赖。发布前确认候选版本一致，先发布依赖模块，或用以下命令预演同批打标。

```sh
bash scripts/release.sh v0.20.0 --dry-run \
  -m pkg/sqljson -m pkg/numeric -m pkg/safego -m pkg/date -m pkg/optional \
  -m pkg/number -m pkg/result -m pkg/lang \
  -m components/mq -m components/mq/nsq -m components/rmap \
  -m components/db -m components/db/repo -m components/sqlx
```

`jsonexpr` 随 `components/db` 发布。单独发布时，先发布 `pkg/sqljson`，再发布 `components/db` 和 `components/db/repo`。用外部项目关闭工作区并去掉本地替换，验证 JSON 条件读写、`WhereExpr` 和 sqlx 单列绑定。仍使用旧版 RocketMQ 适配器且依赖 `pkg/lang/safego` 的服务暂缓升级 `pkg/lang`。混用不同批次的模块时，旧版 MQ 注册表或 RMap 也可能导入已迁出的 `safego`。升级 `pkg/lang` 的项目应同步升级使用到的这些组件，再执行 `go mod tidy`。

## 从 Gala v0.19.0 升级到 v0.19.1

`gala.RequestMetadata` 的值类型由 `string` 改为 `[]string`。批量写入示例为 `gala.WithRequestMetadata(ctx, gala.RequestMetadata{"tenant": {"one"}})`，单键写入改用 `gala.WithRequestMetadataValues(ctx, "tenant", "one")`。

`RequestMetadataKey` 和 `WithRequestMetadataValue` 已移除。读取完整快照请用 `RequestMetadataFromContext`，更新部分键用 `WithRequestMetadata`。若原先用 `RequestMetadataKey.NewContext` 替换全部元数据，请先用 `WithoutRequestMetadata` 移除旧键，再写入新值。v0.19.0 的多值入口 `RequestMetadataLists` 和 `WithRequestMetadataLists` 可继续使用。

---

**核心**: 明确指定版本，避免伪版本 v0.0.0-xxx
