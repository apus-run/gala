package grpc

import (
	"context"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/apus-run/gala/server"
)

func BenchmarkUnaryInterceptor_NoBaseCtx_NoMetadata(b *testing.B) {
	srv := NewServer(WithDisableReflection(true))
	ctx := b.Context()
	handler := func(ctx context.Context, req any) (any, error) { return req, nil }
	info := &grpc.UnaryServerInfo{FullMethod: "/test.Svc/Ping"}

	b.ReportAllocs()
	for b.Loop() {
		_, _ = srv.baseContextUnaryInterceptor(ctx, nil, info, handler)
	}
}

func BenchmarkUnaryInterceptor_WithCancelBaseCtx_NoMetadata(b *testing.B) {
	baseCtx, cancel := context.WithCancel(b.Context())
	defer cancel()
	srv := NewServer(WithDisableReflection(true), WithBaseContext(baseCtx))
	ctx := context.Background()
	handler := func(ctx context.Context, req any) (any, error) { return req, nil }
	info := &grpc.UnaryServerInfo{FullMethod: "/test.Svc/Ping"}

	b.ReportAllocs()
	for b.Loop() {
		_, _ = srv.baseContextUnaryInterceptor(ctx, nil, info, handler)
	}
}

func BenchmarkUnaryInterceptor_WithCancelBaseCtx_ThreeMetadata(b *testing.B) {
	baseCtx, cancel := context.WithCancel(b.Context())
	defer cancel()
	srv := NewServer(WithDisableReflection(true), WithBaseContext(baseCtx))
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		server.HeaderTraceID, "trace-123",
		server.HeaderUserID, "user-456",
		server.HeaderColorTag, "canary",
	))
	handler := func(ctx context.Context, req any) (any, error) { return req, nil }
	info := &grpc.UnaryServerInfo{FullMethod: "/test.Svc/Ping"}

	b.ReportAllocs()
	for b.Loop() {
		_, _ = srv.baseContextUnaryInterceptor(ctx, nil, info, handler)
	}
}

func BenchmarkUnaryInterceptor_Parallel_WithCancelBaseCtx_ThreeMetadata(b *testing.B) {
	baseCtx, cancel := context.WithCancel(b.Context())
	defer cancel()
	srv := NewServer(WithDisableReflection(true), WithBaseContext(baseCtx))
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		server.HeaderTraceID, "trace-123",
		server.HeaderUserID, "user-456",
		server.HeaderColorTag, "canary",
	))
	handler := func(ctx context.Context, req any) (any, error) { return req, nil }
	info := &grpc.UnaryServerInfo{FullMethod: "/test.Svc/Ping"}

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = srv.baseContextUnaryInterceptor(ctx, nil, info, handler)
		}
	})
}

func BenchmarkUnaryInterceptor_Parallel_ValueOnlyBaseCtx_ThreeMetadata(b *testing.B) {
	type ctxKey struct{}
	baseCtx := context.WithValue(context.Background(), ctxKey{}, "val")
	srv := NewServer(WithDisableReflection(true), WithBaseContext(baseCtx))
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		server.HeaderTraceID, "trace-123",
		server.HeaderUserID, "user-456",
		server.HeaderColorTag, "canary",
	))
	handler := func(ctx context.Context, req any) (any, error) { return req, nil }
	info := &grpc.UnaryServerInfo{FullMethod: "/test.Svc/Ping"}

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = srv.baseContextUnaryInterceptor(ctx, nil, info, handler)
		}
	})
}
