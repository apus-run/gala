// Package grpc provides the gRPC transport server of the server tree |
// grpc 提供 server 体系下的 gRPC 传输服务.
//
// # Notes | 说明
//
// NewServer registers the reflection service unless
// WithDisableReflection(true) is set. Register services on the embedded
// *grpc.Server directly, or pass grpc.ServerOption via WithGrpcOptions.
// [Server] implements [server.Server] and [server.Endpointer]; Stop shuts
// down gracefully and falls back to a forced close when the context expires.
// NewServer 默认注册反射服务，除非设置 WithDisableReflection(true)。服务可
// 直接在内嵌的 *grpc.Server 上注册，或经 WithGrpcOptions 传入
// grpc.ServerOption。[Server] 实现 [server.Server] 与 [server.Endpointer]；
// Stop 先优雅停止，context 超时后强制关闭。
//
// # Example | 示例
//
//	srv := grpc.NewServer(grpc.WithAddress(":9000"))
//	pb.RegisterEchoServiceServer(srv.Server, svc)
//	_ = srv.Start(ctx)
package grpc

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"syscall"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"

	"github.com/apus-run/gala/server"
	"github.com/apus-run/gala/server/internal/endpoint"
	"github.com/apus-run/gala/server/internal/host"
	"github.com/apus-run/gala/server/internal/shutdown"
)

var _ server.Server = (*Server)(nil)
var _ server.Endpointer = (*Server)(nil)
var _ server.Readier = (*Server)(nil)

// Server is the gRPC transport server | Server 是 gRPC 传输服务.
type Server struct {
	// Server is the embedded gRPC server | Server 是内嵌的 gRPC 服务.
	*grpc.Server

	// opts holds the server options | opts 保存服务选项.
	opts    *ServerOptions
	baseCtx context.Context // effective request base | 请求实际使用的基础上下文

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

// NewServer builds the gRPC server from options, registering reflection unless disabled.
// NewServer 从选项构造 gRPC 服务，未禁用反射时注册反射服务.
func NewServer(opts ...ServerOption) *Server {
	options := NewOptions(opts...)

	srv := &Server{
		ready:   make(chan struct{}),
		opts:    options,
		baseCtx: options.baseCtx,
	}

	grpcOpts := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(srv.baseContextUnaryInterceptor),
		grpc.ChainStreamInterceptor(srv.baseContextStreamInterceptor),
	}

	if options.tlsConf != nil {
		grpcOpts = append(grpcOpts, grpc.Creds(credentials.NewTLS(options.tlsConf)))
	}

	if len(options.grpcOpts) > 0 {
		grpcOpts = append(grpcOpts, options.grpcOpts...)
	}

	srv.Server = grpc.NewServer(grpcOpts...)

	if !options.disableReflection {
		// reflection register
		// 注册反射服务
		reflection.Register(srv.Server)
	}

	return srv
}

// Start listens and serves gRPC | Start 监听并启动 gRPC 服务.
func (s *Server) Start(ctx context.Context) error {
	if err := s.listenAndEndpoint(); err != nil {
		if errors.Is(err, grpc.ErrServerStopped) {
			return nil
		}
		return err
	}
	base := server.RequestBaseContext(ctx)
	if s.opts.baseCtx != nil {
		var release func()
		base, release = attachBaseContext(base, s.opts.baseCtx)
		defer release()
	}
	s.mu.Lock()
	if s.stopped || s.opts.lis == nil {
		s.mu.Unlock()
		return nil
	}
	s.baseCtx = base
	lis := s.opts.lis
	s.mu.Unlock()

	defer s.serving.Store(false)

	slog.Info("[gRPC] server listen on", "address", s.opts.addr)

	var ready net.Listener = &readyListener{Listener: lis, server: s}
	// Keep socket options available to gRPC channelz for listeners that expose a raw connection.
	// 保留监听器的原始连接接口，供 gRPC channelz 读取套接字选项。
	if raw, ok := lis.(syscall.Conn); ok {
		ready = struct {
			net.Listener
			syscall.Conn
		}{ready, raw}
	}
	if err := s.Serve(ready); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
		return err
	}
	return nil
}

// readyListener signals on the first Accept, after grpc.Server owns the listener.
// readyListener 在首次 Accept 时发出就绪信号，此时 grpc.Server 已接管监听器。
type readyListener struct {
	net.Listener
	server *Server
}

func (l *readyListener) Accept() (net.Conn, error) {
	l.server.readyOnce.Do(func() {
		l.server.serving.Store(true)
		close(l.server.ready)
	})
	return l.Listener.Accept()
}

// Stop stops the gRPC server: graceful first, forced close as the fallback | Stop 停止 gRPC 服务：先优雅停止，超时则强制关闭.
func (s *Server) Stop(ctx context.Context) error {
	err := shutdown.ShutdownWithContext(ctx, func(_ context.Context) error {
		s.Server.GracefulStop()
		return nil
	}, func() error {
		s.Server.Stop()
		return nil
	})
	if closeErr := s.closeUnservedListener(); err == nil {
		err = closeErr
	}
	return err
}

// Close stops the gRPC server and releases any pre-bound listener that never entered Serve.
// Close 停止 gRPC 服务并释放尚未进入 Serve 的预绑定监听器.
func (s *Server) Close() error {
	s.Server.Stop()
	return s.closeUnservedListener()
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

// Ready returns a channel closed when Start prepares the listener and begins serving.
// Ready 返回在 Start 准备好监听器并开始服务时关闭的通道。
func (s *Server) Ready() <-chan struct{} { return s.ready }

// Health reports whether the server is actively serving | Health 报告服务是否处于运行中.
func (s *Server) Health() bool { return s.serving.Load() }

// Endpoint return a real address to registry endpoint.
// examples:
//
//	grpc://127.0.0.1:9000?isSecure=false
//
// Endpoint 返回用于注册的真实地址。示例：
//
//	grpc://127.0.0.1:9000?isSecure=false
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

// listenAndEndpoint initializes the listener and advertised endpoint under the mutex.
// listenAndEndpoint 在互斥锁保护下初始化监听器和对外公布的端点。
func (s *Server) listenAndEndpoint() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return grpc.ErrServerStopped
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
		s.opts.endpoint = endpoint.NewEndpoint(endpoint.Scheme("grpc", s.opts.tlsConf != nil), addr)
	}
	return s.opts.err
}

// baseContext returns the server's base context under the mutex.
// baseContext 在互斥锁保护下返回服务器的基础上下文。
func (s *Server) baseContext() context.Context {
	s.mu.Lock()
	ctx := s.baseCtx
	s.mu.Unlock()
	return ctx
}

// baseContextUnaryInterceptor propagates values and cancellation from the
// server's baseCtx into every unary RPC context.
// It also extracts configured incoming metadata before invoking the handler.
// baseContextUnaryInterceptor 向每个一元 RPC 上下文传递服务器 baseCtx 的值和取消信号，
// 并在调用处理器前提取配置的入站元数据。
func (s *Server) baseContextUnaryInterceptor(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	rpcCtx := ctx
	if base := s.baseContext(); base != nil {
		var stop func()
		rpcCtx, stop = attachBaseContext(rpcCtx, base)
		defer stop()
	}
	rpcCtx = s.attachRequestMetadata(rpcCtx)
	return handler(rpcCtx, req)
}

// baseContextStreamInterceptor propagates values and cancellation from the
// server's baseCtx into every streaming RPC context.
// It also extracts configured incoming metadata before invoking the handler.
// baseContextStreamInterceptor 向每个流式 RPC 上下文传递服务器 baseCtx 的值和取消信号，
// 并在调用处理器前提取配置的入站元数据。
func (s *Server) baseContextStreamInterceptor(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	rpcCtx := ss.Context()
	if base := s.baseContext(); base != nil {
		var stop func()
		rpcCtx, stop = attachBaseContext(rpcCtx, base)
		defer stop()
	}
	rpcCtx = s.attachRequestMetadata(rpcCtx)
	return handler(srv, &wrappedServerStream{ServerStream: ss, ctx: rpcCtx})
}

// attachRequestMetadata merges all configured incoming metadata values into
// RequestMetadata using lowercase keys and preserving the order of values.
// attachRequestMetadata 将已配置的入站元数据合并到 RequestMetadata，
// 键名统一为小写，保留每个键的完整值序列。
func (s *Server) attachRequestMetadata(ctx context.Context) context.Context {
	if len(s.opts.metadataHeaders) == 0 {
		return ctx
	}
	inMD, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ctx
	}
	ctx, _ = server.ExtractRequestHeaders(ctx, s.opts.metadataHeaders, inMD.Get)
	return ctx
}

// wrappedServerStream replaces the context while preserving the underlying stream.
// wrappedServerStream 替换上下文，并保留底层流的其余行为。
type wrappedServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

// Context returns the stream context enriched with base context and request metadata.
// Context 返回合并了基础上下文和请求元数据的流上下文。
func (w *wrappedServerStream) Context() context.Context { return w.ctx }

// mergedContext uses the RPC context for cancellation and falls back to base values.
// mergedContext 使用 RPC 上下文的取消语义，并在取值缺失时回退到基础上下文。
type mergedContext struct {
	context.Context
	fallback context.Context
}

// Value checks the RPC context first, then the fallback context.
// Value 优先从 RPC 上下文取值，再从备用上下文取值。
func (m mergedContext) Value(key any) any {
	if v := m.Context.Value(key); v != nil {
		return v
	}
	return m.fallback.Value(key)
}

// attachBaseContext adds base values and cancellation to the RPC context while
// preserving the RPC deadline. The returned cleanup function releases cancellation hooks.
// attachBaseContext 向 RPC 上下文补充基础上下文的值和取消信号，同时保留 RPC 截止时间；
// 返回的清理函数用于释放取消回调。
func attachBaseContext(rpcCtx, base context.Context) (context.Context, func()) {
	if base.Done() == nil {
		return mergedContext{Context: rpcCtx, fallback: base}, func() {}
	}
	derived, cancel := context.WithCancel(rpcCtx)
	stopAfter := context.AfterFunc(base, cancel)
	if base.Err() != nil {
		cancel()
	}
	return mergedContext{Context: derived, fallback: base}, func() {
		stopAfter()
		cancel()
	}
}
