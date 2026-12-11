package ws

import (
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestOptionsConfigureHTTPServer(t *testing.T) {
	lis, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lis.Close() })
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13}
	srv := NewServer(
		WithNetwork("tcp4"),
		WithAddress("127.0.0.1:0"),
		WithListener(lis),
		WithTLSConfig(tlsConfig),
		WithReadTimeout(time.Second),
		WithWriteTimeout(2*time.Second),
		WithIdleTimeout(3*time.Second),
		WithMaxHeaderBytes(4096),
	)
	t.Cleanup(func() { _ = srv.Close() })
	httpSrv := srv.HTTPServer()
	if httpSrv.TLSConfig != tlsConfig || httpSrv.ReadTimeout != time.Second ||
		httpSrv.WriteTimeout != 2*time.Second || httpSrv.IdleTimeout != 3*time.Second ||
		httpSrv.MaxHeaderBytes != 4096 {
		t.Fatalf("unexpected HTTP server configuration: %+v", httpSrv)
	}
	ep, err := srv.Endpoint()
	if err != nil || ep.Scheme != "wss" || ep.Host != lis.Addr().String() {
		t.Fatalf("Endpoint = %v, %v; want wss://%s", ep, err, lis.Addr())
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	rebound, err := net.Listen("tcp4", ep.Host)
	if err != nil {
		t.Fatalf("Close left listener bound: %v", err)
	}
	defer rebound.Close()
}

func TestEndpointPropagatesListenerError(t *testing.T) {
	srv := NewServer(WithNetwork("invalid"))
	t.Cleanup(func() { _ = srv.Close() })
	if ep, err := srv.Endpoint(); ep != nil || err == nil {
		t.Fatalf("Endpoint = %v, %v; want a listener error", ep, err)
	}
}

func TestExplicitEndpointIsCopied(t *testing.T) {
	ep := &url.URL{Scheme: "wss", Host: "gateway.example", User: url.User("gala")}
	srv := NewServer(WithEndpoint(ep))
	t.Cleanup(func() { _ = srv.Close() })
	ep.Host = "changed.example"
	first, err := srv.Endpoint()
	if err != nil || first.Host != "gateway.example" || first.User.Username() != "gala" || first.User == ep.User {
		t.Fatalf("first Endpoint = %v, %v; want independent gateway URL", first, err)
	}
	first.Host = "changed-again.example"
	second, err := srv.Endpoint()
	if err != nil || second.Host != "gateway.example" {
		t.Fatalf("second Endpoint = %v, %v; want gateway URL", second, err)
	}
}

func TestUpgradeOptionsAndFilterOrder(t *testing.T) {
	upgrader := &websocket.Upgrader{Subprotocols: []string{"first"}}
	protocols := []string{"second"}
	var filterOrder []string
	var upgradeErr error
	srv := NewServer(nil,
		WithPath("/stream"), WithPath(""),
		WithUpgrader(upgrader), WithUpgrader(nil),
		WithSubprotocols(protocols...),
		WithHandshakeTimeout(time.Second),
		WithReadBufferSize(1024), WithWriteBufferSize(2048),
		WithEnableCompression(true),
		WithCheckOrigin(func(*http.Request) bool { return false }),
		WithSendBufferSize(0), WithMaxSessions(-1), WithSessionIDGenerator(nil),
		WithOnError(func(err error) { upgradeErr = err }),
		WithFilters(nil,
			func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					filterOrder = append(filterOrder, "outer")
					next.ServeHTTP(w, r)
				})
			},
			func(http.Handler) http.Handler { return nil },
			func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					filterOrder = append(filterOrder, "inner")
					next.ServeHTTP(w, r)
				})
			}),
	)
	t.Cleanup(func() { _ = srv.Close() })
	protocols[0] = "changed"
	opts := srv.opts
	if opts.upgrader.Subprotocols[0] != "second" || upgrader.Subprotocols[0] != "first" ||
		opts.upgrader.HandshakeTimeout != time.Second || opts.upgrader.ReadBufferSize != 1024 ||
		opts.upgrader.WriteBufferSize != 2048 || !opts.upgrader.EnableCompression ||
		opts.sendBufferSize != defaultSendBufferSize || opts.maxSessions != 0 || opts.sessionIDGenerator(nil) == "" {
		t.Fatal("options did not apply, preserve defaults, or copy independent state")
	}
	req := httptest.NewRequest(http.MethodGet, "/stream", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	res := httptest.NewRecorder()
	srv.ServeHTTP(res, req)
	if res.Code != http.StatusForbidden || upgradeErr == nil {
		t.Fatalf("upgrade = %d, %v; want 403 with reported error", res.Code, upgradeErr)
	}
	if len(filterOrder) != 2 || filterOrder[0] != "outer" || filterOrder[1] != "inner" {
		t.Fatalf("filters ran in order %v", filterOrder)
	}
}
