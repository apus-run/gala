// Package tracinggrpc 为 gRPC 提供链路追踪拦截器，只依赖 tracing 接口（思路同 go-grpc-middleware v2 的 providers）。
//
//	srv := grpc.NewServer(
//		grpc.ChainUnaryInterceptor(tracinggrpc.UnaryServerInterceptor(), metricsgrpc.UnaryServerInterceptor()),
//		grpc.ChainStreamInterceptor(tracinggrpc.StreamServerInterceptor(), metricsgrpc.StreamServerInterceptor()),
//	)
//	conn, _ := grpc.NewClient(addr,
//		grpc.WithChainUnaryInterceptor(tracinggrpc.UnaryClientInterceptor(), metricsgrpc.UnaryClientInterceptor()),
//		grpc.WithChainStreamInterceptor(tracinggrpc.StreamClientInterceptor(), metricsgrpc.StreamClientInterceptor()))
//
// tracing 放在前面（外层），metrics 记录时 ctx 里已有 span，exemplar 才能关联。
package tracinggrpc

import (
	"context"
	"log/slog"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/apus-run/gala/components/observe/examples/grpc/internal/rpcinfo"
	"github.com/apus-run/gala/components/observe/tracing"
)

const scope = "github.com/apus-run/gala/components/observe/examples/grpc/tracinggrpc"

// MetadataCarrier 让 gRPC metadata 满足 tracing.Carrier。
type MetadataCarrier metadata.MD

func (c MetadataCarrier) Get(k string) string {
	if v := metadata.MD(c).Get(k); len(v) > 0 {
		return v[0]
	}
	return ""
}
func (c MetadataCarrier) Set(k, v string) { metadata.MD(c).Set(k, v) }
func (c MetadataCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	return keys
}

type config struct {
	tp      tracing.TracerProvider
	prop    tracing.Propagator
	filters []func(fullMethod string) bool
}

// Option 配置拦截器；不传时跟随 tracing 的全局设置。
type Option func(*config)

func WithTracerProvider(tp tracing.TracerProvider) Option {
	return func(c *config) {
		if tp != nil {
			c.tp = tp
		}
	}
}
func WithPropagator(p tracing.Propagator) Option {
	return func(c *config) {
		if p != nil {
			c.prop = p
		}
	}
}

// WithFilter 添加过滤器：任一过滤器返回 false 的方法不创建 span（例如健康检查、反射服务）。
func WithFilter(f func(fullMethod string) bool) Option {
	return func(c *config) {
		if f != nil {
			c.filters = append(c.filters, f)
		}
	}
}

func newConfig(opts []Option) *config {
	c := &config{tp: tracing.GlobalTracerProvider(), prop: tracing.GlobalPropagator()}
	for _, o := range opts {
		o(c)
	}
	return c
}

func (c *config) skip(fullMethod string) bool {
	for _, f := range c.filters {
		if !f(fullMethod) {
			return true
		}
	}
	return false
}

func attrs(fullMethod string) tracing.SpanOption {
	svc, m := rpcinfo.Split(fullMethod)
	return tracing.WithAttrs(
		slog.String(rpcinfo.AttrSystem, "grpc"),
		slog.String(rpcinfo.AttrService, svc),
		slog.String(rpcinfo.AttrMethod, m),
	)
}

// finish 记录状态码并结束 span。server 为 true 时只有服务端故障类状态码才算错误。
func finish(span tracing.Span, err error, server bool) {
	code := rpcinfo.Code(err)
	span.SetAttributes(slog.Int(rpcinfo.AttrStatusCode, int(code)))
	if code != codes.OK && (!server || rpcinfo.ServerError(code)) {
		span.RecordError(err)
	}
	span.End()
}

// ---- server ----

func (c *config) extract(ctx context.Context) context.Context {
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		return c.prop.Extract(ctx, MetadataCarrier(md))
	}
	return ctx
}

func (c *config) startServer(ctx context.Context, fullMethod string) (context.Context, tracing.Span) {
	return c.tp.Tracer(scope).Start(ctx, rpcinfo.SpanName(fullMethod),
		tracing.WithSpanKind(tracing.SpanKindServer), attrs(fullMethod))
}

func UnaryServerInterceptor(opts ...Option) grpc.UnaryServerInterceptor {
	c := newConfig(opts)
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
		ctx = c.extract(ctx)
		if c.skip(info.FullMethod) {
			return handler(ctx, req)
		}
		ctx, span := c.startServer(ctx, info.FullMethod)
		defer func() {
			if v := recover(); v != nil {
				finish(span, status.Errorf(codes.Internal, "panic: %v", v), true)
				panic(v)
			}
			finish(span, err, true)
		}()
		return handler(ctx, req)
	}
}

func StreamServerInterceptor(opts ...Option) grpc.StreamServerInterceptor {
	c := newConfig(opts)
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
		ctx := c.extract(ss.Context())
		if c.skip(info.FullMethod) {
			return handler(srv, &serverStream{ServerStream: ss, ctx: ctx})
		}
		ctx, span := c.startServer(ctx, info.FullMethod)
		defer func() {
			if v := recover(); v != nil {
				finish(span, status.Errorf(codes.Internal, "panic: %v", v), true)
				panic(v)
			}
			finish(span, err, true)
		}()
		return handler(srv, &serverStream{ServerStream: ss, ctx: ctx})
	}
}

type serverStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *serverStream) Context() context.Context { return s.ctx }

// ---- client ----

func (c *config) startClient(ctx context.Context, method string) (context.Context, tracing.Span) {
	return c.tp.Tracer(scope).Start(ctx, rpcinfo.SpanName(method),
		tracing.WithSpanKind(tracing.SpanKindClient), attrs(method))
}

func (c *config) inject(ctx context.Context) context.Context {
	md, ok := metadata.FromOutgoingContext(ctx) // gRPC 返回独立的副本。
	if !ok {
		md = metadata.MD{}
	}
	c.prop.Inject(ctx, MetadataCarrier(md))
	return metadata.NewOutgoingContext(ctx, md)
}

func UnaryClientInterceptor(opts ...Option) grpc.UnaryClientInterceptor {
	c := newConfig(opts)
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, callOpts ...grpc.CallOption) error {
		if c.skip(method) {
			return invoker(c.inject(ctx), method, req, reply, cc, callOpts...)
		}
		ctx, span := c.startClient(ctx, method)
		err := invoker(c.inject(ctx), method, req, reply, cc, callOpts...)
		finish(span, err, false)
		return err
	}
}

// StreamClientInterceptor 在 gRPC 确认流结束时结束客户端 span。
func StreamClientInterceptor(opts ...Option) grpc.StreamClientInterceptor {
	c := newConfig(opts)
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, callOpts ...grpc.CallOption) (grpc.ClientStream, error) {
		if c.skip(method) {
			return streamer(c.inject(ctx), desc, cc, method, callOpts...)
		}
		ctx, span := c.startClient(ctx, method)
		return rpcinfo.NewClientStream(c.inject(ctx), desc, cc, method, streamer, func(err error) {
			finish(span, err, false)
		}, callOpts...)
	}
}
