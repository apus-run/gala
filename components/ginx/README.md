# ginx

`ginx` 是面向 Gin 的轻量级 Web 扩展组件：根包提供统一的 `Context` 增强、处理器包装（`W`/`B`/`WC`/`BC`）、静态资源与反向代理辅助；常用中间件按独立 Go module 拆分在 `middlewares/` 下，按需引入、不强绑定业务框架。

## 目录结构

```text
components/ginx/
├── context.go          # Context 增强：取参、分页、响应、下载、元信息
├── wrapper.go          # Handle / ProxyHandle / gin.Context 传递辅助
├── wrapper_func.go     # W / B / WC / BC 业务处理器包装与状态码映射
├── static.go           # SetupStaticAssets / SetupEmbedAssets
├── types.go            # Result 信封、CodeOK/CodeErr、Options
├── middlewares/        # 独立中间件子模块（按需引入）
└── examples/           # 可运行示例与单测
```

## 快速开始

```bash
go get github.com/apus-run/gala/components/ginx
```

```go
package main

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/apus-run/gala/components/ginx"
)

type CreateUserReq struct {
	Name string `json:"name" binding:"required"`
}

func main() {
	r := gin.New()

	// B[Req] 自动绑定并校验请求体；校验失败返回 400 且不泄露底层 validator 细节
	r.POST("/users", ginx.B(func(ctx *ginx.Context, req CreateUserReq) (ginx.Result, error) {
		return ginx.Result{
			Code: ginx.CodeOK,
			Msg:  "ok",
			Data: gin.H{"name": req.Name},
		}, nil
	}))

	// Handle 直接使用增强后的 *ginx.Context
	r.GET("/users", ginx.Handle(func(ctx *ginx.Context) {
		page, pageSize, offset := ctx.Pagination(20, 100)
		ctx.Success(gin.H{
			"page":      page,
			"page_size": pageSize,
			"offset":    offset,
		})
	}))

	// 绕过 Result 信封直接返回自定义 JSON
	r.GET("/healthz", ginx.Handle(func(ctx *ginx.Context) {
		ctx.RawJSON(http.StatusOK, gin.H{"status": "ok"})
	}))

	_ = r.Run(":8080")
}
```

## 处理器包装（`W` / `B` / `WC` / `BC`）

| 函数 | 签名 | 说明 |
| :--- | :--- | :--- |
| `W` | `func(ctx *Context) (Result, error)` | 无参包装；按 `HTTPStatus() int` 接口映射错误状态码 |
| `B[Req]` | `func(ctx *Context, req Req) (Result, error)` | 先 `ShouldBind(&req)`，失败返回 `400`（超限 `MaxBytesError` 返回 `413`） |
| `WC` | `func(*gin.Context, func() jwt.Claims) (Result, error)` | 从 `SetClaims` 读取 claims，缺失时中止并返回 `401` |
| `BC[Req]` | `func(*gin.Context, Req, func() jwt.Claims) (Result, error)` | `B` 与 `WC` 的组合 |

错误与哨兵行为：
*   返回 `ginx.ErrNoResponse`：跳过写响应（例如已通过 `sse.NewWriter(ctx.Writer)` 开始写流）。
*   返回 `ginx.ErrUnauthorized`：中止并返回 `401`。
*   返回其他 `error`：若实现 `HTTPStatus() int` 则采用该状态码，否则默认 `500`；若业务函数返回零值 `Result{}`，自动补齐 `Code` 为 HTTP 状态码、`Msg` 为标准状态文案，不会写出 `code: 0`。

## `Context` 常用方法

### 请求取参与上下文

| 方法 | 说明 |
| :--- | :--- |
| `Param(key)` / `Query(key)` / `HeaderValue(key)` / `Cookie(key)` | 返回 `value.AnyValue`，支持 `AsInt()`、`StringOrDefault()` 等类型转换（`HeaderValue` 不遮蔽原生 `gin.Context.Header`） |
| `Pagination(defaultSize, maxSize)` | 解析 `page` 与 `page_size`，自动兜底默认值并钳制上限，返回 `(page, pageSize, offset)` |
| `GetContext()` / `WithContext(c)` | 读取或安全替换 `ctx.Request` 携带的 `context.Context` |
| `GetRequestId()` / `SetRequestId(id)` | 依次从 `REQUEST_ID`、`middlewares/requstid` 的 `request_id` 键和 `X-Request-ID` 请求头读取 |
| `GetClientLocale()` | 从 `Accept-Language` 提取首选语言标签（如 `zh-CN,zh;q=0.9` -> `zh-CN`） |
| `GetClientTimezoneOffset()` | 解析 `X-Timezone-Offset`（分钟）并校验 `[-720, 840]` 合法范围 |
| `BytesWritten()` | 返回已写出字节数（未写出时返回 `0`，不会透出 gin 的 `-1`） |

### 响应与传输

| 方法 | 说明 |
| :--- | :--- |
| `JSON(httpStatus, resp Result)` | 写出 `Result` 信封；若 `resp.Data` 为 `error` 自动置 `nil` 防止泄露 |
| `JSONOK(msg, data)` / `Success(data...)` | 写出 `CodeOK (0)` 成功响应，无数据时统一输出 `"data": null` |
| `JSONE(code, msg, data)` | 写出失败业务码响应（误传 `CodeOK` 自动兜底为 `CodeErr`），`error` 置 `nil` |
| `RawJSON(httpStatus, obj)` | 不套 `Result` 信封，直接写出任意 JSON（健康检查、OAuth、第三方回调） |
| `Download(filename, contentType, data)` | 内存字节附件下载，自动做 RFC 5987 UTF-8 文件名编码并附带 `nosniff` |

升级时，原来调用 `ctx.EventStream()` 的代码需导入 `github.com/apus-run/gala/components/sse`，改用 `sw, err := sse.NewWriter(ctx.Writer)`。建流成功后用 `sw.Send` 写事件，在 `ginx.W` 中返回 `ginx.ErrNoResponse` 结束响应。[完整示例](examples/sse/sse.go)

## 静态资源与反向代理

*   `SetupStaticAssets(rg, dir)`：遍历目录（兼容尾斜杠），将顶层子目录注册为静态路由、根目录 `index.html` 注册为 `/`。
*   `SetupEmbedAssets(rg, fs, relativePaths...)`：为 `embed.FS` 等 `http.FileSystem` 注册 `GET`/`HEAD` 静态路由。
*   `ProxyHandle(fn)`：将返回 `*httputil.ReverseProxy` 的函数转为 `gin.HandlerFunc`，失败时返回 `502` 不泄露内部错误。

## 中间件子模块一览

所有中间件均为独立 Go module，可单独 `go get` 引入，完整用法见 `examples/`：

| 分类 | 子模块 | 说明 | 示例 |
| :--- | :--- | :--- | :--- |
| 安全与鉴权 | `middlewares/auth` | 基于 `components/authn` 的认证中间件 | [examples/auth](examples/auth) |
| | `middlewares/casbin` | 基于 Casbin 的 RBAC/ABAC 权限拦截 | [examples/casbin](examples/casbin) |
| | `middlewares/cors` | 跨域头与预检请求处理 | [examples/cors](examples/cors) |
| | `middlewares/helmet` / `middlewares/secure` | HTTP 安全响应头治理 | [examples/helmet](examples/helmet) / [examples/secure](examples/secure) |
| | `middlewares/crawlerdetect` | 搜索引擎爬虫反向 DNS 校验 | [examples/crawlerdetect](examples/crawlerdetect) |
| 可观测性 | `middlewares/requstid` | 注入并透传 `X-Request-ID` | [examples/requstid](examples/requstid) |
| | `middlewares/accesslog` | 结构化访问日志（可选记录请求/响应体） | [examples/accesslog](examples/accesslog) |
| | `middlewares/cost` | 单请求耗时统计 | [examples/cost](examples/cost) |
| | `middlewares/metrics` | Prometheus 指标采集 | [examples/metrics](examples/metrics) |
| | `middlewares/tracing` | OpenTelemetry 链路追踪 | [examples/tracing](examples/tracing) |
| 流量与容错 | `middlewares/recovery` | Panic 恢复与断管过滤 | [examples/recovery](examples/recovery) |
| | `middlewares/timeout` | 请求级 context 超时与 `504` 响应 | [examples/timeout](examples/timeout) |
| | `middlewares/bodylimit` | 请求体大小限制 | — |
| | `middlewares/activelimit/locallimit` | 单机并发在途请求数限制 | [examples/locallimit](examples/locallimit) |
| | `middlewares/activelimit/redislimit` | 基于 Redis 的分布式活跃限流 | [examples/redislimit](examples/redislimit) |
| | `middlewares/activelimit/ratelimit` | 令牌桶/滑动窗口速率限制 | [examples/ratelimit](examples/ratelimit) |
| | `middlewares/circuitbreaker` | 熔断器与健康检查端点 | [examples/circuitbreaker](examples/circuitbreaker) |
| 事件流 | `middlewares/sse` | 管理连接、心跳与写入期限 | [中间件示例](middlewares/sse/builder.go) |
| 错误与传输 | `middlewares/error` | 结合 `pkg/errcode` 输出 RFC 9457 `problem+json` | [examples/error](examples/error) |
| | `middlewares/gzip` | 响应 Gzip 压缩 | [examples/gzip](examples/gzip) |
| | `middlewares/static` | 静态文件托管中间件 | [examples/static](examples/static) |

## 认证、Cookie 与 Session 方案选型

| 场景 | 推荐组合 | 示例与文档 |
| :--- | :--- | :--- |
| Cookie + 无状态 JWT（免查存储、带 XSRF 防护） | `ginx` + `components/token.JwtManager` | [examples/cookie](examples/cookie) |
| Cookie + 服务端 Session + JWT 双令牌轮换（可即时吊销、双端兼容） | `ginx` + `middlewares/auth` + `components/authn.SessionAuth` + `authn.CookieCarrier` | [examples/session](examples/session) |
| 纯 Bearer Token 最小认证中间件 | `middlewares/auth` + `components/authn` | [examples/auth](examples/auth) |

Session 示例中，浏览器通过 `POST /login` 和 `POST /refresh` 接收 HttpOnly Cookie。Bearer 客户端通过 `POST /api/login` 取得令牌对，再用 `Authorization: Bearer <refresh_token>` 调用 `POST /api/refresh` 完成轮换。

## 推荐中间件顺序与综合示例

*   根包 `Context` 与 `W`/`B` 用法：[examples/context](examples/context)
*   Cookie + 无状态 JWT：[examples/cookie](examples/cookie)
*   Cookie + Session + JWT 双令牌轮换（生产推荐）：[examples/session](examples/session)
*   完整生产级中间件链与挂载顺序：[examples/server](examples/server)
*   SSE 事件流推送：[examples/sse](examples/sse)

## 测试

在仓库根目录运行全部 `ginx` 模块（含所有中间件和示例）的 `go vet` 与 `-race` 单测：

```bash
make test-ginx
```
