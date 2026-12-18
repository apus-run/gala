package grpc

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

type testBaseKey struct{}

type stubServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s stubServerStream) Context() context.Context { return s.ctx }

func TestBaseContextInterceptors(t *testing.T) {
	base, cancelBase := context.WithCancel(context.WithValue(context.Background(), testBaseKey{}, "from-app"))
	defer cancelBase()

	srv := NewServer(WithBaseContext(base))

	t.Run("unary propagates value and cancellation", func(t *testing.T) {
		var gotVal any
		var canceled bool

		_, err := srv.baseContextUnaryInterceptor(context.Background(), nil, nil, func(ctx context.Context, _ any) (any, error) {
			gotVal = ctx.Value(testBaseKey{})
			cancelBase()
			select {
			case <-ctx.Done():
				canceled = true
			case <-time.After(time.Second):
			}
			return struct{}{}, nil
		})
		if err != nil {
			t.Fatalf("interceptor error = %v", err)
		}
		if gotVal != "from-app" {
			t.Fatalf("got base value %v, want from-app", gotVal)
		}
		if !canceled {
			t.Fatal("expected unary RPC context to cancel when baseCtx cancels")
		}
	})

	t.Run("stream propagates value", func(t *testing.T) {
		srv2 := NewServer(WithBaseContext(context.WithValue(context.Background(), testBaseKey{}, "stream-app")))
		var gotVal any
		err := srv2.baseContextStreamInterceptor(nil, stubServerStream{ctx: context.Background()}, nil, func(_ any, ss grpc.ServerStream) error {
			gotVal = ss.Context().Value(testBaseKey{})
			return nil
		})
		if err != nil {
			t.Fatalf("stream interceptor error = %v", err)
		}
		if gotVal != "stream-app" {
			t.Fatalf("got stream base value %v, want stream-app", gotVal)
		}
	})
}

// registrationGate pauses grpc-go while it inspects the listener, before its first Accept.
// registrationGate 在 grpc-go 检查监听器时暂停，此时尚未进入首次 Accept。
type registrationGate struct {
	net.Listener
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (l *registrationGate) Addr() net.Addr {
	if l.entered != nil {
		l.once.Do(func() { close(l.entered); <-l.release })
	}
	return l.Listener.Addr()
}

// TestReadyAfterListenerRegistration checks the exact window between binding and serving.
// TestReadyAfterListenerRegistration 验证监听端口绑定之后、开始服务之前不会提前报告就绪。
func TestReadyAfterListenerRegistration(t *testing.T) {
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	gate := &registrationGate{Listener: lis}
	srv := NewServer(WithListener(gate), WithAddress(lis.Addr().String()))
	if _, err := srv.Endpoint(); err != nil {
		t.Fatal(err)
	}
	gate.entered, gate.release = make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Start(ctx) }()
	select {
	case <-gate.entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case <-srv.Ready():
		t.Error("ready before listener registration")
	default:
	}
	if srv.Health() {
		t.Error("healthy before listener registration")
	}
	close(gate.release)
	select {
	case <-srv.Ready():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := srv.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

// TestConfiguredBaseOnLiveRPC checks value precedence and configured cancellation after Start.
// TestConfiguredBaseOnLiveRPC 通过真实 RPC 验证 Start 后的取值优先级和配置上下文的取消信号。
func TestConfiguredBaseOnLiveRPC(t *testing.T) {
	type key string
	base := context.WithValue(context.Background(), key("base"), "configured")
	base = context.WithValue(base, key("both"), "base")
	base, cancelBase := context.WithCancel(base)
	defer cancelBase()
	start := context.WithValue(t.Context(), key("both"), "start")
	start = context.WithValue(start, key("rpc"), "start")
	ctx, cancel := context.WithTimeout(start, 4*time.Second)
	defer cancel()
	observed := make(chan [3]any, 1)
	cancelled := make(chan error, 1)
	srv := NewServer(WithAddress("127.0.0.1:0"), WithBaseContext(base), WithGrpcOptions(
		grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
			return next(context.WithValue(ctx, key("rpc"), "rpc"), req)
		}),
		grpc.ChainUnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
			observed <- [3]any{ctx.Value(key("base")), ctx.Value(key("both")), ctx.Value(key("rpc"))}
			<-ctx.Done()
			cancelled <- ctx.Err()
			return nil, ctx.Err()
		}),
	))
	healthpb.RegisterHealthServer(srv.Server, health.NewServer())
	endpoint, err := srv.Endpoint()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Start(ctx) }()
	defer func() {
		cancelBase()
		if stopErr := srv.Stop(ctx); stopErr != nil {
			t.Error(stopErr)
		}
		if startErr := <-done; startErr != nil {
			t.Error(startErr)
		}
	}()
	select {
	case <-srv.Ready():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	conn, err := grpc.NewClient(endpoint.Host, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	go func() { _, _ = healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{}) }()
	select {
	case got := <-observed:
		if got != [3]any{"configured", "start", "rpc"} {
			t.Errorf("context values = %v", got)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cancelBase()
	select {
	case err := <-cancelled:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("configured cancellation did not reach RPC")
	}
}

// TestStartAfterStopReturnsNil verifies that calling Stop before Start enters
// Serve causes Start to return nil instead of grpc.ErrServerStopped.
// TestStartAfterStopReturnsNil 验证在进入 Serve 前触发正常 Stop 时，Start 返回 nil
// 而非 grpc.ErrServerStopped。
func TestStartAfterStopReturnsNil(t *testing.T) {
	srv := NewServer(WithAddress("127.0.0.1:0"))
	if err := srv.Stop(context.Background()); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start() after Stop = %v, want nil", err)
	}
}

// TestStartConcurrentStopNoNilServe exercises concurrent Start and Stop with a
// pre-bound listener so Start never hands a nil listener to grpc.Server.Serve.
// TestStartConcurrentStopNoNilServe 并发执行 Start 与 Stop（含预绑定监听器），
// 验证 Start 不会将 nil 监听器传给 grpc.Server.Serve。
func TestStartConcurrentStopNoNilServe(t *testing.T) {
	for range 20 {
		srv := NewServer(WithAddress("127.0.0.1:0"))
		if _, err := srv.Endpoint(); err != nil {
			t.Fatal(err)
		}
		startDone := make(chan error, 1)
		stopDone := make(chan error, 1)
		go func() { startDone <- srv.Start(context.Background()) }()
		go func() { stopDone <- srv.Stop(context.Background()) }()
		if err := <-stopDone; err != nil {
			t.Fatalf("Stop() = %v", err)
		}
		if err := <-startDone; err != nil {
			t.Fatalf("Start() = %v, want nil", err)
		}
	}
}

func TestAttachBaseContextLazyCancelSemantics(t *testing.T) {
	t.Run("preserves rpc deadline and err", func(t *testing.T) {
		base, cancelBase := context.WithCancel(context.Background())
		defer cancelBase()
		rpcCtx, cancelRPC := context.WithTimeout(context.Background(), time.Second)
		defer cancelRPC()

		ctx, release := attachBaseContext(rpcCtx, base)
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("expected rpc deadline to be preserved")
		}
		if ctx.Err() != nil {
			t.Fatalf("Err() = %v, want nil", ctx.Err())
		}
		d1, d2 := ctx.Done(), ctx.Done()
		if d1 != d2 {
			t.Fatal("expected stable Done() channel")
		}
		cancelRPC()
		<-d1
		if ctx.Err() != context.Canceled {
			t.Fatalf("Err() after rpc cancel = %v, want context.Canceled", ctx.Err())
		}
		release()
	})

	t.Run("Done after release returns closed channel and Err is Canceled", func(t *testing.T) {
		base, cancelBase := context.WithCancel(context.Background())
		defer cancelBase()
		rpcCtx, cancelRPC := context.WithCancel(context.Background())
		defer cancelRPC()

		ctx, release := attachBaseContext(rpcCtx, base)
		release()
		if ctx.Err() != context.Canceled {
			t.Fatalf("Err() after release = %v, want context.Canceled", ctx.Err())
		}
		select {
		case <-ctx.Done():
		default:
			t.Fatal("Done() after release should be closed")
		}
	})

	t.Run("already canceled base propagates immediately", func(t *testing.T) {
		base, cancelBase := context.WithCancel(context.Background())
		cancelBase()
		rpcCtx, cancelRPC := context.WithCancel(context.Background())
		defer cancelRPC()

		ctx, release := attachBaseContext(rpcCtx, base)
		defer release()
		if ctx.Err() != context.Canceled {
			t.Fatalf("Err() = %v, want context.Canceled", ctx.Err())
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("Done() did not close for already canceled base")
		}
	})
}
