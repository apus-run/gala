package sse

import (
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/apus-run/gala/server"
)

func TestHTTPOptionForwarding(t *testing.T) {
	lis, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lis.Close() })

	const readTimeout = 2 * time.Second
	const idleTimeout = 4 * time.Second
	const maxHeaderBytes = 8192
	endpoint := &url.URL{Scheme: "https", Host: "events.example", User: url.User("app")}
	var requestTraceID string
	srv := NewServer(
		WithNetwork("tcp4"),
		WithListener(lis),
		WithTLSConfig(&tls.Config{MinVersion: tls.VersionTLS13}),
		WithEndpoint(endpoint),
		WithReadTimeout(readTimeout),
		WithIdleTimeout(idleTimeout),
		WithMaxHeaderBytes(maxHeaderBytes),
		WithMetadataHeaders("X-App-Trace-Id"),
		WithFilters(nil, func(http.Handler) http.Handler { return nil }),
		WithAuthorizer(func(r *http.Request) error {
			requestTraceID = server.GetTraceID(r.Context())
			return nil
		}),
	)
	t.Cleanup(func() { _ = srv.Close() })
	httpSrv := srv.HTTPServer()
	if httpSrv.TLSConfig == nil || httpSrv.TLSConfig.MinVersion != tls.VersionTLS13 ||
		httpSrv.ReadTimeout != readTimeout || httpSrv.IdleTimeout != idleTimeout ||
		httpSrv.MaxHeaderBytes != maxHeaderBytes {
		t.Fatalf("unexpected HTTP server options: %+v", httpSrv)
	}
	if srv.Health() {
		t.Fatal("server without Start reported healthy")
	}
	endpoint.Host = "modified.example"
	got, err := srv.Endpoint()
	if err != nil || got.Host != "events.example" || got.User.Username() != "app" || got.User == endpoint.User {
		t.Fatalf("Endpoint() = (%v, %v), want a copy of the configured endpoint", got, err)
	}
	got.Host = "other.example"
	again, err := srv.Endpoint()
	if err != nil || again.Host != "events.example" {
		t.Fatalf("Endpoint() after modifying the returned URL = (%v, %v)", again, err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-App-Trace-Id", "test-trace")
	srv.ServeHTTP(httptest.NewRecorder(), req)
	if requestTraceID != "test-trace" {
		t.Fatalf("trace ID = %q, want test-trace", requestTraceID)
	}
}

func TestStreamOptionOverrides(t *testing.T) {
	opts := NewOptions(WithStreamIDQueryKey("topic"), WithStreamIDQueryKey(""), WithStreamIDExtractor(nil))
	req := httptest.NewRequest(http.MethodGet, "/?stream=old&topic=new", nil)
	if got := opts.streamIDExtractor(req); got != "new" {
		t.Fatalf("stream ID = %q, want new", got)
	}
	req.Header.Set("X-Topic", "custom")
	opts.Apply(WithStreamIDExtractor(func(r *http.Request) string { return r.Header.Get("X-Topic") }))
	if got := opts.streamIDExtractor(req); got != "custom" {
		t.Fatalf("custom stream ID = %q, want custom", got)
	}

	opts.Apply(
		WithBufferSize(0),
		WithReplay(2),
		WithEventTTL(time.Second),
		WithHeartbeat(time.Minute),
		WithSendTimeout(time.Second),
	)
	if opts.bufferSize != DefaultSubscriberBuffer || opts.replaySize != 2 || opts.eventTTL != time.Second ||
		opts.heartbeat != time.Minute || opts.sendTimeout != time.Second {
		t.Fatalf("unexpected stream options: %+v", opts)
	}
	opts.Apply(WithReplay(0), WithEventTTL(0), WithHeartbeat(0), WithSendTimeout(0))
	if opts.replaySize != 0 || opts.eventTTL != 0 || opts.heartbeat != 0 || opts.sendTimeout != 0 {
		t.Fatalf("stream options were not disabled: %+v", opts)
	}
}
