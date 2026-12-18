// Package http provides the plain HTTP transport server of the server tree |
// http 提供 server 体系下的原生 HTTP 传输服务.
//
// # Notes | 说明
//
// NewServer wires the handler (default http.DefaultServeMux) plus the
// read/write/idle timeouts and header-size cap from options; TLS is on
// whenever WithTlsConfig is set. [Server] implements [server.Server] and
// [server.Endpointer]; Stop shuts down gracefully and falls back to a
// forced close when the context expires.
// NewServer 组装处理器（默认 http.DefaultServeMux）与选项中的读/写/空闲超时
// 及请求头上限；配置 WithTlsConfig 即启用 TLS。[Server] 实现 [server.Server]
// 与 [server.Endpointer]；Stop 先优雅关闭，context 超时后强制关闭。
//
// # Example | 示例
//
//	srv := http.NewServer(
//		http.WithAddress(":8000"),
//		http.WithHandler(mux),
//	)
//	_ = srv.Start(ctx)
package http

import (
	"context"
	"net/http"
	"net/textproto"
	"net/url"

	"github.com/apus-run/gala/server"
	"github.com/apus-run/gala/server/internal/transport"
)

var (
	_ server.Server     = (*Server)(nil)
	_ server.Endpointer = (*Server)(nil)
	_ server.Readier    = (*Server)(nil)
)

// Server is the HTTP transport server | Server 是 HTTP 传输服务.
type Server struct {
	// Server is the embedded HTTP server | Server 是内嵌的 HTTP 服务.
	*http.Server

	// opts holds the server options | opts 保存服务选项.
	opts       *ServerOptions
	headerKeys []server.HeaderKey
	base       transport.Base
}

// NewServer builds the HTTP server from options | NewServer 从选项构造 HTTP 服务.
func NewServer(opts ...ServerOption) *Server {
	options := NewOptions(opts...)

	srv := &Server{
		opts:       options,
		headerKeys: server.CompileHeaderKeys(options.metadataHeaders, textproto.CanonicalMIMEHeaderKey),
		base:       transport.NewBase(options.lis),
	}

	srv.Server = &http.Server{
		Handler:        srv,
		TLSConfig:      options.tlsConf,
		ReadTimeout:    options.readTimeout,
		WriteTimeout:   options.writeTimeout,
		IdleTimeout:    options.idleTimeout,
		MaxHeaderBytes: options.maxHeaderBytes,
	}

	return srv
}

// Start listens and serves HTTP or HTTPS | Start 监听并启动 HTTP/HTTPS 服务.
func (s *Server) Start(ctx context.Context) error {
	return s.base.ServeHTTP(ctx, s.Server, s.opts.network, s.opts.addr, s.opts.tlsConf)
}

// Stop stops the HTTP server: graceful first, forced close as the fallback | Stop 停止 HTTP 服务：先优雅关闭，超时则强制关闭.
func (s *Server) Stop(ctx context.Context) error {
	return s.base.StopHTTP(ctx, s.Server)
}

// Close releases the HTTP server and any pre-bound listener that never entered Serve.
// Close 释放 HTTP 服务以及尚未进入 Serve 的预绑定监听器.
func (s *Server) Close() error {
	return s.base.CloseHTTP(s.Server)
}

// Endpoint return a real address to registry endpoint | Endpoint 返回用于注册的真实地址.
func (s *Server) Endpoint() (*url.URL, error) {
	return s.base.Endpoint(s.opts.network, s.opts.addr, "http", s.opts.tlsConf != nil, http.ErrServerClosed)
}

// ServeHTTP extracts configured request metadata headers into the request
// context and delegates to the configured handler.
// ServeHTTP 提取配置的请求元数据头到 context，并委托给配置的处理器.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if ctx, ok := server.ExtractHeaderMap(r.Context(), s.headerKeys, r.Header); ok {
		r = r.WithContext(ctx)
	}
	s.opts.handler.ServeHTTP(w, r)
}

// Ready returns a channel closed when Start prepares the listener and begins serving.
// Ready 返回在 Start 准备好监听器并开始服务时关闭的通道。
func (s *Server) Ready() <-chan struct{} { return s.base.Ready() }

// Health reports whether the server is actively serving | Health 报告服务是否处于运行中.
func (s *Server) Health() bool { return s.base.Health() }
