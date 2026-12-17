# Gala RDB Lua 脚本扩展设计与评估

Go 1.27 · go-redis v9.23.0

**单份固定脚本可直接使用 [`rdb.NewScript`](../rdb.go)。** 需要管理一组脚本、限制源码大小或选择性预热时，按需导入 [`github.com/apus-run/gala/components/rdb/script`](script.go)。

[加载与覆盖](#加载与覆盖) · [发布与回退](#发布与回退) · [执行与重试](#执行与重试) · [验证与复现](#验证与复现)

在 `components/rdb` 下运行 `go run ./examples`，体验[唤醒队列的暂停与回退、库存预扣与订单重试](../examples/README.md)。默认使用进程内 Redis，无需外部服务。

## 加载与覆盖

`rdb/script` 依赖父包及其已有的 go-redis 驱动。沿用 [`Provider`](../types.go)、连接和脚本别名，核心包不感知脚本集合、发布状态或重试策略。

| 操作 | 用法 |
| --- | --- |
| 保留直接 `EVAL` 的调用方式 | `sources, err := script.ReadFS(files, push, pop)`，成功后用 `client.Eval(ctx, sources[push], keys, args...)` |
| 读取业务包嵌入的文件 | `base, err := script.LoadFS(files, push, pop)` |
| 读取已验签的内存快照 | `patch, err := script.LoadMap(verified)`，按名称顺序校验 |
| 生成新集合 | `final, err := base.Override(patch)` |
| 预热指定脚本或全部脚本 | `final.Preload(ctx, node, []string{push})` 或 `final.Preload(ctx, node, final.Names())` |
| 取得独立的执行句柄 | `sc, ok := final.Lookup(push)`，装配时检查 `ok`，请求间复用 |

包级函数采用默认限制。用 `script.Limits{MaxScriptBytes: 32 << 10}.LoadFS(files, push, pop)` 可单独收紧大小限制。零值取默认值，负值非法，允许恰好达限。

| 限制 | 默认值 | 计量范围 |
| --- | ---: | --- |
| `MaxScripts` | 128 | 文件清单、内存映射或预热清单的项数 |
| `MaxScriptBytes` | 256 KiB | 单份原始源码。为多读 1 字节判断越界，拒绝 `math.MaxInt64` |
| `MaxTotalBytes` | 4 MiB | 集合全部源码，按名称分别计量，包含保留的默认脚本 |

- **输入。** 只接受可信、非空的只读快照。应用先核验来源、签名、版本和名称白名单。文件按 `.lua` 相对路径精确读取，拒绝重复、反斜杠、空白源码及可识别的符号链接。[`fs.Lstat`](https://pkg.go.dev/io/fs#Lstat) 可能退化为 `Stat`，检查和打开之间文件仍可能变化。加载时禁止并发改写输入。
- **覆盖。** `Override` 只替换已有名称，按基础集合的限制重新计量。空补丁返回 `fs.ErrInvalid`，未知名称返回 `fs.ErrNotExist`，超限返回 `script.ErrLimit`。基础集合始终可用。文件按剩余额度限读，map 中的名称和源码均[独立复制](https://pkg.go.dev/strings#Clone)。名称、输入和旧版本的内存另计。
- **预热。** 传入直连的 `*rdb.Client` 和显式 `[]string`。先校验项数、重复和缺失，再按名称逐个 `SCRIPT LOAD`。空集合、`nil` 或空清单均拒绝。预热直接校验返回值，避免调用会修改句柄的 [`Script.Load`](https://github.com/redis/go-redis/blob/v9.23.0/script.go#L61-L68)。摘要为空或不符返回 `script.ErrDigest`，首错即停。命令错误与超时或取消并存时用 `errors.Join` 保留两者。
- **摘要。** SHA-1 仅校对 Redis 回执。启用[严格 FIPS 模式](https://pkg.go.dev/crypto/fips140#Enforced) 时，`LoadFS` 和 `LoadMap` 返回 `errors.ErrUnsupported`，`Lookup` 返回 `nil, false`。`ReadFS` 按默认预算校验文件，不计算摘要。返回的 map 包含完整源码，应用应只读使用，禁止写入日志。

### 仓库中的接入方式

脚本随各自组件嵌入，加载和绑定只在本地进行。只有 `rmap` 使用 `Preload`。Webhooks 使用短脚本源码，运行账户需要 `EVAL` 权限。

| 批次 | 组件与脚本数 | 方式 |
| --- | --- | --- |
| 一 | [rmap](../../rmap/scripts.go) 11 | `LoadFS`，加入与重连时校验每份预热回执，写入仍用 `EvalSha` |
| 一 | [authz](../../authz/adapter/redis/scripts.go) 4、[mq/rds](../../mq/rds/scripts.go) 4 | 策略操作复用 `Run` 句柄，消息操作用 `ReadFS` 和 `Eval` |
| 二 | [dlock](../../dlock/redis/redis.go) 3、[idgen](../../idgen/redis_gen/redis_gen.go) 2 | `ReadFS` 和 `Eval`，不依赖本地 SHA-1 |
| 二 | [workflows](../../workflows/contrib/redisnotifier/notifier.go) 2、[webhooks](../../webhooks/provider/rdb/provider.go) 2、[registry](../../../plugins/registry/redis/redis.go) 2 | Webhooks 使用 `ReadFS` 和 `Eval`。工作流和注册中心复用 `Run` 句柄，注册中心拼接过期清理片段后调用 `LoadMap` |
| 三 | layercache 5、ginx/redislimit 2、authn 1、ratelimit 1 | 保留命令级禁重试、最小 `Eval` 接口及两个单脚本调用 |

### 跨模块发布

本批次依赖 `github.com/apus-run/gala/components/rdb v0.21.0`。先发布 RDB，再发布依赖方。仓库开发时用本地 `replace` 联调，[下游模块会忽略这些替换](https://go.dev/ref/mod#go-mod-file-replace)。发布 RDB 及其他前置依赖后，在仓库根目录执行以下检查。每次新建一个消费模块，只替换待测组件自身，让 Go 按组件声明的版本解析 RDB。

```bash
(
  set -eu
  export GOWORK=off
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  for pkg in components/rmap components/authz/adapter/redis components/mq/rds \
    components/dlock/redis components/workflows/contrib/redisnotifier \
    components/webhooks/provider/rdb plugins/registry/redis components/idgen/redis_gen; do
    mod=$(dirname "$(cd "$pkg" && go env GOMOD)")
    name=$(cd "$mod" && go list -m)
    (
      cd "$(mktemp -d "$tmp/consumer.XXXXXXXX")"
      go mod init example.org/consumer
      go mod edit -require="$name@v0.0.0" -replace="$name=$mod"
      go build -mod=mod "github.com/apus-run/gala/$pkg"
      test "$(go list -m -f '{{.Version}}' github.com/apus-run/gala/components/rdb)" = v0.21.0
      echo "OK $pkg"
    )
  done
)
```

## 发布与回退

[发布示例](rollout_test.go) 中的 `publisher` 仅在应用侧使用，按指针复用。`install` 只接收完整、非空、已核验的版本。[Webhooks 队列](../../webhooks/provider/rdb/provider.go) 使用随包嵌入的固定脚本。下面演示应用需要动态覆盖时的接法，`files` 是业务包的 `embed.FS`，`nodes` 包含一个独立校验端和至少一个执行节点。

```go
const push, pop = "lua/enqueue.lua", "lua/dequeue.lua"
base, err := script.LoadFS(files, push, pop)
if err != nil {
	return err
}
p := &publisher{validatorID: trustedID, nodes: nodes}
if err := p.install(ctx, base); err != nil {
	return err
}
```

| 操作 | 发布的集合 |
| --- | --- |
| 首次安装或恢复默认值 | `p.install(ctx, base)` |
| 更新配置 | 依次调用 `LoadMap` 和 `base.Override`，每步检查错误，成功后调用 `p.install(ctx, final)` |
| 回退 | `p.install(ctx, previous)`，显式传入应用保留的可信历史集合 |

每次从 `base` 生成候选版本。补丁中省略的名称恢复默认值，增量事件先合成完整的覆盖快照。加载失败立即返回，`nil` 和零值集合均无法触发回退。

1. **检查。** 同一 `publisher` 在发布期间拒绝其他发布请求，返回 `errBusy`。确认必需脚本齐全，写入前用 [`INFO server`](https://redis.io/docs/latest/commands/info/) 核对所有实例。拒绝缺失或重复的 `run_id`。通过部署系统独立提供的 `trustedID` 定位校验端，节点顺序任意。找不到校验端即停止。
2. **预热。** 在独立、同版本的校验端加载全部候选脚本，包括冷脚本。校验通过后，在每个执行节点预热 `push` 和 `pop`，覆盖入队和持续轮询出队两条路径。检查和预热共用 2 秒预算，所有回执都必须通过。
3. **切换。** 再次检查上下文，原子替换整组句柄。请求只读一次 `v := p.active.Load()`，空值表示未就绪。失败保留原版本和已写入的缓存。发布结束后可立即修正或回退。回退同样需要校验和预热，只影响后续请求，已经发生的业务写入仍然有效。

部署系统负责认证端点、核对完整的执行节点清单、版本顺序、限频和容量监控。`run_id` 仅识别当前 Redis 进程，不能证明角色。不得从待校验列表的第一项生成 `trustedID`。使用稳定直连地址，校验端重启后重新核验并更新身份。发布器存续期间保持节点配置只读。

## 执行与重试

**非幂等写入在发送前选择执行方式。** [`NoRetry`](noretry.go) 对 `Eval`、`EvalSha` 禁止传输重试和发送后的缓存回退，保留原生参数编码、键路由和 Hook，不修改共享配置。`EvalRO`、`EvalShaRO`、`ScriptLoad` 和 `ScriptExists` 沿用客户端的重试策略。

- 有源码和 `EVAL` 权限时使用 `sc.Eval(ctx, script.NoRetry(client), keys, args...)`。[Webhooks](../../webhooks/provider/rdb/provider.go) 通过 `ReadFS` 读取两个短脚本，入队和领取各直接发送一次 `EVAL`。
- 只允许 `EVALSHA` 时，部署端先预热，然后调用 `sc.EvalSha(ctx, script.NoRetry(client), keys, args...)`。[rmap](../../rmap/map.go) 在加入和重连时预热。只有未取得结果、上下文仍有效且命令直接返回 `err == script.ErrNoScript` 时，才为后续请求补载当前脚本一次。当前写入返回原错误，补载失败时同时返回补载错误，绝不重放当前操作。

| 客户端 | 使用要求 |
| --- | --- |
| go-redis 原生 `Client`、`Ring`、`Conn`、`Tx` | 直接传入。Hook 必须同步执行且不能自行重试 |
| Redis Cluster | 每个客户端使用独立的 `ClusterOptions{MaxRedirects: -1}`。`0` 会启用默认重定向，单设 `MaxRetries: -1` 无法关闭重定向 |
| Sentinel 返回的 `*redis.ClusterClient` | 创建时设置 `MaxRetries: -1`。go-redis v9.23.0 [由此字段设置重定向次数](https://github.com/redis/go-redis/blob/v9.23.0/sentinel.go#L317-L331)。这包括 `NewUniversalClient` 设置 `MasterName` 并启用 `IsClusterMode`、`RouteByLatency` 或 `RouteRandomly` 的场景 |
| 自定义包装器、Pipeline、AutoPipeliner、空客户端和启用重定向的集群 | 所有脚本方法在发送和入队前返回 `errors.ErrUnsupported` |

go-redis 在检查命令的禁重试标志前处理 [`READONLY`、`MOVED` 和 `ASK`](https://github.com/redis/go-redis/blob/v9.23.0/osscluster.go#L1546-L1586)。关闭自动重定向后，迁移中的请求可能直接返回错误。构造函数会原地修改并保留配置指针，禁止复用该指针构造其他客户端或并发修改配置。`NoRetry` 每次调用都检查实际重定向次数，避免旧句柄在配置变化后重放脚本。

**所有 Redis Hook 都必须在返回前检查具体指针。** 成功时显式返回 `nil`，失败时返回有效错误。把 `(*net.OpError)(nil)` 转为 `error` 或交给 `errors.Join` 后，接口值仍然非空。若执行结果未知，应返回有效错误并核对业务状态。

`NoRetry` 只能检查到达外层的最终错误。go-redis 在[连接初始化及 HELLO 握手](https://github.com/redis/go-redis/blob/v9.23.0/redis.go#L1027-L1030)、[Cluster 节点路由](https://github.com/redis/go-redis/blob/v9.23.0/osscluster.go#L1535-L1546)和 [Ring 分片路由](https://github.com/redis/go-redis/blob/v9.23.0/ring.go#L870-L872)期间会先检查内部错误。此时带类型的空指针可能导致驱动 panic，即使是普通直连客户端也可能在握手时出错。Gala 不会改写 Hook 或接管驱动内部的 panic。参见 [Hook 边界测试](noretry_test.go)。

应用在调用前完成鉴权和键名转换，避免自动解包跳过外层策略。[Webhooks](../../webhooks/provider/rdb/provider_test.go) 直接传入带租户前缀的队列键。

**迁移使用 `Run` 的代码时注意冷缓存行为。** 主脚本可能已经写入并返回 `nil`，随后 Hook 的另一条命令才报告 `NOSCRIPT`。写入后的标准 `redis.ErrNoScript` 映射为 `script.ErrNoScript`，表示执行结果未知。普通 SHA 和服务端 SHA 都不会因此重放写入。

- `errors.Is(err, script.ErrNoScript)` 仅用于诊断。即使包装层只有普通 `%w` 或 `errors.Join(err, nil)`，`rmap` 也不会自动补载。需要自动补载时，追踪 Hook 应原样返回驱动错误。若包装不可避免，缓存失效后需要主动预热或重新加入。
- 每次检查只解包一次。有效的只读和缓存命令错误原样返回，写入错误保留业务和网络类型并屏蔽回退信号。带类型的空指针会被替换，错误树的其他原因仍可检查。

**专用业务连接在创建客户端前设置 `MaxRetries: -1`。** [go-redis 默认会重试命令](https://redis.io/docs/latest/develop/clients/go/produsage/#retries)，[设置为 0 会采用默认值](https://github.com/redis/go-redis/blob/v9.23.0/options.go#L764-L769)。

部署端和业务端在启动时分别用[示例的 `scriptOptions(addr)`](rollout_test.go) 创建配置，设置各自的凭据和 TLS 参数，再调用 [`rdb.Connect`](../rdb.go)。部署端用 [`rdb.Unwrap`](../rdb.go) 取得直连客户端并检查 `ok`。业务端取得 `Provider` 实例 `exec` 后使用 `v.enqueue.EvalSha(ctx, script.NoRetry(exec.DB(ctx)), keys, args...)`。

| 结果 | 处理 |
| --- | --- |
| `script.ErrNoScript` | 先核对业务状态，必要时恢复脚本缓存供后续请求使用。仅在业务允许重放时，才可用原生客户端的 [`Run`](https://github.com/redis/go-redis/blob/v9.23.0/script.go#L191-L199) 自动回退 |
| 写入后超时、断连或响应丢失 | 执行结果未知。先核对业务状态或通过幂等键去重，禁止盲目重发。禁用自动重试无法保证恰好执行一次 |
| [Pipeline](https://redis.io/docs/latest/develop/programmability/eval-intro/#evalsha-in-the-context-of-pipelining) | 允许 `EVAL` 时直接排入 `sc.Eval`，检查 `Exec` 和各命令结果，禁止整批重放 |

- **容量。** [`SCRIPT LOAD`](https://redis.io/docs/latest/commands/script-load/) 的历史版本可长期驻留，运行时 [`EVAL`](https://redis.io/docs/latest/commands/eval/) 也会改变缓存。监测 `number_of_cached_scripts` 和 `used_memory_scripts_eval`。不要用一次缓存查询承诺硬上限，也不要自动 `SCRIPT FLUSH`。
- **权限。** 按 [Redis ACL](https://redis.io/docs/latest/operate/oss_and_stack/management/security/acl/) 分离部署与运行账户。示例部署端使用 `PING`、`INFO` 和 `SCRIPT LOAD`。限制运行端的命令和键范围。`Set` 的 `fmt` 与 `slog` 输出只含数量。日志仅记录版本、阶段、目标别名和错误类别，避免直接输出原始句柄、命令或服务端错误。

## 验证与复现

[集合测试](script_test.go) 验证包的公开契约。[命令测试](noretry_test.go) 验证零发送、参数和路由、Hook 错误链及集群禁重试。[发布与重试测试](rollout_test.go) 使用外部测试包，节点配置、故障注入和版本切换均不进入生产构建。

| 环境 | 验证内容 |
| --- | --- |
| 本地与严格 FIPS 子进程 | 限读、边界值、快照隔离、连续覆盖、空补丁、日志脱敏及严格 FIPS 下拒绝加载 |
| miniredis | 空清单零写入、预热顺序、首错停止、独立句柄、超时错误链和并发共享。分别丢弃 `Eval`、`EvalSha` 和 Pipeline 的写入响应，调用返回错误，服务端计数均为 1 |
| 三个独立 Redis 7.4.8 进程 | 重复实例、校验端缺失或乱序、冷脚本错误、并发发布、取消与错误摘要、立即修正、回退及在途请求 |

消融复核中，恢复默认重试、提前解锁、按列表位置选择校验端、漏验冷脚本、校验前写执行节点、允许空指针发布或提前切换，均触发相应测试失败。

在模块目录执行 `GALA_RDB_REAL=1 go test -race -count=1 -v -run '^TestRedis$' ./examples`，可在临时 Redis 进程中复现[业务场景](../examples/main_test.go)以及[ACL 隔离、冷缓存恢复和丢失响应后的幂等重试](../examples/redis_test.go)。需要 `redis-server` 和 Unix 套接字支持。

发布示例仅用于稳定直连的独立节点。使用 Redis 7.4.8 单独验证了三主集群的键路由、迁槽与重放保护，以及 Sentinel 主从切换后复用原句柄。上线前仍需按部署环境验证故障转移、跨进程一致性和生产负载。

在仓库根目录用 Bash 运行。以下命令使用 RDB 模块自己的依赖。[严格 FIPS 测试](fips_test.go) 自动启动子进程，`go test -cover` 会汇总两种模式的语句覆盖率。

```bash
(
  set -euo pipefail
  cd components/rdb
  export GOWORK=off
  unset GALA_SCRIPT_TEST_DIR
  test -z "$(gofmt -l script)"
  go mod tidy -diff
  go vet -mod=readonly ./...
  go test -mod=readonly -race -cover -count=3 -timeout=90s ./...
)
```

`TestPublish` 默认跳过。安装 Redis 7.4 后，可在仓库根目录运行以下命令。三个临时进程只监听私有 Unix 套接字，关闭持久化并在测试后退出。

```bash
(
  set -euo pipefail
  cd components/rdb
  export GOWORK=off
  dir=$(mktemp -d /tmp/gala-script.XXXXXXXX)
  pids=()
  cleanup() {
    for pid in "${pids[@]}"; do
      kill "$pid" 2>/dev/null || true
      wait "$pid" 2>/dev/null || true
    done
    rm -f "$dir"/*.log
    rmdir "$dir"
  }
  trap cleanup EXIT
  for i in 0 1 2; do
    redis-server --port 0 --unixsocket "$dir/$i.sock" --unixsocketperm 700 \
      --dir "$dir" --save "" --appendonly no --daemonize no >"$dir/$i.log" 2>&1 &
    pids+=("$!")
  done
  for i in 0 1 2; do
    for j in {1..100}; do
      if [ -S "$dir/$i.sock" ]; then break; fi
      sleep 0.05
    done
    test -S "$dir/$i.sock"
  done
  GALA_SCRIPT_TEST_DIR="$dir" go test -mod=readonly -race -count=3 -run '^TestPublish$' -v -timeout=30s ./script
)
```
