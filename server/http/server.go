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
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"

	"github.com/apus-run/gala/server"
	"github.com/apus-run/gala/server/internal/endpoint"
	"github.com/apus-run/gala/server/internal/host"
	"github.com/apus-run/gala/server/internal/shutdown"
)

var _ server.Server = (*Server)(nil)
var _ server.Endpointer = (*Server)(nil)
var _ server.Readier = (*Server)(nil)

// Server is the HTTP transport server | Server 是 HTTP 传输服务.
type Server struct {
	// Server is the embedded HTTP server | Server 是内嵌的 HTTP 服务.
	*http.Server

	// opts holds the server options | opts 保存服务选项.
	opts *ServerOptions

	// mu protects the listener and endpoint | mu 保护监听器和端点.
	// serving is true when the server is actively serving | serving 为 true 时表示服务正在运行.
	// ready is closed when the server is ready to serve | ready 在服务准备就绪时关闭.
	// readyOnce ensures ready is closed only once | readyOnce 确保 ready 只关闭一次.
	mu        sync.Mutex
	stopped   bool
	serving   atomic.Bool
	ready     chan struct{}
	readyOnce sync.Once
}

// NewServer builds the HTTP server from options | NewServer 从选项构造 HTTP 服务.
func NewServer(opts ...ServerOption) *Server {
	options := NewOptions(opts...)

	srv := &Server{
		ready: make(chan struct{}),
		opts:  options,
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
	if err := s.listenAndEndpoint(); err != nil {
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}

	s.BaseContext = func(net.Listener) context.Context {
		// Serve calls BaseContext after TLS setup and listener registration.
		// Serve 在 TLS 初始化和监听器注册成功后调用 BaseContext。
		s.serving.Store(true)
		s.readyOnce.Do(func() { close(s.ready) })
		return server.RequestBaseContext(ctx)
	}

	s.mu.Lock()
	if s.stopped || s.opts.lis == nil {
		s.mu.Unlock()
		return nil
	}
	lis := s.opts.lis
	s.mu.Unlock()

	defer s.serving.Store(false)

	var err error
	if s.opts.tlsConf != nil {
		slog.Info("[HTTPS] server listen on", "address", s.opts.addr)
		err = s.ServeTLS(lis, "", "")
	} else {
		slog.Info("[HTTP] server listen on", "address", s.opts.addr)
		err = s.Serve(lis)
	}

	if !errors.Is(err, http.ErrServerClosed) {
		// ServeTLS can fail before Serve takes ownership of the listener.
		// ServeTLS 可能在 Serve 接管监听器之前失败。
		if err != nil && s.opts.tlsConf != nil && !s.serving.Load() {
			_ = lis.Close()
		}
		return err
	}
	return nil
}

// Stop stops the HTTP server: graceful first, forced close as the fallback | Stop 停止 HTTP 服务：先优雅关闭，超时则强制关闭.
func (s *Server) Stop(ctx context.Context) error {
	err := shutdown.ShutdownWithContext(ctx, func(ctx context.Context) error {
		return s.Server.Shutdown(ctx)
	}, func() error {
		return s.Server.Close()
	})
	if closeErr := s.closeUnservedListener(); err == nil {
		err = closeErr
	}
	return err
}

// Close releases the HTTP server and any pre-bound listener that never entered Serve.
// Close 释放 HTTP 服务以及尚未进入 Serve 的预绑定监听器.
func (s *Server) Close() error {
	err := s.Server.Close()
	if closeErr := s.closeUnservedListener(); err == nil {
		err = closeErr
	}
	return err
}

func (s *Server) closeUnservedListener() error {
	s.mu.Lock()
	s.stopped = true
	lis := s.opts.lis
	if !s.serving.Load() {
		s.opts.lis = nil
	}
	s.mu.Unlock()
	if !s.serving.Load() && lis != nil {
		if err := lis.Close(); !errors.Is(err, net.ErrClosed) {
			return err
		}
	}
	return nil
}

// Endpoint return a real address to registry endpoint.
// examples:
//
//	https://127.0.0.1:8000
//	Legacy: http://127.0.0.1:8000?isSecure=false
//
// Endpoint 返回用于注册的真实地址。示例：
//
//	https://127.0.0.1:8000
//	旧格式: http://127.0.0.1:8000?isSecure=false
func (s *Server) Endpoint() (*url.URL, error) {
	s.mu.Lock()
	ep := s.opts.endpoint
	s.mu.Unlock()
	if ep != nil {
		return ep, nil
	}
	if err := s.listenAndEndpoint(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	ep = s.opts.endpoint
	s.mu.Unlock()
	return ep, nil
}

// ServeHTTP extracts configured request metadata headers into the request
// context and delegates to the configured handler.
// ServeHTTP 提取配置的请求元数据头到 context，并委托给配置的处理器.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if ctx, ok := server.ExtractRequestHeaders(r.Context(), s.opts.metadataHeaders, r.Header.Values); ok {
		r = r.WithContext(ctx)
	}
	s.opts.handler.ServeHTTP(w, r)
}

// Ready returns a channel closed when Start prepares the listener and begins serving.
// Ready 返回在 Start 准备好监听器并开始服务时关闭的通道。
func (s *Server) Ready() <-chan struct{} { return s.ready }

// Health reports whether the server is actively serving | Health 报告服务是否处于运行中.
func (s *Server) Health() bool { return s.serving.Load() }

// listenAndEndpoint initializes the listener and advertised endpoint under the mutex.
// listenAndEndpoint 在互斥锁保护下初始化监听器和对外公布的端点。
func (s *Server) listenAndEndpoint() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return http.ErrServerClosed
	}
	if s.opts.lis == nil {
		lis, err := net.Listen(s.opts.network, s.opts.addr)
		if err != nil {
			s.opts.err = err
			return err
		}
		s.opts.lis = lis
	}
	if s.opts.endpoint == nil {
		addr, err := host.Extract(s.opts.addr, s.opts.lis)
		if err != nil {
			s.opts.err = err
			return err
		}
		s.opts.endpoint = endpoint.NewEndpoint(endpoint.Scheme("http", s.opts.tlsConf != nil), addr)
	}
	return s.opts.err
}
