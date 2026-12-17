//go:build webhookintegration

package webhooks

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/apus-run/gala/pkg/ssrf"
)

// LocalTLSSender connects to a private test server for the cross-module
// integration test. Production builds do not have this constructor.
func LocalTLSSender(t *testing.T, handler http.HandlerFunc) (*HTTPSender, string) {
	if !testing.Testing() {
		panic("webhooks: test binary required")
	}
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	port := server.Listener.Addr().(*net.TCPAddr).Port
	s, err := NewHTTPSender(HTTPConfig{Policy: []ssrf.Option{ssrf.WithAllowedPorts(port)}})
	if err != nil {
		t.Fatal(err)
	}
	s.transport = server.Client().Transport
	return s, server.URL
}
