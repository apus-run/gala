package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc"
)

func TestDefaultAndCustomTimeouts(t *testing.T) {
	noopHandler := func(context.Context, *runtime.ServeMux, *grpc.ClientConn) error { return nil }

	srv, err := NewServer(context.Background(), WithRegisterServiceHandlers(noopHandler))
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	if srv.ReadTimeout != 5*time.Second || srv.WriteTimeout != 0 ||
		srv.IdleTimeout != 60*time.Second || srv.MaxHeaderBytes != 1<<20 {
		t.Fatalf("unexpected default timeouts: read=%v write=%v idle=%v header=%d",
			srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout, srv.MaxHeaderBytes)
	}

	srv2, err := NewServer(context.Background(),
		WithRegisterServiceHandlers(noopHandler),
		WithReadTimeout(2*time.Second),
		WithWriteTimeout(4*time.Second),
		WithIdleTimeout(8*time.Second),
		WithMaxHeaderBytes(4096),
		WithShutdownFunc(nil),
	)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	if srv2.ReadTimeout != 2*time.Second || srv2.WriteTimeout != 4*time.Second ||
		srv2.IdleTimeout != 8*time.Second || srv2.MaxHeaderBytes != 4096 {
		t.Fatalf("unexpected custom timeouts: read=%v write=%v idle=%v header=%d",
			srv2.ReadTimeout, srv2.WriteTimeout, srv2.IdleTimeout, srv2.MaxHeaderBytes)
	}
}
