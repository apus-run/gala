# observe

`github.com/apus-run/gala/components/observe/metrics` 和 `github.com/apus-run/gala/components/observe/tracing` 是独立的 Go 模块，各自只依赖标准库和 `pkg/lazy`。组件按需引入接口，应用在 `main` 里装配后端。通过 `GetMeter` 或 `GetTracer` 提前取得的句柄会跟随全局 Provider 切换。[晚绑定实现](../../pkg/lazy)

## 按需接入

**只用 metrics** 时，可以用 `metrics.SetMeterProvider(prommetric.New(reg))` 接入 Prometheus，或用 `metrics.SetMeterProvider(otelmetric.New(mp))` 接入 OTel。缓存按 `cache` 和 `result` 聚合查询次数，命中路径只需调用 `Add`。条目数在采集时读取，关闭缓存时注销回调。[缓存实现](examples/cache/cache.go)

```go
lookups := metrics.GetMeter("orders/cache").Counter("cache.lookups", metrics.WithLabels("cache", "result"))
hit := metrics.Bind(lookups, slog.String("cache", "orders"), slog.String("result", "hit"))
// 缓存命中时
hit.Add(ctx, 1)
```

需要成对记录时，可以在操作开始时用 `metrics.Snapshot` 固定当前指标。HTTP 中间件用同一个实例记录活跃请求数的 `+1` 和 `-1`，即使请求期间切换了 Provider，也由原后端扣减。[HTTP 指标](examples/http/metricshttp/metricshttp.go)

回调指标适合读取连接池、缓存等已有状态。把指标声明放在回调外，在回调内用 `Observer.Observe` 上报。如果读取状态的业务代码自带埋点，向它传递回调的 `ctx`。OTel 采集期间首次绑定的全局同步指标会异步记录到当时的 Provider，后续采集可以读到。需要同步记录时，在注册回调前用具体 Meter 创建指标，或用 `metrics.Snapshot` 取得已绑定的实例。[OTel 回归用例](adapters/otelmetric/otelmetric_test.go)

**只用 tracing** 时，在应用入口分别装配 TracerProvider 和传播器。消息示例在发布时把上下文注入消息头，单条消费时恢复父 span。批量消费另起一条 trace，通过 links 关联每条消息的发布 span。发布端也可以给 span 加入租户 ID。[消息发布与消费](examples/mq/mq.go) · [租户属性](examples/mq/tenant_test.go)

```go
tracing.SetTracerProvider(oteltrace.New(tp))
tracing.SetPropagator(oteltrace.NewPropagator(propagation.TraceContext{}))
```

**组合两种信号** 时，订单服务把 tracing 放在 HTTP 指标中间件外层，让耗时指标可以关联到请求的 span。仓储装饰器使用示例模块里的 `instrument.New` 为一次读写记录 span 和耗时。指标按操作和错误类型聚合，订单 ID 写入 span。[HTTP 装配](examples/http/main.go) · [仓储装饰器](examples/http/repo.go) · [组合实现](examples/instrument/instrument.go)

```go
mux.Handle("GET /orders/{id}", tracinghttp.Handler(metricshttp.Handler(getOrder)))
```

## 示例

四个场景共用一个 Go 模块。以下命令从 Gala 仓库根目录执行。[示例模块](examples/go.mod)

| 场景 | 可观察的行为 |
| --- | --- |
| [HTTP 订单服务](examples/http/main.go) | 首次查询读取仓储并填充缓存，再次查询命中缓存。Prometheus 暴露请求耗时和缓存计数。 |
| [缓存](examples/cache/prebind_test.go) | 切换 Provider 后，hit、miss 在新后端各预绑定一次。应用也可以[按组件 scope 静音](examples/cache/mute_test.go)。 |
| [消息队列](examples/mq/mq_test.go) | 单条消息接续发布 span，批量消息通过 links 关联上游。等待整批期间取消时，可从 `PartialBatchError.Messages` 取回已出队的消息。 |
| [gRPC](examples/grpc/grpc_test.go) | 通过本地连接验证 metadata 传播和两端的 RPC 状态码。流式用例覆盖 EOF、单次回复、取消、关闭连接和建流失败。 |

### 运行 HTTP 服务

```sh
GOWORK=off go -C components/observe/examples run ./http
```

服务预置了一笔订单。另开终端连续查询两次，两次都应得到 `{"id":"demo","amount":9.9}`。在刚启动的实例上，最后一条命令会显示 hit 和 miss 各一次。

```sh
curl -fsS http://127.0.0.1:8080/orders/demo
curl -fsS http://127.0.0.1:8080/orders/demo
curl -fsS http://127.0.0.1:8080/metrics | grep '^cache_lookups_total'
```

查询 `/orders/missing` 会返回 404，并产生一条带 trace ID 的日志。要导出 span，在启动前设置 `OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4317` 指向 OTLP/gRPC Collector。根请求采样率为 10%。

### 运行 gRPC 和其余示例

```sh
GOWORK=off go -C components/observe/examples test -count=1 -v -run '^TestUnaryClientToServer$' ./grpc
GOWORK=off go -C components/observe/examples test -count=1 ./...
```

要对 `pkg/lazy` 和 observe 各模块执行 `go vet` 和竞态检测，可运行仓库脚本。

```sh
GOWORK=off bash scripts/test-modules.sh pkg/lazy -count=1
GOWORK=off bash scripts/test-modules.sh components/observe -count=1
```

在包含 observe 各模块的 Go 工作区根目录运行以下命令，可统计核心包、适配器和示例的总语句覆盖率。

```sh
observe='github.com/apus-run/gala/components/observe/...'
profile=$(mktemp)
go test -count=1 -coverpkg="$observe" -coverprofile="$profile" "$observe"
go tool cover -func="$profile" | tail -n 1
rm "$profile"
```
