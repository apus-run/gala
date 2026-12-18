package transport

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"
)

type stubListener struct {
	net.Listener
	closeErr error
	closed   int
}

func (l *stubListener) Close() error {
	l.closed++
	if l.Listener != nil {
		_ = l.Listener.Close()
	}
	return l.closeErr
}

type fakeAddr string

func (a fakeAddr) Network() string { return "fake" }
func (a fakeAddr) String() string  { return string(a) }

type badAddrListener struct {
	stubListener
	addr net.Addr
}

func (l *badAddrListener) Addr() net.Addr { return l.addr }

func TestBaseReadinessHealthAndListenerLifecycle(t *testing.T) {
	b := NewBase(nil)

	if b.Health() {
		t.Fatal("Health() = true before MarkServing")
	}
	if _, ok := b.AcquireListener(); ok {
		t.Fatal("AcquireListener() = true with nil listener")
	}

	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()

	b2 := NewBase(lis)
	got, ok := b2.AcquireListener()
	if !ok || got != lis {
		t.Fatalf("AcquireListener() = (%v, %v), want (%v, true)", got, ok, lis)
	}

	// MarkServing is idempotent and closes Ready() exactly once.
	b.MarkServing()
	b.MarkServing()
	if !b.Health() {
		t.Fatal("Health() = false after MarkServing")
	}
	select {
	case <-b.Ready():
	default:
		t.Fatal("Ready() not closed after MarkServing")
	}

	b.MarkStopped()
	if b.Health() {
		t.Fatal("Health() = true after MarkStopped")
	}
}

func TestBaseListenAndEndpoint(t *testing.T) {
	t.Run("binds once, caches endpoint, and respects scheme security", func(t *testing.T) {
		b := NewBase(nil)
		ep, err := b.Endpoint("tcp", "127.0.0.1:0", "http", true, http.ErrServerClosed)
		if err != nil {
			t.Fatalf("Endpoint() = %v", err)
		}
		defer func() {
			if closeErr := b.CloseUnservedListener(); closeErr != nil {
				t.Error(closeErr)
			}
		}()

		if ep.Scheme != "https" {
			t.Fatalf("ep.Scheme = %q, want https", ep.Scheme)
		}
		// Second call hits fast-path cache.
		ep2, err := b.Endpoint("invalid-net", "bad-addr", "http", false, http.ErrServerClosed)
		if err != nil || ep2 != ep {
			t.Fatalf("cached Endpoint() = (%v, %v), want (%v, nil)", ep2, err, ep)
		}
	})

	t.Run("listen error does not latch", func(t *testing.T) {
		b := NewBase(nil)
		if _, err := b.Endpoint("bad-network", "127.0.0.1:0", "http", false, http.ErrServerClosed); err == nil {
			t.Fatal("expected error for invalid network")
		}
		ep, err := b.Endpoint("tcp", "127.0.0.1:0", "grpc", false, http.ErrServerClosed)
		if err != nil {
			t.Fatalf("retry Endpoint() = %v", err)
		}
		defer func() {
			if err := b.CloseUnservedListener(); err != nil {
				t.Error(err)
			}
		}()
		if ep.Scheme != "grpc" {
			t.Fatalf("ep.Scheme = %q, want grpc", ep.Scheme)
		}
	})

	t.Run("host extract error returns error", func(t *testing.T) {
		b := NewBase(&badAddrListener{addr: fakeAddr("not-a-host-port")})
		if err := b.ListenAndEndpoint(t.Context(), "tcp", "missing-port", "http", false, http.ErrServerClosed); err == nil {
			t.Fatal("expected host.Extract error")
		}
	})

	t.Run("stopped base returns closedErr", func(t *testing.T) {
		b := NewBase(nil)
		if err := b.CloseUnservedListener(); err != nil {
			t.Fatalf("CloseUnservedListener() = %v", err)
		}
		wantErr := errors.New("custom closed")
		if _, err := b.Endpoint("tcp", "127.0.0.1:0", "http", false, wantErr); !errors.Is(err, wantErr) {
			t.Fatalf("Endpoint() after stop = %v, want %v", err, wantErr)
		}
		if _, ok := b.AcquireListener(); ok {
			t.Fatal("AcquireListener() = true after stop")
		}
	})
}

func TestBaseCloseUnservedListenerAndStopWith(t *testing.T) {
	t.Run("closes unserved listener and ignores net.ErrClosed", func(t *testing.T) {
		lis := &stubListener{closeErr: net.ErrClosed}
		b := NewBase(lis)
		if err := b.CloseUnservedListener(); err != nil {
			t.Fatalf("CloseUnservedListener() = %v, want nil for net.ErrClosed", err)
		}
		if lis.closed != 1 {
			t.Fatalf("closed = %d, want 1", lis.closed)
		}
	})

	t.Run("propagates non-ErrClosed listener close error", func(t *testing.T) {
		wantErr := errors.New("close boom")
		lis := &stubListener{closeErr: wantErr}
		b := NewBase(lis)
		if err := b.CloseUnservedListener(); !errors.Is(err, wantErr) {
			t.Fatalf("CloseUnservedListener() = %v, want %v", err, wantErr)
		}
	})

	t.Run("does not close listener when already serving", func(t *testing.T) {
		lis := &stubListener{closeErr: errors.New("should not be called")}
		b := NewBase(lis)
		b.MarkServing()
		if err := b.CloseUnservedListener(); err != nil {
			t.Fatalf("CloseUnservedListener() = %v, want nil", err)
		}
		if lis.closed != 0 {
			t.Fatalf("closed = %d, want 0 while serving", lis.closed)
		}
	})

	t.Run("StopWith combines graceful and listener close errors", func(t *testing.T) {
		closeErr := errors.New("listener close err")
		b := NewBase(&stubListener{closeErr: closeErr})
		err := b.StopWith(context.Background(), func(context.Context) error { return nil }, func() error { return nil })
		if !errors.Is(err, closeErr) {
			t.Fatalf("StopWith() = %v, want %v", err, closeErr)
		}

		gracefulErr := errors.New("graceful err")
		b2 := NewBase(&stubListener{closeErr: closeErr})
		err = b2.StopWith(context.Background(), func(context.Context) error { return gracefulErr }, func() error { return nil })
		if !errors.Is(err, gracefulErr) {
			t.Fatalf("StopWith() = %v, want %v", err, gracefulErr)
		}
	})
}

func TestBaseServeStopAndCloseHTTP(t *testing.T) {
	t.Run("plain HTTP serve and graceful stop", func(t *testing.T) {
		b := NewBase(nil)
		srv := &http.Server{Handler: http.NewServeMux(), ReadHeaderTimeout: time.Second}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		done := make(chan error, 1)
		go func() {
			done <- b.ServeHTTP(ctx, srv, "tcp", "127.0.0.1:0", nil)
		}()

		select {
		case <-b.Ready():
		case <-ctx.Done():
			t.Fatal("server did not become ready")
		}
		if !b.Health() {
			t.Fatal("Health() = false while serving")
		}

		if err := b.StopHTTP(ctx, srv); err != nil {
			t.Fatalf("StopHTTP() = %v", err)
		}
		if err := <-done; err != nil {
			t.Fatalf("ServeHTTP() = %v, want nil", err)
		}
		if b.Health() {
			t.Fatal("Health() = true after StopHTTP")
		}
	})

	t.Run("ServeHTTP after StopHTTP returns nil", func(t *testing.T) {
		b := NewBase(nil)
		srv := &http.Server{Handler: http.NewServeMux(), ReadHeaderTimeout: time.Second}
		if err := b.StopHTTP(context.Background(), srv); err != nil {
			t.Fatalf("StopHTTP() = %v", err)
		}
		if err := b.ServeHTTP(context.Background(), srv, "tcp", "127.0.0.1:0", nil); err != nil {
			t.Fatalf("ServeHTTP() after stop = %v, want nil", err)
		}
	})

	t.Run("ServeHTTP returns listen error for invalid network", func(t *testing.T) {
		b := NewBase(nil)
		srv := &http.Server{Handler: http.NewServeMux(), ReadHeaderTimeout: time.Second}
		if err := b.ServeHTTP(context.Background(), srv, "bad-network", "127.0.0.1:0", nil); err == nil {
			t.Fatal("expected listen error")
		}
	})

	t.Run("ServeHTTP with invalid TLS config closes listener and returns error", func(t *testing.T) {
		b := NewBase(nil)
		srv := &http.Server{
			Handler:           http.NewServeMux(),
			ReadHeaderTimeout: time.Second,
			TLSConfig:         &tls.Config{},
		}
		if err := b.ServeHTTP(context.Background(), srv, "tcp", "127.0.0.1:0", srv.TLSConfig); err == nil {
			t.Fatal("expected ServeTLS error for empty TLS config")
		}
	})

	t.Run("CloseHTTP closes unserved listener and propagates error", func(t *testing.T) {
		wantErr := errors.New("unserved close err")
		b := NewBase(&stubListener{closeErr: wantErr})
		srv := &http.Server{Handler: http.NewServeMux(), ReadHeaderTimeout: time.Second}
		if err := b.CloseHTTP(srv); !errors.Is(err, wantErr) {
			t.Fatalf("CloseHTTP() = %v, want %v", err, wantErr)
		}
	})
}
