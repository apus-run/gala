// Package metricsgrpc 为 gRPC 提供指标拦截器，只依赖 metrics 接口。
//
// 指标名遵循 OpenTelemetry RPC 语义约定，Prometheus 中为：
//
//	rpc_server_call_duration_seconds{rpc_system,rpc_service,rpc_method,rpc_grpc_status_code}
//	rpc_client_call_duration_seconds{...}
//
// 和 tracinggrpc 一起用时放在它后面（里层），用法见 tracinggrpc 的包文档。
package metricsgrpc

import (
	"context"
	"log/slog"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/apus-run/gala/components/observe/examples/grpc/internal/rpcinfo"
	"github.com/apus-run/gala/components/observe/metrics"
)

const scope = "github.com/apus-run/gala/components/observe/examples/grpc/metricsgrpc"

// RPC 耗时分桶（秒），与 HTTP 一致。
var durationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10}

type config struct {
	mp      metrics.MeterProvider
	filters []func(fullMethod string) bool
}

// Option 配置拦截器；不传时跟随 metrics 的全局设置。
type Option func(*config)

func WithMeterProvider(mp metrics.MeterProvider) Option {
	return func(c *config) {
		if mp != nil {
			c.mp = mp
		}
	}
}

// WithFilter 添加过滤器：任一过滤器返回 false 的方法不记录指标。
func WithFilter(f func(fullMethod string) bool) Option {
	return func(c *config) {
		if f != nil {
			c.filters = append(c.filters, f)
		}
	}
}

func newConfig(opts []Option) *config {
	c := &config{mp: metrics.GlobalMeterProvider()}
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

func (c *config) histogram(name, desc string) metrics.Histogram {
	return c.mp.Meter(scope).Histogram(name,
		metrics.WithUnit("s"),
		metrics.WithDescription(desc),
		metrics.WithLabels(rpcinfo.AttrSystem, rpcinfo.AttrService, rpcinfo.AttrMethod, rpcinfo.AttrStatusCode),
		metrics.WithBuckets(durationBuckets...),
	)
}

func record(ctx context.Context, h metrics.Histogram, fullMethod string, start time.Time, err error) {
	svc, m := rpcinfo.Split(fullMethod)
	h.Record(ctx, time.Since(start).Seconds(),
		slog.String(rpcinfo.AttrSystem, "grpc"),
		slog.String(rpcinfo.AttrService, svc),
		slog.String(rpcinfo.AttrMethod, m),
		slog.Int(rpcinfo.AttrStatusCode, int(rpcinfo.Code(err))),
	)
}

func (c *config) server() metrics.Histogram {
	return c.histogram("rpc.server.call.duration", "Duration of gRPC server calls.")
}

func (c *config) client() metrics.Histogram {
	return c.histogram("rpc.client.call.duration", "Duration of gRPC client calls.")
}

func UnaryServerInterceptor(opts ...Option) grpc.UnaryServerInterceptor {
	c := newConfig(opts)
	h := c.server()
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
		if c.skip(info.FullMethod) {
			return handler(ctx, req)
		}
		start := time.Now()
		defer func() {
			if v := recover(); v != nil {
				record(ctx, h, info.FullMethod, start, status.Error(codes.Internal, "panic"))
				panic(v)
			}
			record(ctx, h, info.FullMethod, start, err)
		}()
		return handler(ctx, req)
	}
}

func StreamServerInterceptor(opts ...Option) grpc.StreamServerInterceptor {
	c := newConfig(opts)
	h := c.server()
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
		if c.skip(info.FullMethod) {
			return handler(srv, ss)
		}
		start := time.Now()
		defer func() {
			if v := recover(); v != nil {
				record(ss.Context(), h, info.FullMethod, start, status.Error(codes.Internal, "panic"))
				panic(v)
			}
			record(ss.Context(), h, info.FullMethod, start, err)
		}()
		return handler(srv, ss)
	}
}

func UnaryClientInterceptor(opts ...Option) grpc.UnaryClientInterceptor {
	c := newConfig(opts)
	h := c.client()
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, callOpts ...grpc.CallOption) error {
		if c.skip(method) {
			return invoker(ctx, method, req, reply, cc, callOpts...)
		}
		start := time.Now()
		err := invoker(ctx, method, req, reply, cc, callOpts...)
		record(ctx, h, method, start, err)
		return err
	}
}

// StreamClientInterceptor 在 gRPC 确认流结束时记录耗时。
func StreamClientInterceptor(opts ...Option) grpc.StreamClientInterceptor {
	c := newConfig(opts)
	h := c.client()
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, callOpts ...grpc.CallOption) (grpc.ClientStream, error) {
		if c.skip(method) {
			return streamer(ctx, desc, cc, method, callOpts...)
		}
		start := time.Now()
		return rpcinfo.NewClientStream(ctx, desc, cc, method, streamer, func(err error) {
			record(ctx, h, method, start, err)
		}, callOpts...)
	}
}
