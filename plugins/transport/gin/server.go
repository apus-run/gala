// Package gin adapts a *gin.Engine to the Gala transport server contracts |
// gin 包将 *gin.Engine 适配为 Gala 传输服务器契约.
//
// # Notes | 说明
//
// Server embeds *gin.Engine so routes, groups, and Gin middlewares can be
// registered directly on it, while delegating listening, readiness signaling,
// in-flight request draining, timeouts, TLS, endpoint derivation, and zero-alloc
// metadata header extraction to gala/server/http.Server. Outer HTTP filters
// (WithFilters) and protocol-independent Gala middlewares (WithMiddlewares) run
// identically for both Start and direct ServeHTTP calls.
// Server 内嵌 *gin.Engine，可直接注册路由、分组与 Gin 中间件；底层监听、就绪信号、
// 在途请求排空、超时、TLS、Endpoint 推导与零分配请求头元数据提取均委托给
// gala/server/http.Server。外层 HTTP Filter（WithFilters）与协议无关的 Gala 中间件
// （WithMiddlewares）在 Start 监听与直接调用 ServeHTTP 时走完全一致的链路。
//
// # Example | 示例
//
//	srv := galagin.NewServer(
//		galagin.WithAddress("127.0.0.1:8080"),
//		galagin.WithMiddlewares(authMiddleware),
//		galagin.WithFilters(corsFilter),
//	)
//	srv.Use(gin.Recovery())
//	srv.GET("/ping", func(c *gin.Context) {
//		c.JSON(http.StatusOK, gin.H{"status": "ok"})
//	})
package gin

import (
	"context"
	"io"
	"net/http"
	"net/url"

	"github.com/gin-gonic/gin"

	"github.com/apus-run/gala/server"
	httpServer "github.com/apus-run/gala/server/http"
)

var (
	_ server.Server     = (*Server)(nil)
	_ server.Endpointer = (*Server)(nil)
	_ server.Readier    = (*Server)(nil)
	_ io.Closer         = (*Server)(nil)
	_ http.Handler      = (*Server)(nil)
)

// Server adapts a *gin.Engine to the Gala transport server contracts.
// Server 将 *gin.Engine 适配为 Gala 传输服务器契约。
type Server struct {
	*gin.Engine

	httpSrv  *httpServer.Server
	endpoint *url.URL
}

// NewServer constructs a Gin transport server from the supplied options.
// NewServer 根据传入选项构造 Gin 传输服务器。
func NewServer(opts ...ServerOption) *Server {
	o := NewOptions(opts...)

	engine := o.engine
	if engine == nil {
		engine = gin.New()
		// Ignore forwarded client IP headers until the caller configures trusted proxies.
		_ = engine.SetTrustedProxies(nil)
	}
	if o.strictSlash != nil {
		engine.RedirectTrailingSlash = *o.strictSlash
	}

	var handler http.Handler = engine
	if o.engine != nil && len(engine.Routes()) > 0 {
		// Existing routes already have their handler chains. Wrap the engine so
		// every route, including routes added later, uses the same middleware.
		if len(o.middlewares) > 0 {
			handler = bridgeHTTPMiddlewares(handler, o.middlewares, o.errorEncoder)
		}
		if o.requestTimeout > 0 {
			handler = requestTimeoutHandler(handler, o.requestTimeout)
		}
	} else {
		if o.requestTimeout > 0 {
			engine.Use(requestTimeoutMiddleware(o.requestTimeout))
		}
		if len(o.middlewares) > 0 {
			engine.Use(bridgeMiddlewares(o.middlewares, o.errorEncoder))
		}
	}

	for i := len(o.filters) - 1; i >= 0; i-- {
		if wrapped := o.filters[i](handler); wrapped != nil {
			handler = wrapped
		}
	}

	httpOpts := make([]httpServer.ServerOption, 0, len(o.httpOpts)+1)
	httpOpts = append(httpOpts, o.httpOpts...)
	httpOpts = append(httpOpts, httpServer.WithHandler(handler))

	return &Server{
		Engine:   engine,
		httpSrv:  httpServer.NewServer(httpOpts...),
		endpoint: cloneURL(o.endpoint),
	}
}

// Start listens and serves HTTP or HTTPS until Stop is called or serving fails.
// Start 监听并启动 HTTP/HTTPS 服务，直到调用 Stop 或发生错误。
func (s *Server) Start(ctx context.Context) error {
	return s.httpSrv.Start(ctx)
}

// Stop gracefully shuts down the server, falling back to a forced close when
// ctx expires.
// Stop 优雅关闭服务器，ctx 超时时回退为强制关闭。
func (s *Server) Stop(ctx context.Context) error {
	return s.httpSrv.Stop(ctx)
}

// Close releases the underlying HTTP server and any pre-bound listener.
// Close 释放底层 HTTP 服务器及尚未进入 Serve 的预绑定监听器。
func (s *Server) Close() error {
	return s.httpSrv.Close()
}

// Health reports whether the server is actively serving requests.
// Health 报告服务器是否处于运行服务状态。
func (s *Server) Health() bool {
	return s.httpSrv.Health()
}

// Ready returns a channel closed once Start has prepared the listener and begun
// serving.
// Ready 返回在 Start 准备好监听器并开始服务时关闭的通道。
func (s *Server) Ready() <-chan struct{} {
	return s.httpSrv.Ready()
}

// Endpoint returns a defensive copy of the explicit endpoint configured via
// WithEndpoint (regardless of stop state), or delegates to the underlying HTTP
// server.
// Endpoint 若配置了 WithEndpoint 则返回其拷贝副本（不受停机状态影响），否则委托底层
// HTTP 服务器推导。
func (s *Server) Endpoint() (*url.URL, error) {
	if s.endpoint != nil {
		return cloneURL(s.endpoint), nil
	}
	return s.httpSrv.Endpoint()
}

// ServeHTTP executes the full request pipeline (metadata extraction, outer
// filters, and the Gin engine).
// ServeHTTP 执行完整的请求处理链路（请求头元数据提取、外层 Filter 与 Gin 引擎）。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.httpSrv.ServeHTTP(w, r)
}

// Handler returns the full Gala request pipeline for mounting on another router.
// Handler 返回可挂载到其他路由器的完整 Gala 请求处理链路。
func (s *Server) Handler() http.Handler {
	return s
}

// HTTPServer returns the underlying *http.Server for advanced hooks such as
// RegisterOnShutdown.
// HTTPServer 返回底层 *http.Server，便于注册 RegisterOnShutdown 等高级钩子。
func (s *Server) HTTPServer() *http.Server {
	return s.httpSrv.Server
}
