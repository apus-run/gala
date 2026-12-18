package grpc

import (
	"context"
	"slices"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/apus-run/gala/server"
)

// TestInterceptors_ExtractRequestMetadata verifies unary and stream metadata extraction and disabling it.
// TestInterceptors_ExtractRequestMetadata 验证一元、流式 RPC 的元数据提取和禁用行为。
func TestInterceptors_ExtractRequestMetadata(t *testing.T) {
	srv := NewServer()
	inCtx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		server.HeaderTraceID, "trace-grpc-1",
		server.HeaderTraceID, "trace-grpc-2",
		server.HeaderUserID, "user-99",
	))

	t.Run("unary", func(t *testing.T) {
		var gotTrace, gotUser, gotColor string
		_, err := srv.baseContextUnaryInterceptor(inCtx, nil, nil, func(ctx context.Context, _ any) (any, error) {
			gotTrace = server.GetTraceID(ctx)
			gotUser = server.GetUserID(ctx)
			gotColor = server.GetColorTag(ctx)
			return struct{}{}, nil
		})
		if err != nil {
			t.Fatalf("unary interceptor error = %v", err)
		}
		if gotTrace != "trace-grpc-1" || gotUser != "user-99" || gotColor != "" {
			t.Fatalf("got trace=%q user=%q color=%q", gotTrace, gotUser, gotColor)
		}
	})

	t.Run("stream", func(t *testing.T) {
		var gotTrace string
		err := srv.baseContextStreamInterceptor(nil, stubServerStream{ctx: inCtx}, nil, func(_ any, ss grpc.ServerStream) error { //nolint:contextcheck // Stream context is provided by the test stream.
			gotTrace = server.GetTraceID(ss.Context())
			if got := server.GetRequestMetadataValues(ss.Context(), server.HeaderTraceID); !slices.Equal(got, []string{"trace-grpc-1", "trace-grpc-2"}) {
				t.Errorf("stream trace values = %q", got)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("stream interceptor error = %v", err)
		}
		if gotTrace != "trace-grpc-1" {
			t.Fatalf("got trace=%q, want trace-grpc-1", gotTrace)
		}
	})

	t.Run("custom header casing", func(t *testing.T) {
		custom := NewServer(WithMetadataHeaders("X-Tenant-ID"))
		incoming := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-tenant-id", "first", "x-tenant-id", "second"))
		_, err := custom.baseContextUnaryInterceptor(incoming, nil, nil, func(ctx context.Context, _ any) (any, error) {
			if got := server.GetRequestMetadataValues(ctx, "X-Tenant-ID"); !slices.Equal(got, []string{"first", "second"}) {
				t.Errorf("unary tenant values = %q", got)
			}
			for _, key := range []string{"X-Tenant-ID", "x-tenant-id", "X-TENANT-ID"} {
				if got := server.GetRequestMetadata(ctx, key); got != "first" {
					t.Errorf("metadata[%q] = %q, want first", key, got)
				}
			}
			return struct{}{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("disabled", func(t *testing.T) {
		srvDisabled := NewServer(WithMetadataHeaders()) //nolint:contextcheck // Exercise the server interceptor with metadata disabled.
		var hasMD bool
		_, err := srvDisabled.baseContextUnaryInterceptor(inCtx, nil, nil, func(ctx context.Context, _ any) (any, error) {
			_, hasMD = server.RequestMetadataFromContext(ctx)
			return struct{}{}, nil
		})
		if err != nil {
			t.Fatalf("unary interceptor error = %v", err)
		}
		if hasMD {
			t.Fatal("expected metadata extraction to be disabled")
		}
	})
}
