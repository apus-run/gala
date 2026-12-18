// Package transport provides shared listener, endpoint, readiness, and shutdown
// lifecycle primitives for gala transport servers.
package transport

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"

	"github.com/apus-run/gala/server"
	"github.com/apus-run/gala/server/internal/endpoint"
	"github.com/apus-run/gala/server/internal/host"
	"github.com/apus-run/gala/server/internal/shutdown"
)

// Base manages common listener, endpoint, readiness, and shutdown state.
type Base struct {
	mu        sync.Mutex
	stopped   bool
	serving   atomic.Bool
	ready     chan struct{}
	readyOnce sync.Once
	lis       net.Listener
	endpoint  *url.URL
}

func NewBase(lis net.Listener) Base    { return Base{ready: make(chan struct{}), lis: lis} }
func (b *Base) Ready() <-chan struct{} { return b.ready }
func (b *Base) Health() bool           { return b.serving.Load() }
func (b *Base) MarkStopped()           { b.serving.Store(false) }
func (b *Base) MarkServing()           { b.serving.Store(true); b.readyOnce.Do(func() { close(b.ready) }) }

func (b *Base) AcquireListener() (net.Listener, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped || b.lis == nil {
		return nil, false
	}
	return b.lis, true
}

func (b *Base) listenAndEndpointLocked(ctx context.Context, network, addr, scheme string, isSecure bool, closedErr error) error {
	if b.stopped {
		return closedErr
	}
	if b.lis == nil {
		lis, err := (&net.ListenConfig{}).Listen(ctx, network, addr)
		if err != nil {
			return err
		}
		b.lis = lis
	}
	if b.endpoint == nil {
		extracted, err := host.Extract(addr, b.lis)
		if err != nil {
			return err
		}
		b.endpoint = endpoint.NewEndpoint(endpoint.Scheme(scheme, isSecure), extracted)
	}
	return nil
}

func (b *Base) ListenAndEndpoint(ctx context.Context, network, addr, scheme string, isSecure bool, closedErr error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.listenAndEndpointLocked(ctx, network, addr, scheme, isSecure, closedErr)
}

func (b *Base) Endpoint(network, addr, scheme string, isSecure bool, closedErr error) (*url.URL, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.endpoint != nil {
		return b.endpoint, nil
	}
	if err := b.listenAndEndpointLocked(context.Background(), network, addr, scheme, isSecure, closedErr); err != nil {
		return nil, err
	}
	return b.endpoint, nil
}

func (b *Base) CloseUnservedListener() error {
	b.mu.Lock()
	b.stopped = true
	var lis net.Listener
	if !b.serving.Load() {
		lis = b.lis
		b.lis = nil
	}
	b.mu.Unlock()
	if lis != nil {
		if err := lis.Close(); !errors.Is(err, net.ErrClosed) {
			return err
		}
	}
	return nil
}

func (b *Base) StopWith(ctx context.Context, graceful func(context.Context) error, force func() error) error {
	err := shutdown.ShutdownWithContext(ctx, graceful, force)
	if closeErr := b.CloseUnservedListener(); err == nil {
		err = closeErr
	}
	return err
}

func (b *Base) ServeHTTP(ctx context.Context, srv *http.Server, network, addr string, tlsConf *tls.Config) error {
	if err := b.ListenAndEndpoint(ctx, network, addr, "http", tlsConf != nil, http.ErrServerClosed); err != nil {
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
	srv.BaseContext = func(net.Listener) context.Context {
		b.MarkServing()
		return server.RequestBaseContext(ctx)
	}
	lis, ok := b.AcquireListener()
	if !ok {
		return nil
	}
	defer b.MarkStopped()

	var err error
	if tlsConf != nil {
		slog.Info("[HTTPS] server listen on", "address", addr)
		err = srv.ServeTLS(lis, "", "")
	} else {
		slog.Info("[HTTP] server listen on", "address", addr)
		err = srv.Serve(lis)
	}
	if !errors.Is(err, http.ErrServerClosed) {
		if err != nil && tlsConf != nil && !b.Health() {
			_ = lis.Close()
		}
		return err
	}
	return nil
}

func (b *Base) StopHTTP(ctx context.Context, srv *http.Server) error {
	return b.StopWith(ctx, srv.Shutdown, srv.Close)
}

func (b *Base) CloseHTTP(srv *http.Server) error {
	err := srv.Close()
	if closeErr := b.CloseUnservedListener(); err == nil {
		err = closeErr
	}
	return err
}
