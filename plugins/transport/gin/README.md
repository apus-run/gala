# transport/gin

将 `*gin.Engine` 适配为 Gala 传输服务，实现 `server.Server`、`server.Endpointer`、`server.Readier`、`io.Closer` 与 `http.Handler` 契约。

`Server` 内嵌 `*gin.Engine`，可直接注册路由、路由组与 Gin 中间件；底层监听、就绪信号、在途请求排空、超时、TLS、Endpoint 推导及请求头元数据提取均委托给 `gala/server/http.Server`。

## 安装

```bash
go get github.com/apus-run/gala/plugins/transport/gin
```

## 适用场景

- **RESTful API / BFF 网关**：需要复用 Gin 生态（参数绑定、校验、Swagger、CORS 等），同时接入 `gala.Service` 统一生命周期、优雅停机与服务注册。
- **跨协议统一治理**：希望把鉴权、链路追踪、指标统计、租户上下文等协议无关逻辑写成一份 `gala/server/middleware.Middleware`，在 HTTP（Gin）、MQ、Asynq、Cron 之间复用。
- **已有 Gin 项目平滑迁移**：通过 `WithEngine(existingEngine)` 直接接管存量 `*gin.Engine`，零侵入获得 Gala 的启动/停机排空与服务发现能力。

## 快速开始

```go
package main

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/apus-run/gala"
	galagin "github.com/apus-run/gala/plugins/transport/gin"
	"github.com/apus-run/gala/server"
	"github.com/apus-run/gala/server/middleware"
)

func main() {
	srv := galagin.NewServer(
		galagin.WithAddress("127.0.0.1:8080"),
		galagin.WithMetadataHeaders("x-request-id"),
		galagin.WithRequestTimeout(10*time.Second),
		galagin.WithMiddlewares(auditMiddleware()),
	)
	srv.Use(gin.Recovery())

	srv.GET("/users/:id", func(c *gin.Context) {
		pattern, _ := galagin.RoutePatternFromContext(c.Request.Context())
		reqID := server.GetRequestMetadata(c.Request.Context(), "x-request-id")
		c.JSON(http.StatusOK, gin.H{
			"id":      c.Param("id"),
			"pattern": pattern,
			"req_id":  reqID,
		})
	})

	app := gala.New(gala.WithServers(srv))
	if err := app.Run(); err != nil {
		panic(err)
	}
}

func auditMiddleware() middleware.Middleware {
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			return next(ctx, req)
		}
	}
}
```

## 核心能力与进阶用法

### 1. 外层 HTTP Filter 与内层 Gala 中间件

请求处理顺序为：**Metadata 提取 → `WithFilters`（外层 HTTP 过滤）→ `WithRequestTimeout` → `WithMiddlewares`（Gala 中间件）→ Gin 路由处理器**。无论是 `Start` 监听还是测试中直接调用 `ServeHTTP`，都走完全一致的链路。

- **`WithFilters`**：工作在 `http.Handler` 层，适合 CORS 预检、压缩、限流、IP 黑名单等需要在进入 Gin 之前拦截的逻辑。
- **`WithMiddlewares`**：桥接 `gala/server/middleware.Middleware`，传入的 `req` 为 `*http.Request`；若中间件在响应写入前返回 `error`，会通过 `WithErrorEncoder` 输出错误响应（默认返回安全 500，不泄露内部错误细节）。

### 2. 低基数路由模板（用于指标与链路）

使用内置引擎时，桥接中间件会自动将命中的 Gin 路由模板（如 `"/users/:id"`）写入上下文，可通过 `RoutePatternFromContext(ctx)` 读取，避免把高基数 URL 路径直接打入 Prometheus / OTel 标签。

### 3. 接管存量 `*gin.Engine`

```go
engine := gin.New()
engine.Use(gin.Recovery())
engine.GET("/healthz", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

srv := galagin.NewServer(
	galagin.WithEngine(engine),
	galagin.WithAddress(":8080"),
	galagin.WithMiddlewares(authMiddleware),
)
```

> 注入外部引擎时，由于外部路由组在创建时可能已固化中间件链，`WithMiddlewares` 与 `WithRequestTimeout` 会在 `http.Handler` 外层包裹整个引擎；因此此时 `RoutePatternFromContext` 尚未完成路由匹配，不会返回模板值。

### 4. 挂载到其他路由器或获取底层 `*http.Server`

- `srv.Handler()` / `srv.ServeHTTP(w, r)`：返回包含完整 Gala 链路的 `http.Handler`，便于单测（`httptest`）或子路径挂载。
- `srv.HTTPServer()`：暴露底层 `*http.Server`，用于注册 `RegisterOnShutdown` 等钩子。

## 多业务场景与调用示例

### 场景 1：多租户 SaaS API（CORS Filter + 统一鉴权中间件 + 业务错误编码）

```go
type bizError struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
}

func (e *bizError) Error() string { return e.Msg }

func corsFilter(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "https://app.example.com")
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Headers", "X-Tenant-ID, X-Request-ID, Content-Type")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func tenantAuthMiddleware() middleware.Middleware {
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			tenantID := server.GetRequestMetadata(ctx, "x-tenant-id")
			if tenantID == "" {
				return nil, &bizError{Code: http.StatusUnauthorized, Msg: "missing x-tenant-id"}
			}
			return next(ctx, req)
		}
	}
}

func jsonErrorEncoder(w http.ResponseWriter, _ *http.Request, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	var be *bizError
	if errors.As(err, &be) {
		w.WriteHeader(be.Code)
		_ = json.NewEncoder(w).Encode(be)
		return
	}
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = w.Write([]byte(`{"code":500,"msg":"internal server error"}`))
}

srv := galagin.NewServer(
	galagin.WithAddress(":8080"),
	galagin.WithMetadataHeaders("x-tenant-id", "x-request-id"),
	galagin.WithFilters(corsFilter),
	galagin.WithMiddlewares(tenantAuthMiddleware()),
	galagin.WithErrorEncoder(jsonErrorEncoder),
)
```

### 场景 2：零端口单元测试（直接调用 `ServeHTTP` 覆盖完整 Gala 链路）

```go
func TestOrderEndpoint(t *testing.T) {
	srv := galagin.NewServer(
		galagin.WithMetadataHeaders("x-tenant-id"),
		galagin.WithMiddlewares(tenantAuthMiddleware()),
		galagin.WithErrorEncoder(jsonErrorEncoder),
	)
	srv.GET("/orders/:id", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"id": c.Param("id")})
	})

	req := httptest.NewRequest(http.MethodGet, "/orders/42", nil)
	req.Header.Set("X-Tenant-ID", "t-001")
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req) // 完整经过 Metadata 提取 -> Filter -> Gala Middleware -> Gin 路由
	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200", rec.Code)
	}
}
```

## 配置项速查

| 选项 | 默认值 | 说明 |
|---|---|---|
| `WithAddress(addr)` | `":0"` | 监听地址 |
| `WithNetwork(network)` | `"tcp"` | 监听网络类型 |
| `WithListener(lis)` | `nil` | 注入预绑定 `net.Listener` |
| `WithTLSConfig(cfg)` | `nil` | 启用 HTTPS / TLS 配置 |
| `WithEndpoint(ep)` | 自动推导 | 显式覆盖 `Endpoint()` 返回值（防御性拷贝，停机后仍可读） |
| `WithEngine(engine)` | `gin.New()` | 注入自定义 `*gin.Engine` |
| `WithStrictSlash(enable)` | 保持引擎原值 | 显式控制 `Engine.RedirectTrailingSlash` |
| `WithFilters(filters...)` | 无 | 外层 HTTP Filter，按传入顺序由外向内执行 |
| `WithMiddlewares(mws...)` | 无 | Gala 协议无关中间件，按传入顺序由外向内执行 |
| `WithErrorEncoder(enc)` | `DefaultErrorEncoder` | 桥接中间件返回错误且未写响应时的编码器（默认 500） |
| `WithRequestTimeout(d)` | `0`（关闭） | 请求级 `context.WithTimeout` 超时 |
| `WithReadTimeout(d)` | `5s` | HTTP 读超时 |
| `WithWriteTimeout(d)` | `30s` | HTTP 写超时 |
| `WithIdleTimeout(d)` | `60s` | HTTP 空闲连接超时 |
| `WithMaxHeaderBytes(n)` | `1MB` | 最大请求头字节数 |
| `WithMetadataHeaders(h...)` | `server.DefaultMetadataHeaders` | 自动提取到 `server.RequestMetadata` 的请求头；不传参即禁用 |

## API 与属性/方法速查

### `Server` 结构体与内嵌属性

- `Server` 内嵌 `*gin.Engine`：可直接调用所有原生 Gin 方法（`GET` / `POST` / `PUT` / `DELETE` / `Group` / `Use` / `SetTrustedProxies` 等）。

### `Server` 方法

| 方法签名 | 说明 |
|---|---|
| `NewServer(opts ...ServerOption) *Server` | 构造 Gin 传输服务；未传入 `WithEngine` 时自动新建 `gin.New()` 并调用 `SetTrustedProxies(nil)` |
| `(*Server).Start(ctx context.Context) error` | 启动 HTTP/HTTPS 监听并阻塞，直到 `Stop` 被调用或发生错误 |
| `(*Server).Stop(ctx context.Context) error` | 优雅排空在途请求并停止监听，`ctx` 超时时回退强制关闭 |
| `(*Server).Close() error` | 立即关闭底层 HTTP 服务及尚未进入 `Serve` 的预绑定监听器 |
| `(*Server).Health() bool` | 返回服务是否处于活跃监听状态 |
| `(*Server).Ready() <-chan struct{}` | 返回就绪信号通道，监听器准备好并开始服务后关闭 |
| `(*Server).Endpoint() (*url.URL, error)` | 返回对外访问地址；配置了 `WithEndpoint` 时返回其防御性拷贝（停机后仍可读），否则委托底层自动推导 |
| `(*Server).ServeHTTP(w http.ResponseWriter, r *http.Request)` | 执行完整请求链路（Metadata 提取 → Filter → 超时/Gala 中间件 → Gin 引擎） |
| `(*Server).Handler() http.Handler` | 返回完整 Gala 链路的 `http.Handler`，用于外部路由挂载或 `httptest` |
| `(*Server).HTTPServer() *http.Server` | 返回底层 `*http.Server`，用于注册 `RegisterOnShutdown` 等钩子 |

### 辅助类型与函数

| 符号 | 说明 |
|---|---|
| `FilterFunc` (`func(http.Handler) http.Handler`) | 外层 HTTP Filter 函数类型 |
| `ErrorEncoder` (`func(http.ResponseWriter, *http.Request, error)`) | 桥接中间件返回错误且尚未写入响应时的错误编码器类型 |
| `DefaultErrorEncoder(w, r, err)` | 默认错误编码器，返回安全的 `500 Internal Server Error` |
| `RoutePatternFromContext(ctx context.Context) (string, bool)` | 读取桥接中间件写入的低基数路由模板（如 `"/users/:id"`）；仅使用内置引擎时生效 |
| `DefaultOptions() *ServerOptions` / `NewOptions(opts...)` / `(*ServerOptions).Apply(opts...)` | 构造与复用 `ServerOptions` |

## 生产注意事项

- **不调用全局 `gin.SetMode`**：`NewServer` 不会修改全局模式，避免并发测试或初始化阶段的数据竞争；生产环境请在 `main` 启动最早期显式调用 `gin.SetMode(gin.ReleaseMode)`。
- **默认不信任代理转发头**：使用内置引擎时默认执行 `engine.SetTrustedProxies(nil)`，防止 `X-Forwarded-For` 伪造客户端 IP；部署在 Nginx/LB 后方时请按需配置受信任代理网段。
- **优雅停机**：`Stop(ctx)` 会排空在途请求，若超过 `ctx` 预算则回退为强制关闭；长耗时接口应监听 `c.Request.Context().Done()` 及时退出。
