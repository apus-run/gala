package gala

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/apus-run/gala/server"
	"github.com/apus-run/gala/server/gateway"
	galagrpc "github.com/apus-run/gala/server/grpc"
	galahttp "github.com/apus-run/gala/server/http"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

type readyTransport interface {
	server.Server
	server.Readier
	server.Endpointer
}

// TestInFlightDrain holds a real request across Stop and releases it during the drain window.
// TestInFlightDrain 让真实请求跨越 Stop，并在排空期间放行。
func TestInFlightDrain(t *testing.T) {
	for _, protocol := range []string{"http", "grpc", "gateway"} {
		t.Run(protocol, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			entered, release := make(chan struct{}), make(chan struct{})
			wait := func(ctx context.Context) error {
				close(entered)
				<-release
				return ctx.Err()
			}
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := wait(r.Context()); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			})
			var srv readyTransport
			switch protocol {
			case "http":
				srv = galahttp.NewServer(galahttp.WithAddress("127.0.0.1:0"), galahttp.WithHandler(handler))
			case "gateway":
				gw, err := gateway.NewServer(ctx, gateway.WithAddress("127.0.0.1:0"), gateway.WithRegisterServiceHandlers(func(_ context.Context, mux *runtime.ServeMux, _ *grpc.ClientConn) error {
					return mux.HandlePath("GET", "/", func(w http.ResponseWriter, r *http.Request, _ map[string]string) { handler.ServeHTTP(w, r) })
				}))
				if err != nil {
					t.Fatal(err)
				}
				srv = gw
			case "grpc":
				rpc := galagrpc.NewServer(galagrpc.WithAddress("127.0.0.1:0"), galagrpc.WithGrpcOptions(grpc.ChainUnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
					if err := wait(ctx); err != nil {
						return nil, err
					}
					return next(ctx, req)
				})))
				healthpb.RegisterHealthServer(rpc.Server, health.NewServer())
				srv = rpc
			}
			app := New(WithServers(srv), WithStopTimeout(time.Second))
			done := make(chan error, 1)
			go func() { done <- app.Run() }()
			waitForSignal(t, srv.Ready(), "listener ready")
			endpoint, err := srv.Endpoint()
			if err != nil {
				t.Fatal(err)
			}
			response := make(chan error, 1)
			go func() {
				if protocol == "grpc" {
					conn, err := grpc.NewClient(endpoint.Host, grpc.WithTransportCredentials(insecure.NewCredentials()))
					if err == nil {
						defer conn.Close()
						_, err = healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
					}
					response <- err
					return
				}
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), http.NoBody)
				if err == nil {
					var resp *http.Response
					resp, err = http.DefaultClient.Do(req)
					if err == nil {
						defer resp.Body.Close()
						if resp.StatusCode != http.StatusNoContent {
							b, _ := io.ReadAll(resp.Body)
							err = errors.New(resp.Status + ": " + string(b))
						}
					}
				}
				response <- err
			}()
			waitForSignal(t, entered, "handler entry")
			if err := app.Stop(); err != nil {
				t.Error(err)
			}
			close(release)
			if err := waitRun(t, response); err != nil {
				t.Errorf("in-flight request: %v", err)
			}
			if err := waitRun(t, done); err != nil {
				t.Errorf("Run: %v", err)
			}
		})
	}
}

// TestTLSFailureNeverReady verifies failed TLS setup leaves neither a readiness signal nor an open listener.
// TestTLSFailureNeverReady 验证 TLS 初始化失败时不发出就绪信号，并释放监听端口。
func TestTLSFailureNeverReady(t *testing.T) {
	for _, name := range []string{"http", "gateway"} {
		t.Run(name, func(t *testing.T) {
			lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer lis.Close()
			var srv readyTransport
			if name == "http" {
				srv = galahttp.NewServer(galahttp.WithListener(lis), galahttp.WithTlsConfig(&tls.Config{}))
			} else {
				gw, gatewayErr := gateway.NewServer(t.Context(), gateway.WithListener(lis), gateway.WithTLSConf(&tls.Config{}), gateway.WithRegisterServiceHandlers(func(context.Context, *runtime.ServeMux, *grpc.ClientConn) error { return nil }))
				if gatewayErr != nil {
					t.Fatal(gatewayErr)
				}
				srv = gw
			}
			if startErr := srv.Start(t.Context()); startErr == nil {
				t.Fatal("missing certificate accepted")
			}
			select {
			case <-srv.Ready():
				t.Fatal("ready after TLS failure")
			default:
			}
			rebound, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", lis.Addr().String())
			if err != nil {
				t.Fatalf("listener not released: %v", err)
			}
			rebound.Close()
		})
	}
}

// TestForcedHTTPDrain bounds a handler that can only finish after request cancellation.
// TestForcedHTTPDrain 验证耗尽排空预算时取消请求，并将超时错误报告给 Run。
func TestForcedHTTPDrain(t *testing.T) {
	entered, finished := make(chan struct{}), make(chan struct{})
	srv := galahttp.NewServer(galahttp.WithAddress("127.0.0.1:0"), galahttp.WithHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
		close(finished)
	})))
	app := New(WithServers(srv), WithStopTimeout(30*time.Millisecond))
	done := make(chan error, 1)
	go func() { done <- app.Run() }()
	waitForSignal(t, srv.Ready(), "HTTP readiness")
	endpoint, err := srv.Endpoint()
	if err != nil {
		t.Fatal(err)
	}
	callDone := make(chan struct{})
	go func() {
		defer close(callDone)
		client := http.Client{Timeout: 3 * time.Second}
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint.String(), http.NoBody)
		if reqErr != nil {
			t.Error(reqErr)
			return
		}
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	waitForSignal(t, entered, "HTTP handler")
	if err := app.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := waitRun(t, done); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run = %v, want drain deadline", err)
	}
	waitForSignal(t, finished, "forced request cancellation")
	waitForSignal(t, callDone, "HTTP client")
}

// TestBeforeStartRollback verifies cleanup and reuse of the configured port on hook failure.
// TestBeforeStartRollback 验证启动钩子失败时执行清理，且配置端口可立即复用。
func TestBeforeStartRollback(t *testing.T) {
	probe, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	if closeErr := probe.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	startup := errors.New("before start")
	cleanup := errors.New("after stop")
	var sequence []string
	app := New(WithServers(galahttp.NewServer(galahttp.WithAddress(addr))),
		BeforeStart(func(context.Context) error { sequence = append(sequence, "open"); return nil }),
		BeforeStart(func(context.Context) error { return startup }),
		BeforeStop(func(context.Context) error { sequence = append(sequence, "before stop"); return nil }),
		AfterStop(func(context.Context) error { sequence = append(sequence, "after stop"); return cleanup }))
	if runErr := app.Run(); !errors.Is(runErr, startup) || !errors.Is(runErr, cleanup) {
		t.Fatalf("Run = %v", runErr)
	}
	if !slices.Equal(sequence, []string{"open", "before stop", "after stop"}) {
		t.Fatal(sequence)
	}
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatalf("listener leaked: %v", err)
	}
	lis.Close()
}

// TestBeforeStartStopReleasesPreboundTransports verifies that HTTP, gRPC, and
// gateway servers whose listeners were pre-bound via Endpoint() before Run()
// release their ports when shutdown occurs during BeforeStart.
// TestBeforeStartStopReleasesPreboundTransports 验证 Run() 前已通过 Endpoint()
// 预绑定监听器的 HTTP、gRPC 和 gateway 服务，在 BeforeStart 期间停机时会释放端口。
func TestBeforeStartStopReleasesPreboundTransports(t *testing.T) {
	for _, protocol := range []string{"http", "grpc", "gateway"} {
		t.Run(protocol, func(t *testing.T) {
			probe, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := probe.Addr().String()
			if closeErr := probe.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			var srv readyTransport
			switch protocol {
			case "http":
				srv = galahttp.NewServer(galahttp.WithAddress(addr))
			case "grpc":
				srv = galagrpc.NewServer(galagrpc.WithAddress(addr))
			case "gateway":
				gw, gatewayErr := gateway.NewServer(t.Context(), gateway.WithAddress(addr), gateway.WithRegisterServiceHandlers(func(context.Context, *runtime.ServeMux, *grpc.ClientConn) error {
					return nil
				}))
				if gatewayErr != nil {
					t.Fatal(gatewayErr)
				}
				srv = gw
			}
			ep, err := srv.Endpoint()
			if err != nil {
				t.Fatal(err)
			}
			entered := make(chan struct{})
			app := New(
				WithServers(srv),
				BeforeStart(func(ctx context.Context) error {
					close(entered)
					<-ctx.Done()
					return ctx.Err()
				}),
			)
			run := make(chan error, 1)
			go func() { run <- app.Run() }()
			waitForSignal(t, entered, "BeforeStart")
			if stopErr := app.Stop(); stopErr != nil {
				t.Fatalf("Stop() = %v", stopErr)
			}
			if runErr := waitRun(t, run); runErr != nil {
				t.Fatalf("Run() = %v, want nil", runErr)
			}
			// Querying Endpoint again after rollback must not re-bind the released port.
			if gotEP, endpointErr := srv.Endpoint(); endpointErr != nil || gotEP.String() != ep.String() {
				t.Fatalf("%s Endpoint() after rollback = (%v, %v), want (%v, nil)", protocol, gotEP, endpointErr, ep)
			}
			rebound, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", ep.Host)
			if err != nil {
				t.Fatalf("%s pre-bound listener %s leaked: %v", protocol, ep.Host, err)
			}
			_ = rebound.Close()
		})
	}
}
