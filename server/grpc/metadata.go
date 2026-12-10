package grpc

import (
	"context"
	"maps"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/apus-run/gala/server"
)

// WithOutgoingMetadata wraps the connection used to construct a generated client.
// Each RPC materializes its own selection. Explicit gRPC metadata wins on collisions.
// WithOutgoingMetadata 包装创建客户端所用的连接。每次 RPC 独立注入本次选择的键，
// 调用方显式设置的同名 gRPC 元数据优先。
//
//	client := pb.NewGreeterClient(galagrpc.WithOutgoingMetadata(conn))
//	call := gala.ForwardRequestMetadata(ctx, gala.HeaderTraceID)
//	reply, err := client.SayHello(call, req)
func WithOutgoingMetadata(conn grpc.ClientConnInterface) grpc.ClientConnInterface {
	return metadataConn{conn}
}

type metadataConn struct{ grpc.ClientConnInterface }

// callContext builds a wire context for one RPC without publishing it back to the caller.
// callContext 仅为本次 RPC 生成传输上下文，调用方持有的上下文保留原值。
func callContext(ctx context.Context) (context.Context, bool) {
	outgoing := server.OutgoingMetadataFromContext(ctx)
	if len(outgoing) == 0 {
		return ctx, false
	}
	native, _ := metadata.FromOutgoingContext(ctx)
	for key := range native {
		delete(outgoing, strings.ToLower(key))
	}
	if len(outgoing) == 0 {
		return ctx, false
	}
	maps.Copy(outgoing, native)
	return metadata.NewOutgoingContext(ctx, metadata.MD(outgoing)), true
}

func (c metadataConn) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	wire, _ := callContext(ctx)
	return c.ClientConnInterface.Invoke(wire, method, args, reply, opts...)
}

func (c metadataConn) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	wire, injected := callContext(ctx)
	stream, err := c.ClientConnInterface.NewStream(wire, desc, method, opts...)
	if err != nil || !injected {
		return stream, err
	}
	// Preserve the live stream's cancellation and values, exposing only caller-owned native metadata.
	// 保留流的取消信号与上下文值，仅向调用方暴露其显式设置的原生元数据。
	native, _ := metadata.FromOutgoingContext(ctx)
	return clientStream{ClientStream: stream, native: native}, nil
}

type clientStream struct {
	grpc.ClientStream
	native metadata.MD
}

func (s clientStream) Context() context.Context {
	return metadata.NewOutgoingContext(s.ClientStream.Context(), s.native)
}
