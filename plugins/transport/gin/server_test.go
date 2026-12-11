package gin_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/apus-run/gala"
	galagin "github.com/apus-run/gala/plugins/transport/gin"
	"github.com/apus-run/gala/server"
)

func init() {
	gin.SetMode(gin.TestMode)
}

func TestDefaultClientIPUsesRemoteAddress(t *testing.T) {
	srv := galagin.NewServer()
	t.Cleanup(func() { _ = srv.Close() })
	srv.GET("/ip", func(c *gin.Context) { c.String(http.StatusOK, c.ClientIP()) })
	req := httptest.NewRequest(http.MethodGet, "/ip", nil)
	req.RemoteAddr = "192.0.2.1:12345"
	req.Header.Set("X-Forwarded-For", "203.0.113.1")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if got := rec.Body.String(); got != "192.0.2.1" {
		t.Fatalf("ClientIP() = %q, want remote peer", got)
	}
}

func TestServerLifecycle(t *testing.T) {
	srv := galagin.NewServer(galagin.WithAddress("127.0.0.1:0"))
	srv.GET("/ping", func(c *gin.Context) {
		c.String(http.StatusOK, "pong")
	})

	if srv.Health() {
		t.Fatal("Health() = true before Start")
	}
	select {
	case <-srv.Ready():
		t.Fatal("Ready() closed before Start")
	default:
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Start(context.Background())
	}()

	select {
	case <-srv.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Ready()")
	}

	if !srv.Health() {
		t.Fatal("Health() = false while serving")
	}

	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatalf("Endpoint() error = %v", err)
	}

	resp, err := http.Get(ep.String() + "/ping")
	if err != nil {
		t.Fatalf("GET /ping error = %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read body error = %v", err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != "pong" {
		t.Fatalf("unexpected response: status=%d body=%q", resp.StatusCode, body)
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Stop(stopCtx); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Start() returned error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start() did not exit after Stop")
	}

	if srv.Health() {
		t.Fatal("Health() = true after Stop")
	}
}

func TestServerInFlightDrain(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	ctxCanceledEarly := make(chan bool, 1)

	srv := galagin.NewServer(galagin.WithAddress("127.0.0.1:0"))
	srv.GET("/slow", func(c *gin.Context) {
		close(entered)
		select {
		case <-c.Request.Context().Done():
			ctxCanceledEarly <- true
			return
		case <-release:
			ctxCanceledEarly <- false
		}
		c.String(http.StatusOK, "drained")
	})

	lifeCtx, cancelLife := context.WithCancel(context.Background())
	defer cancelLife()
	reqBase, cancelReqBase := context.WithCancel(context.Background())
	defer cancelReqBase()

	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- srv.Start(server.WithRequestBaseContext(lifeCtx, reqBase))
	}()

	select {
	case <-srv.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Ready()")
	}

	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatalf("Endpoint() error = %v", err)
	}

	respCh := make(chan *http.Response, 1)
	reqErrCh := make(chan error, 1)
	go func() {
		resp, reqErr := http.Get(ep.String() + "/slow")
		if reqErr != nil {
			reqErrCh <- reqErr
			return
		}
		respCh <- resp
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not start")
	}

	// Cancel Start's lifecycle context while request is in flight.
	cancelLife()
	time.Sleep(30 * time.Millisecond)

	stopErrCh := make(chan error, 1)
	go func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		stopErrCh <- srv.Stop(stopCtx)
	}()

	time.Sleep(30 * time.Millisecond)
	close(release)

	select {
	case early := <-ctxCanceledEarly:
		if early {
			t.Fatal("in-flight request context was canceled before drain completed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for handler completion")
	}

	select {
	case reqErr := <-reqErrCh:
		t.Fatalf("GET /slow error = %v", reqErr)
	case resp := <-respCh:
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "drained" {
			t.Fatalf("unexpected response: status=%d body=%q", resp.StatusCode, body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for HTTP response")
	}

	if err := <-stopErrCh; err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := <-startErrCh; err != nil {
		t.Fatalf("Start() error = %v", err)
	}
}

func TestServerStopBeforeStart(t *testing.T) {
	srv := galagin.NewServer(galagin.WithAddress("127.0.0.1:0"))

	stopCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := srv.Stop(stopCtx); err != nil {
		t.Fatalf("Stop() before Start error = %v", err)
	}

	if _, err := srv.Endpoint(); !errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("Endpoint() after Stop = %v, want http.ErrServerClosed", err)
	}

	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("late Start() after Stop error = %v, want nil", err)
	}
	if srv.Health() {
		t.Fatal("Health() = true after late Start")
	}
}

func TestServerCloseReleasesPreboundListener(t *testing.T) {
	srv := galagin.NewServer(galagin.WithAddress("127.0.0.1:0"))
	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatalf("Endpoint() error = %v", err)
	}

	if err := srv.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	lis, err := net.Listen("tcp", ep.Host)
	if err != nil {
		t.Fatalf("port %s was not released by Close(): %v", ep.Host, err)
	}
	_ = lis.Close()
}

func TestServerTLS(t *testing.T) {
	tlsCfg, clientPool := newSelfSignedTLS(t)

	srv := galagin.NewServer(
		galagin.WithAddress("127.0.0.1:0"),
		galagin.WithTLSConfig(tlsCfg),
	)
	srv.GET("/secure", func(c *gin.Context) {
		c.String(http.StatusOK, "tls-ok")
	})

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Start(context.Background())
	}()

	select {
	case <-srv.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Ready()")
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Stop(stopCtx)
		<-errCh
	}()

	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatalf("Endpoint() error = %v", err)
	}
	if ep.Scheme != "https" {
		t.Fatalf("Endpoint().Scheme = %q, want https", ep.Scheme)
	}

	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:    clientPool,
				MinVersion: tls.VersionTLS12,
			},
		},
	}
	resp, err := client.Get(ep.String() + "/secure")
	if err != nil {
		t.Fatalf("HTTPS GET error = %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "tls-ok" {
		t.Fatalf("unexpected HTTPS response: status=%d body=%q", resp.StatusCode, body)
	}
}

func TestServerExplicitEndpointDefensiveCopy(t *testing.T) {
	raw := &url.URL{
		Scheme: "https",
		Host:   "api.example.com:8443",
		User:   url.User("alice"),
	}

	srv := galagin.NewServer(galagin.WithEndpoint(raw))
	raw.Host = "mutated.local"
	raw.User = url.User("bob")

	ep1, err := srv.Endpoint()
	if err != nil {
		t.Fatalf("Endpoint() error = %v", err)
	}
	if ep1.Host != "api.example.com:8443" || ep1.User.Username() != "alice" {
		t.Fatalf("explicit endpoint was mutated by caller: %v", ep1)
	}

	ep1.Host = "mutated-again.local"
	ep1.User = url.User("charlie")

	ep2, err := srv.Endpoint()
	if err != nil {
		t.Fatalf("second Endpoint() error = %v", err)
	}
	if ep2.Host != "api.example.com:8443" || ep2.User.Username() != "alice" {
		t.Fatalf("explicit endpoint was mutated via returned copy: %v", ep2)
	}

	// Passing nil clears explicit override and delegates to httpSrv.
	srvNil := galagin.NewServer(
		galagin.WithAddress("127.0.0.1:0"),
		galagin.WithEndpoint(nil),
	)
	defer srvNil.Close()
	epNil, err := srvNil.Endpoint()
	if err != nil || epNil == nil || epNil.Scheme != "http" {
		t.Fatalf("delegated Endpoint() = (%v, %v), want http URL", epNil, err)
	}
}

func TestServerOptionsAndHTTPServer(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen error = %v", err)
	}

	srv := galagin.NewServer(
		nil,
		galagin.WithNetwork("tcp"),
		galagin.WithAddress(lis.Addr().String()),
		galagin.WithListener(lis),
		galagin.WithReadTimeout(2*time.Second),
		galagin.WithWriteTimeout(3*time.Second),
		galagin.WithIdleTimeout(4*time.Second),
		galagin.WithMaxHeaderBytes(4096),
		galagin.WithEngine(nil),
		galagin.WithErrorEncoder(nil),
	)
	defer srv.Close()

	httpSrv := srv.HTTPServer()
	if httpSrv == nil {
		t.Fatal("HTTPServer() = nil")
	}
	if httpSrv.ReadTimeout != 2*time.Second ||
		httpSrv.WriteTimeout != 3*time.Second ||
		httpSrv.IdleTimeout != 4*time.Second ||
		httpSrv.MaxHeaderBytes != 4096 {
		t.Fatalf("unexpected http.Server config: read=%v write=%v idle=%v maxHdr=%d",
			httpSrv.ReadTimeout, httpSrv.WriteTimeout, httpSrv.IdleTimeout, httpSrv.MaxHeaderBytes)
	}
}

func TestServerWithEngineAndStrictSlash(t *testing.T) {
	custom := gin.New()
	custom.RedirectTrailingSlash = false

	srvKeep := galagin.NewServer(galagin.WithEngine(custom))
	if srvKeep.Engine != custom {
		t.Fatal("WithEngine did not reuse provided *gin.Engine")
	}
	if srvKeep.RedirectTrailingSlash {
		t.Fatal("RedirectTrailingSlash was unexpectedly overwritten")
	}

	srvEnable := galagin.NewServer(
		galagin.WithEngine(custom),
		galagin.WithStrictSlash(true),
	)
	if !srvEnable.RedirectTrailingSlash {
		t.Fatal("WithStrictSlash(true) did not enable RedirectTrailingSlash")
	}

	srvDisable := galagin.NewServer(galagin.WithStrictSlash(false))
	if srvDisable.RedirectTrailingSlash {
		t.Fatal("WithStrictSlash(false) did not disable RedirectTrailingSlash")
	}
}

func TestServerGalaIntegration(t *testing.T) {
	srv := galagin.NewServer(galagin.WithAddress("127.0.0.1:0"))
	srv.GET("/ping", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	app := gala.New(
		gala.WithName("gin-integration-test"),
		gala.WithServers(srv),
		gala.WithStopTimeout(2*time.Second),
	)

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- app.Run()
	}()

	select {
	case <-srv.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for server Ready() under gala.App")
	}

	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatalf("Endpoint() error = %v", err)
	}

	resp, err := http.Get(ep.String() + "/ping")
	if err != nil {
		t.Fatalf("GET /ping error = %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	if err := app.Stop(); err != nil {
		t.Fatalf("app.Stop() error = %v", err)
	}
	select {
	case err := <-runErrCh:
		if err != nil {
			t.Fatalf("app.Run() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("app.Run() did not exit after app.Stop()")
	}
}

func newSelfSignedTLS(t *testing.T) (*tls.Config, *x509.CertPool) {
	t.Helper()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}

	pool := x509.NewCertPool()
	pool.AddCert(cert)

	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  priv,
			Leaf:        cert,
		}},
	}
	return tlsCfg, pool
}
