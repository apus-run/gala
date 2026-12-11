package mcp

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
)

func TestStreamableHTTPRoutesAndTLS(t *testing.T) {
	certFile, keyFile, client := testCertificateFiles(t)
	const resource = "https://example.test/rpc"
	srv := NewServer("test", "1",
		Address("127.0.0.1:0"),
		Type(ServerTypeHTTP),
		HTTPOptions(
			mcpserver.WithEndpointPath("rpc"),
			mcpserver.WithTLSCert(certFile, keyFile),
			mcpserver.WithProtectedResourceMetadata(mcpserver.ProtectedResourceMetadataConfig{
				Resource: resource,
			}),
		),
	)
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Errorf("Close() = %v", err)
		}
	})
	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatal(err)
	}
	if ep.Scheme != "https" {
		t.Fatalf("Endpoint() = %v, want HTTPS", ep)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Start(ctx) }()

	for _, tt := range []struct {
		name string
		path string
		body string
		want int
	}{
		{"custom endpoint", "/rpc", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`, http.StatusOK},
		{"unconfigured endpoint", "/unregistered", "", http.StatusNotFound},
		{"metadata endpoint", mcpserver.ProtectedResourceMetadataPath(resource), "", http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			method := http.MethodGet
			if tt.body != "" {
				method = http.MethodPost
			}
			req, err := http.NewRequestWithContext(ctx, method, ep.String()+tt.path, strings.NewReader(tt.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.TLS == nil || resp.StatusCode != tt.want {
				t.Errorf("TLS = %v, status = %d, want HTTPS with status %d", resp.TLS != nil, resp.StatusCode, tt.want)
			}
		})
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("second Start() = %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start() = %v", err)
		}
	case <-ctx.Done():
		t.Fatal("Close did not stop the listener")
	}
}

func testCertificateFiles(t *testing.T) (string, string, *http.Client) {
	t.Helper()
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(fixture.Close)
	cert := fixture.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile := filepath.Join(dir, "cert.pem")
	keyFile := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile, fixture.Client()
}

func TestStreamableHTTPRequestRejectsIncompleteTLSConfig(t *testing.T) {
	srv := NewServer("test", "1", Type(ServerTypeHTTP), HTTPOptions(mcpserver.WithTLSCert("cert.pem", "")))
	t.Cleanup(func() { _ = srv.Close() })
	if _, err := srv.Endpoint(); err == nil {
		t.Fatal("Endpoint() succeeded with a missing TLS key")
	}
	if err := srv.Start(t.Context()); err == nil {
		t.Fatal("Start() succeeded with a missing TLS key")
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/mcp", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
}

func TestStreamableHTTPConfigRejectsIncompatibleTransport(t *testing.T) {
	if _, err := readStreamableHTTPConfig(nil); err == nil {
		t.Fatal("reading settings from a missing transport succeeded")
	}
	if _, err := readStreamableHTTPConfig(&struct{}{}); err == nil {
		t.Fatal("reading settings from an incompatible transport succeeded")
	}
}

func TestStartTLSFailureReleasesPreBoundListener(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.pem")
	srv := NewServer("test", "1", Address("127.0.0.1:0"), Type(ServerTypeHTTP), HTTPOptions(mcpserver.WithTLSCert(missing, missing)))
	t.Cleanup(func() { _ = srv.Close() })
	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(t.Context()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Start() = %v, want file-not-found error", err)
	}
	lis, err := net.Listen("tcp", ep.Host)
	if err != nil {
		t.Fatalf("TLS startup failure left the port open: %v", err)
	}
	defer lis.Close()
	retryEP, err := srv.Endpoint()
	if err != nil || retryEP.Host == ep.Host {
		t.Fatalf("Endpoint() after failed Start = %v, %v, want a fresh listener", retryEP, err)
	}
	if err := srv.Start(t.Context()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retried Start() = %v, want file-not-found error", err)
	}
}

func TestEndpointOptionsAndInvalidAddress(t *testing.T) {
	invalid := NewServer("test", "1", Address("missing-port"))
	t.Cleanup(func() { _ = invalid.Close() })
	if _, err := invalid.Endpoint(); err == nil {
		t.Fatal("Endpoint() accepted an invalid address")
	}
	if err := invalid.Start(t.Context()); err == nil {
		t.Fatal("Start() accepted an invalid address")
	}

	advertised := &url.URL{Scheme: "https", Host: "mcp.test", Path: "/mcp"}
	srv := NewServer("test", "1", Endpoint(advertised), SrvOptions(mcpserver.WithToolCapabilities(true)))
	t.Cleanup(func() { _ = srv.Close() })
	if ep, err := srv.Endpoint(); err != nil || ep.String() != advertised.String() {
		t.Fatalf("Endpoint() = %v, %v, want %v", ep, err, advertised)
	}
}

type shutdownObserver struct {
	httpTransport
	called bool
}

func (s *shutdownObserver) Shutdown(ctx context.Context) error {
	s.called = true
	return s.httpTransport.Shutdown(ctx)
}

func TestCloseShutsDownStreamableHTTPTransport(t *testing.T) {
	srv := NewServer("test", "1", Type(ServerTypeHTTP), HTTPOptions(mcpserver.WithSessionIdleTTL(time.Minute)))
	observer := &shutdownObserver{httpTransport: srv.transport}
	srv.transport = observer
	if err := srv.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	if !observer.called {
		t.Fatal("Close did not shut down the session sweeper's transport")
	}
}

func TestStopForcesCloseWhenContextIsCanceled(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered, exited := make(chan struct{}), make(chan struct{})
	srv := NewServer("test", "1", Address("127.0.0.1:0"), Middleware(func(http.Handler) http.Handler {
		return http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			close(entered)
			<-r.Context().Done()
			close(exited)
		})
	}))
	t.Cleanup(func() { _ = srv.Close() })
	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Start(ctx) }()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("request did not enter the server")
	}
	stopCtx, cancelStop := context.WithCancel(ctx)
	cancelStop()
	if err := srv.Stop(stopCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stop() = %v, want context.Canceled", err)
	}
	select {
	case <-exited:
	case <-ctx.Done():
		t.Fatal("active request did not exit")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start() = %v", err)
		}
	case <-ctx.Done():
		t.Fatal("Start did not return after Stop")
	}
}
