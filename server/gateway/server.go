// Package gateway serves HTTP/JSON in front of gRPC services via
// grpc-gateway | gateway 基于 grpc-gateway 在 gRPC 服务之前提供 HTTP/JSON 入口.
//
// # Notes | 说明
//
// NewServer requires at least one registered service handler and usually a
// shared *grpc.ClientConn (WithConn). Protobuf enums marshal as numbers;
// TLS is on whenever WithTLSConf is set. Annotators copy HTTP request data
// into gRPC metadata. Use WithAnnotators(HeaderAnnotator(keys...)) to select
// application headers. To opt into the standard Gala keys, pass DefaultMetadataAnnotator.
// grpc-gateway still handles transport headers such as Authorization and X-Forwarded-For.
// [Server] implements [server.Server] and [server.Endpointer].
// NewServer 要求至少注册一个服务处理函数，通常还需共享的 *grpc.ClientConn
// （WithConn）。protobuf 枚举序列化为数字；配置 WithTLSConf 即启用 TLS。
// 使用 WithAnnotators(HeaderAnnotator(keys...)) 选择要透传的应用请求头，
// 需要标准 Gala 键时传入 DefaultMetadataAnnotator。Authorization、X-Forwarded-For
// 等传输层请求头仍由 grpc-gateway 处理。
// [Server] 实现 [server.Server] 与 [server.Endpointer]。
//
// # Example | 示例
//
//	gw, err := gateway.NewServer(ctx,
//		gateway.WithAddress(":8000"),
//		gateway.WithConn(conn),
//		gateway.WithRegisterServiceHandlers(pb.RegisterEchoServiceHandler),
//	)
package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc/metadata"

	"github.com/apus-run/gala/server"
	"github.com/apus-run/gala/server/internal/endpoint"
	"github.com/apus-run/gala/server/internal/host"
	"github.com/apus-run/gala/server/internal/shutdown"
)

var _ server.Server = (*Server)(nil)
var _ server.Endpointer = (*Server)(nil)
var _ server.Readier = (*Server)(nil)

// Server is the HTTP gateway server | Server 是 HTTP 网关服务.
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

// NewServer builds the gateway: it wires the mux, registers the service handlers,
// and requires at least one handler.
// NewServer 构造网关：组装 mux、注册服务处理函数，至少需要一个处理函数.
func NewServer(ctx context.Context, opts ...ServerOption) (*Server, error) {
	options := NewOptions(opts...)

	srv := &Server{
		ready: make(chan struct{}),
		opts:  options,
	}

	serveMuxOpts := []runtime.ServeMuxOption{
		runtime.WithMarshalerOption(runtime.MIMEWildcard, &runtime.JSONPb{
			// 设置序列化 protobuf 数据时，枚举类型的字段以数字格式输出.
			// 否则，默认会以字符串格式输出，跟枚举类型定义不一致，带来理解成本.
			UseEnumNumbers: true,
		}), runtime.WithErrorHandler(runtime.DefaultHTTPErrorHandler),
	}

	// Only explicit annotators or the per-call selection may forward application metadata.
	// 应用元数据只能通过显式配置的注入器或本次调用选择的键透传。
	annotate := CombineAnnotators(options.annotators...)
	serveMuxOpts = append(serveMuxOpts,
		runtime.WithIncomingHeaderMatcher(func(key string) (string, bool) {
			if strings.HasPrefix(strings.ToLower(key), "grpc-metadata-") {
				return "", false
			}
			return runtime.DefaultHeaderMatcher(key)
		}),
		runtime.WithMetadata(func(ctx context.Context, r *http.Request) metadata.MD {
			md := annotate(ctx, r)
			for key, vs := range server.OutgoingMetadataFromContext(ctx) {
				md.Set(key, vs...)
			}
			// grpc-gateway always forwards the HTTP Authorization values itself.
			// grpc-gateway 已负责原样转发 HTTP Authorization，避免重复追加相同凭据。
			if len(r.Header.Values("Authorization")) > 0 {
				for key := range md {
					if strings.EqualFold(key, "authorization") {
						delete(md, key)
					}
				}
			}
			return md
		}),
	)

	if len(options.serveMuxOpts) > 0 {
		serveMuxOpts = append(serveMuxOpts, options.serveMuxOpts...)
	}

	// init gateway mux
	// 初始化网关 mux
	gwmux := runtime.NewServeMux(serveMuxOpts...)

	if len(options.registerServiceHandlers) == 0 {
		return nil, errors.New("gateway: at least one handler required")
	}
	for _, registerHandler := range options.registerServiceHandlers {
		if err := registerHandler(ctx, gwmux, options.conn); err != nil {
			return nil, fmt.Errorf("gateway: handler registration failed: %w", err)
		}
	}

	srv.Server = &http.Server{
		Handler:        gwmux,
		TLSConfig:      options.tlsConf,
		ReadTimeout:    options.readTimeout,
		WriteTimeout:   options.writeTimeout,
		IdleTimeout:    options.idleTimeout,
		MaxHeaderBytes: options.maxHeaderBytes,
	}

	return srv, nil
}

// Start start the HTTP server | Start 启动 HTTP 服务.
func (g *Server) Start(ctx context.Context) error {
	if err := g.listenAndEndpoint(); err != nil {
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}

	if g.opts.shutdownFunc != nil {
		g.Server.RegisterOnShutdown(g.opts.shutdownFunc)
	}

	g.BaseContext = func(net.Listener) context.Context {
		// Serve calls BaseContext after TLS setup and listener registration.
		// Serve 在 TLS 初始化和监听器注册成功后调用 BaseContext。
		g.serving.Store(true)
		g.readyOnce.Do(func() { close(g.ready) })
		return server.RequestBaseContext(ctx)
	}

	g.mu.Lock()
	if g.stopped || g.opts.lis == nil {
		g.mu.Unlock()
		return nil
	}
	lis := g.opts.lis
	g.mu.Unlock()

	defer g.serving.Store(false)

	var err error
	if g.opts.tlsConf != nil {
		slog.Info("[HTTPS] server listen on", slog.String("address", g.opts.addr))
		err = g.ServeTLS(lis, "", "")
	} else {
		slog.Info("[HTTP] server listen on", slog.String("address", g.opts.addr))
		err = g.Serve(lis)
	}
	if !errors.Is(err, http.ErrServerClosed) {
		// ServeTLS can fail before Serve takes ownership of the listener.
		// ServeTLS 可能在 Serve 接管监听器之前失败。
		if err != nil && g.opts.tlsConf != nil && !g.serving.Load() {
			_ = lis.Close()
		}
		return err
	}
	return nil
}

// Stop stop the HTTP server | Stop 停止 HTTP 服务.
func (g *Server) Stop(ctx context.Context) error {
	err := shutdown.ShutdownWithContext(ctx,
		func(ctx context.Context) error { return g.Server.Shutdown(ctx) },
		func() error { return g.Server.Close() },
	)
	if closeErr := g.closeUnservedListener(); err == nil {
		err = closeErr
	}
	return err
}

// Close releases the gateway server and any pre-bound listener that never entered Serve.
// Close 释放网关服务以及尚未进入 Serve 的预绑定监听器.
func (g *Server) Close() error {
	err := g.Server.Close()
	if closeErr := g.closeUnservedListener(); err == nil {
		err = closeErr
	}
	return err
}

func (g *Server) closeUnservedListener() error {
	g.mu.Lock()
	g.stopped = true
	lis := g.opts.lis
	if !g.serving.Load() {
		g.opts.lis = nil
	}
	g.mu.Unlock()
	if !g.serving.Load() && lis != nil {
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
// Endpoint 返回用于注册的真实地址。
// 示例：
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

// Ready returns a channel closed once the listener is bound and serving begins.
// Ready 返回在监听器就绪并开始服务时关闭的通道.
func (s *Server) Ready() <-chan struct{} {
	return s.ready
}

// Health reports whether the server is actively serving | Health 报告服务是否处于运行中.
func (s *Server) Health() bool {
	return s.serving.Load()
}

func (g *Server) listenAndEndpoint() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped {
		return http.ErrServerClosed
	}
	if g.opts.lis == nil {
		lis, err := net.Listen(g.opts.network, g.opts.addr)
		if err != nil {
			g.opts.err = err
			return err
		}
		g.opts.lis = lis
	}
	if g.opts.endpoint == nil {
		addr, err := host.Extract(g.opts.addr, g.opts.lis)
		if err != nil {
			g.opts.err = err
			return err
		}
		g.opts.endpoint = endpoint.NewEndpoint(endpoint.Scheme("http", g.opts.tlsConf != nil), addr)
	}
	return g.opts.err
}
