package http

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/apus-run/gala/server"
)

func TestServerOptionsApplyIgnoresNil(t *testing.T) {
	opts := NewOptions(nil, WithAddress("127.0.0.1:0"), nil)
	opts.Apply(nil, WithNetwork("tcp"), nil)
	if opts.addr != "127.0.0.1:0" || opts.network != "tcp" {
		t.Fatalf("unexpected opts: addr=%q network=%q", opts.addr, opts.network)
	}
}

func TestListenAndEndpointDoesNotLatchError(t *testing.T) {
	srv := NewServer(WithNetwork("invalid-network"), WithAddress("127.0.0.1:0"))
	if _, err := srv.Endpoint(); err == nil {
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

func TestWithOutgoingMetadata(t *testing.T) {
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com", http.NoBody)
	if got := WithOutgoingMetadata(req); got != req {
		t.Fatal("expected original request when outgoing metadata is empty")
	}

	ctx := server.WithOutgoingMetadataValues(context.Background(), server.HeaderTraceID, "from-ctx")
	reqOverride := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com", http.NoBody).WithContext(ctx)
	reqOverride.Header.Set("X-App-Trace-Id", "explicit")
	if got := WithOutgoingMetadata(reqOverride); got != reqOverride {
		t.Fatal("expected original request when all outgoing keys are overridden")
	}

	ctx2 := server.WithOutgoingMetadataValues(context.Background(), server.HeaderTraceID, "t1", "t2")
	ctx2 = server.WithOutgoingMetadataValues(ctx2, server.HeaderUserID, "u1")
	req2 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com", http.NoBody).WithContext(ctx2)
	req2.Header.Set("X-App-User-Id", "explicit-user")
	out := WithOutgoingMetadata(req2)
	if out == req2 || req2.Header.Get("X-App-Trace-Id") != "" || !slices.Equal(out.Header.Values("X-App-Trace-Id"), []string{"t1", "t2"}) || out.Header.Get("X-App-User-Id") != "explicit-user" {
		t.Fatalf("unexpected outgoing headers: %v", out.Header)
	}

	reqNilHdr, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.com", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	reqNilHdr.Header = nil
	if got := WithOutgoingMetadata(reqNilHdr).Header.Get("X-App-Trace-Id"); got != "from-ctx" {
		t.Fatalf("nil header inject = %q, want from-ctx", got)
	}
}

func TestHTTPServerOptionsAndLifecycleHelpers(t *testing.T) {
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	opts := NewServerOptions()
	opts.Apply(
		WithTlsConfig(tlsCfg),
		WithListener(lis),
		WithReadTimeout(2*time.Second),
		WithWriteTimeout(3*time.Second),
		WithIdleTimeout(4*time.Second),
		WithMaxHeaderBytes(8192),
		WithCompressionLevel(5),
		WithMetadataHeaders("", server.HeaderTraceID),
	)
	if opts.tlsConf != tlsCfg || opts.lis != lis || opts.readTimeout != 2*time.Second || opts.writeTimeout != 3*time.Second || opts.idleTimeout != 4*time.Second || opts.maxHeaderBytes != 8192 {
		t.Fatal("options not applied")
	}
	srv := NewServer(WithListener(lis), WithAddress(lis.Addr().String()), WithMetadataHeaders("", server.HeaderTraceID))
	if srv.Health() {
		t.Fatal("Health() = true before Start")
	}
	select {
	case <-srv.Ready():
		t.Fatal("Ready() closed before Start")
	default:
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
}
