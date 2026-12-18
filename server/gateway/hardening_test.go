package gateway

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/apus-run/gala/server"
)

func TestServerOptionsApplyAndCombineAnnotatorsIgnoreNil(t *testing.T) {
	opts := NewOptions(nil, WithAddress("127.0.0.1:0"), nil)
	opts.Apply(nil, WithNetwork("tcp"), nil)
	if opts.addr != "127.0.0.1:0" || opts.network != "tcp" {
		t.Fatalf("unexpected opts: addr=%q network=%q", opts.addr, opts.network)
	}

	combined := CombineAnnotators(
		nil,
		func(context.Context, *http.Request) metadata.MD {
			return metadata.Pairs("x-test", "ok")
		},
		nil, //nolint:gocritic // Verify multiple nil annotators are ignored.
	)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
	md := combined(t.Context(), req)
	if got := md.Get("x-test"); len(got) != 1 || got[0] != "ok" {
		t.Fatalf("combined metadata = %v, want x-test=[ok]", md)
	}
}

func TestListenAndEndpointDoesNotLatchError(t *testing.T) {
	srv, err := NewServer(
		t.Context(),
		WithNetwork("invalid-network"),
		WithAddress("127.0.0.1:0"),
		WithRegisterServiceHandlers(func(context.Context, *runtime.ServeMux, *grpc.ClientConn) error {
			return nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, endpointErr := srv.Endpoint(); endpointErr == nil {
		t.Fatal("expected initial Endpoint() failure for invalid network")
	}

	srv.opts.network = "tcp"
	defer srv.Close()

	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatalf("retry Endpoint() failed with latched error: %v", err)
	}
	if ep == nil || ep.Host == "" {
		t.Fatalf("unexpected endpoint: %v", ep)
	}
}

func TestParalusJSONCoverage(t *testing.T) {
	m := NewParalusJSON()
	if got := m.ContentType(nil); got != "application/json" {
		t.Fatalf("ContentType() = %q, want application/json", got)
	}
	if d, ok := m.(runtime.Delimited); !ok || !bytes.Equal(d.Delimiter(), []byte("\n")) {
		t.Fatalf("Delimiter() mismatch")
	}
}

func TestGatewayOptionsAndServerCoverage(t *testing.T) {
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}

	opts := NewServerOptions()
	opts.Apply(
		WithListener(lis),
		WithTLSConf(tlsCfg),
		WithAnnotators(DefaultMetadataAnnotator),
	)
	if opts.lis != lis || opts.tlsConf != tlsCfg || len(opts.annotators) != 1 {
		t.Fatal("gateway options not applied")
	}

	// No handlers error branch.
	if _, newErr := NewServer(context.Background()); newErr == nil {
		t.Fatal("expected error when no handlers are registered")
	}

	// Handler registration failure branch.
	regErr := errors.New("register failed")
	if _, registerErr := NewServer(context.Background(), WithRegisterServiceHandlers(
		func(context.Context, *runtime.ServeMux, *grpc.ClientConn) error { return regErr },
	)); !errors.Is(registerErr, regErr) {
		t.Fatalf("NewServer() error = %v, want %v", registerErr, regErr)
	}

	// Server with annotator + outgoing metadata + Authorization dedup + grpc-metadata-* stripping.
	var annotatedMD metadata.MD
	srv, err := NewServer(context.Background(),
		WithListener(lis),
		WithAddress(lis.Addr().String()),
		WithTLSConf(tlsCfg),
		WithAnnotators(func(_ context.Context, _ *http.Request) metadata.MD {
			return metadata.Pairs("x-annotator", "a1", "Authorization", "Bearer dup")
		}),
		WithRegisterServiceHandlers(func(_ context.Context, mux *runtime.ServeMux, _ *grpc.ClientConn) error {
			return mux.HandlePath(http.MethodGet, "/test", func(w http.ResponseWriter, r *http.Request, _ map[string]string) {
				annotatedCtx, annotateErr := runtime.AnnotateContext(r.Context(), mux, r, "/test")
				if annotateErr != nil {
					http.Error(w, annotateErr.Error(), http.StatusInternalServerError)
					return
				}
				annotatedMD, _ = metadata.FromOutgoingContext(annotatedCtx)
				w.WriteHeader(http.StatusOK)
			})
		}),
	)
	if err != nil {
		t.Fatalf("NewServer() = %v", err)
	}
	if srv.Health() {
		t.Fatal("Health() = true before Start")
	}
	select {
	case <-srv.Ready():
		t.Fatal("Ready() closed before Start")
	default:
	}

	ctx := server.WithOutgoingMetadataValues(context.Background(), "x-out", "o1")
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test", http.NoBody).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer real")
	req.Header.Set("Grpc-Metadata-Blocked", "nope")
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := annotatedMD.Get("x-annotator"); len(got) != 1 || got[0] != "a1" {
		t.Fatalf("x-annotator = %v, want [a1]", got)
	}
	if got := annotatedMD.Get("x-out"); len(got) != 1 || got[0] != "o1" {
		t.Fatalf("x-out = %v, want [o1]", got)
	}
	if got := annotatedMD.Get("authorization"); len(got) != 1 || got[0] != "Bearer real" {
		t.Fatalf("authorization = %v, want single [Bearer real]", got)
	}
	if len(annotatedMD.Get("blocked")) != 0 {
		t.Fatalf("grpc-metadata-blocked should not be forwarded: %v", annotatedMD)
	}
	if closeErr := srv.Close(); closeErr != nil {
		t.Fatalf("Close() = %v", closeErr)
	}

	// Server with no annotators: exercises nil-md fast path and outgoing-only md creation.
	srvNoAnn, err := NewServer(context.Background(),
		WithRegisterServiceHandlers(func(_ context.Context, mux *runtime.ServeMux, _ *grpc.ClientConn) error {
			return mux.HandlePath(http.MethodGet, "/empty", func(w http.ResponseWriter, r *http.Request, _ map[string]string) {
				_, annotateErr := runtime.AnnotateContext(r.Context(), mux, r, "/empty")
				if annotateErr != nil {
					http.Error(w, annotateErr.Error(), http.StatusInternalServerError)
					return
				}
				w.WriteHeader(http.StatusOK)
			})
		}),
	)
	if err != nil {
		t.Fatalf("NewServer(no annotators) = %v", err)
	}
	// Empty outgoing metadata -> nil md fast path.
	rec1 := httptest.NewRecorder()
	srvNoAnn.Handler.ServeHTTP(rec1, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/empty", http.NoBody))
	if rec1.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec1.Code)
	}
	// Outgoing-only metadata -> allocates md lazily.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/empty", http.NoBody).WithContext(
		server.WithOutgoingMetadataValues(context.Background(), "x-only", "v1"),
	)
	srvNoAnn.Handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec2.Code)
	}
	_ = srvNoAnn.Close()
}

func TestGatewayShutdownFuncRegisteredOnceAcrossRetries(t *testing.T) {
	var shutdownCalls atomic.Int32
	shutdownDone := make(chan struct{}, 2)
	srv, err := NewServer(
		t.Context(),
		WithNetwork("invalid-network"),
		WithAddress("127.0.0.1:0"),
		WithShutdownFunc(func() {
			shutdownCalls.Add(1)
			shutdownDone <- struct{}{}
		}),
		WithRegisterServiceHandlers(func(context.Context, *runtime.ServeMux, *grpc.ClientConn) error {
			return nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(t.Context()); err == nil {
		t.Fatal("expected initial Start failure on invalid network")
	}

	srv.opts.network = "tcp"
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start(t.Context()) }()
	select {
	case <-srv.Ready():
	case err := <-errCh:
		t.Fatalf("second Start() failed before Ready: %v", err)
	}
	if err := srv.Stop(t.Context()); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Start() = %v", err)
	}
	<-shutdownDone
	if got := shutdownCalls.Load(); got != 1 {
		t.Fatalf("shutdownFunc called %d times, want 1", got)
	}
}
