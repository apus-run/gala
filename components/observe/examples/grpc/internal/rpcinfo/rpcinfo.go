// Package rpcinfo 是 tracinggrpc 和 metricsgrpc 共用的小工具。
package rpcinfo

import (
	"context"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// 属性名遵循 OpenTelemetry RPC 语义约定。
const (
	AttrSystem     = "rpc.system"
	AttrService    = "rpc.service"
	AttrMethod     = "rpc.method"
	AttrStatusCode = "rpc.grpc.status_code"
)

// Split 把 "/pkg.Service/Method" 拆成 ("pkg.Service", "Method")。
func Split(fullMethod string) (service, method string) {
	s := strings.TrimPrefix(fullMethod, "/")
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		return s[:i], s[i+1:]
	}
	return "unknown", s
}

// SpanName 返回 "pkg.Service/Method"（OTel 语义约定的 span 名）。
func SpanName(fullMethod string) string { return strings.TrimPrefix(fullMethod, "/") }

// Code 与 gRPC 服务端一致，优先保留显式状态码，再转换 context 错误。
func Code(err error) codes.Code {
	if s, ok := status.FromError(err); ok {
		return s.Code()
	}
	return status.FromContextError(err).Code()
}

// NewClientStream 在流结束或创建失败时调用 finish，一次 RPC 只记录一次。
func NewClientStream(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, finish func(error), opts ...grpc.CallOption) (grpc.ClientStream, error) {
	var once sync.Once
	end := func(err error) { once.Do(func() { finish(err) }) }
	// 内层拦截器先结束，metrics 可以在外层 span 结束前记录 exemplar。
	opts = append([]grpc.CallOption{grpc.OnFinish(end)}, opts...)
	stream, err := streamer(ctx, desc, cc, method, opts...)
	if err != nil {
		end(err) // 流创建之前就返回的错误可能不会触发 OnFinish。
		return nil, err
	}
	return stream, nil
}

// ServerError 报告某个状态码在服务端是否算错误（OTel 语义约定）：
// 只有表示服务端故障的状态码才算，NotFound、InvalidArgument 等是调用方的问题。
func ServerError(c codes.Code) bool {
	switch c {
	case codes.Unknown, codes.DeadlineExceeded, codes.Unimplemented,
		codes.Internal, codes.Unavailable, codes.DataLoss:
		return true
	}
	return false
}
