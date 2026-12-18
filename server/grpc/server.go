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
	"sync/atomic"
	"syscall"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"

	"github.com/apus-run/gala/server"
	"github.com/apus-run/gala/server/internal/transport"
)

var (
	_ server.Server     = (*Server)(nil)
	_ server.Endpointer = (*Server)(nil)
	_ server.Readier    = (*Server)(nil)
)

// Server is the gRPC transport server | Server 是 gRPC 传输服务.
type Server struct {
	// Server is the embedded gRPC server | Server 是内嵌的 gRPC 服务.
	*grpc.Server

	// opts holds the server options | opts 保存服务选项.
	opts       *ServerOptions
	headerKeys []server.HeaderKey
	base       transport.Base
	baseCtx    atomic.Pointer[context.Context] // effective request base | 请求实际使用的基础上下文
}

// NewServer builds the gRPC server from options, registering reflection unless disabled.
// NewServer 从选项构造 gRPC 服务，未禁用反射时注册反射服务.
func NewServer(opts ...ServerOption) *Server {
	options := NewOptions(opts...)

	srv := &Server{
		opts:       options,
		headerKeys: server.CompileHeaderKeys(options.metadataHeaders, nil),
		base:       transport.NewBase(options.lis),
	}
	srv.setBaseContext(options.baseCtx)

	var grpcOpts []grpc.ServerOption
	if options.hideInternalErrors {
		defaultLog := WithHideErrorCallback(func(ctx context.Context, fullMethod string, origErr error) {
			slog.ErrorContext(ctx, "[gRPC] internal error hidden", "method", fullMethod, "error", origErr)
		})
		hideUnary := HideErrorsUnaryInterceptor(defaultLog)
		hideStream := HideErrorsStreamInterceptor(defaultLog)
		// Mount as the outermost singular interceptors so user-supplied Chain*Interceptors
		// run inside redaction and a user-supplied singular UnaryInterceptor/StreamInterceptor
		// fails fast rather than silently bypassing error redaction.
		grpcOpts = []grpc.ServerOption{
			grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
				return srv.baseContextUnaryInterceptor(ctx, req, info, func(ctx context.Context, req any) (any, error) {
					return hideUnary(ctx, req, info, handler)
				})
			}),
			grpc.StreamInterceptor(func(s any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
				return srv.baseContextStreamInterceptor(s, ss, info, func(s any, ss grpc.ServerStream) error {
					return hideStream(s, ss, info, handler)
				})
			}),
		}
	} else {
		grpcOpts = []grpc.ServerOption{
			grpc.ChainUnaryInterceptor(srv.baseContextUnaryInterceptor),
			grpc.ChainStreamInterceptor(srv.baseContextStreamInterceptor),
		}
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
	if err := s.base.ListenAndEndpoint(ctx, s.opts.network, s.opts.addr, "grpc", s.opts.tlsConf != nil, grpc.ErrServerStopped); err != nil {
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
	lis, ok := s.base.AcquireListener()
	if !ok {
		return nil
	}
	s.setBaseContext(base)

	defer s.base.MarkStopped()

	slog.Info("[gRPC] server listen on", "address", s.opts.addr)

	var ready net.Listener = &readyListener{Listener: lis, base: &s.base}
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

type readyListener struct {
	net.Listener
	base *transport.Base
}

func (l *readyListener) Accept() (net.Conn, error) {
	l.base.MarkServing()
	return l.Listener.Accept()
}

// Stop stops the gRPC server: graceful first, forced close as the fallback | Stop 停止 gRPC 服务：先优雅停止，超时则强制关闭.
func (s *Server) Stop(ctx context.Context) error {
	return s.base.StopWith(ctx, func(_ context.Context) error {
		s.GracefulStop()
		return nil
	}, func() error {
		s.Server.Stop()
		return nil
	})
}

// Close stops the gRPC server and releases any pre-bound listener that never entered Serve.
// Close 停止 gRPC 服务并释放尚未进入 Serve 的预绑定监听器.
func (s *Server) Close() error {
	s.Server.Stop()
	return s.base.CloseUnservedListener()
}

// Ready returns a channel closed when Start prepares the listener and begins serving.
// Ready 返回在 Start 准备好监听器并开始服务时关闭的通道。
func (s *Server) Ready() <-chan struct{} { return s.base.Ready() }

// Health reports whether the server is actively serving | Health 报告服务是否处于运行中.
func (s *Server) Health() bool { return s.base.Health() }

// Endpoint return a real address to registry endpoint | Endpoint 返回用于注册的真实地址.
func (s *Server) Endpoint() (*url.URL, error) {
	return s.base.Endpoint(s.opts.network, s.opts.addr, "grpc", s.opts.tlsConf != nil, grpc.ErrServerStopped)
}

func (s *Server) setBaseContext(ctx context.Context) {
	if ctx == nil {
		s.baseCtx.Store(nil) //nolint:contextcheck // Nil explicitly clears the stored base context.
		return
	}
	s.baseCtx.Store(&ctx)
}

func (s *Server) baseContext() context.Context {
	if p := s.baseCtx.Load(); p != nil {
		return *p
	}
	return nil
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
	if len(s.headerKeys) == 0 {
		return ctx
	}
	inMD, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ctx
	}
	ctx, _ = server.ExtractHeaderMap(ctx, s.headerKeys, inMD)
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
// When cancel is set, Err() synchronously flushes base cancellation into the
// derived context so reading Err() between base and RPC cancellations latches
// base's cause without waiting for the asynchronous AfterFunc goroutine.
// mergedContext 使用 RPC 上下文的取消语义，并在取值缺失时回退到基础上下文；
// 若设置了 cancel，Err() 会同步将 base 取消原因写入派生上下文，避免等待异步 AfterFunc。
type mergedContext struct {
	context.Context
	fallback context.Context
	cancel   context.CancelCauseFunc
}

// Value checks the RPC context first, then the fallback context.
// Value 优先从 RPC 上下文取值，再从备用上下文取值。
func (m mergedContext) Value(key any) any {
	if v := m.Context.Value(key); v != nil {
		return v
	}
	return m.fallback.Value(key)
}

// Err synchronously propagates fallback cancellation into the derived context
// before returning the derived context's error.
// Err 在返回派生上下文错误前同步刷新 fallback 的取消状态与原因。
func (m mergedContext) Err() error {
	if m.cancel != nil && m.fallback.Err() != nil {
		m.cancel(context.Cause(m.fallback))
	}
	return m.Context.Err()
}

// attachBaseContext adds base values and cancellation to the RPC context while
// preserving the RPC deadline and latching whichever cancellation cause reaches
// the merged context first. Cancellation on rpcCtx propagates synchronously,
// whereas cancellation on base propagates asynchronously via context.AfterFunc
// (and is also flushed synchronously on Err). If base and rpcCtx are canceled
// back-to-back without waiting for propagation or calling Err, rpcCtx's cause
// may reach the merged context first. The returned cleanup function releases
// cancellation hooks.
// attachBaseContext 向 RPC 上下文补充基础上下文的值和取消信号，保留 RPC 截止时间，
// 并锁定最先传播到合并上下文的取消原因：rpcCtx 取消同步传播，base 取消经
// context.AfterFunc 异步传播（同时在 Err 中同步刷新）；若未等待传播或调用 Err 就
// 紧接着取消 rpcCtx，合并上下文可能记录到 rpcCtx 的原因。返回的清理函数用于释放取消回调。
func attachBaseContext(rpcCtx, base context.Context) (merged context.Context, release func()) {
	if base.Done() == nil {
		return mergedContext{Context: rpcCtx, fallback: base}, func() {}
	}
	derived, cancel := context.WithCancelCause(rpcCtx)
	stopAfter := context.AfterFunc(base, func() {
		cancel(context.Cause(base))
	})
	if base.Err() != nil {
		cancel(context.Cause(base))
	}
	return mergedContext{Context: derived, fallback: base, cancel: cancel}, func() {
		stopAfter()
		cancel(nil)
	}
}
