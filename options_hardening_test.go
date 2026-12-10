package gala

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"testing"
	"time"
)

func TestOptionsNilGuardsAndRegistryTimeout(t *testing.T) {
	u, err := url.Parse("http://127.0.0.1:8080")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var beforeStartCalled, afterStartCalled, beforeStopCalled, afterStopCalled bool
	app := New(
		nil,
		WithContext(ctx),
		WithSignal(),
		WithServers(nil),
		WithEndpoint(nil, u, nil),
		WithRegistryTimeout(0),
		WithRegistryTimeout(-5*time.Second),
		BeforeStart(nil),
		BeforeStart(func(context.Context) error {
			beforeStartCalled = true
			return nil
		}),
		AfterStart(nil),
		AfterStart(func(context.Context) error {
			afterStartCalled = true
			cancel()
			return nil
		}),
		BeforeStop(nil),
		BeforeStop(func(context.Context) error {
			beforeStopCalled = true
			return nil
		}),
		AfterStop(nil),
		AfterStop(func(context.Context) error {
			afterStopCalled = true
			return nil
		}),
	)

	if app.opts.registryTimeout != 10*time.Second {
		t.Fatalf("registryTimeout = %v, want default 10s", app.opts.registryTimeout)
	}

	opts := NewOptions(WithRegistryTimeout(3*time.Second), WithRegistryTimeout(0), WithRegistryTimeout(-time.Second))
	if opts.registryTimeout != 3*time.Second {
		t.Fatalf("registryTimeout after non-positive overrides = %v, want 3s", opts.registryTimeout)
	}

	if eps := app.Endpoint(); len(eps) != 1 || eps[0] != u.String() {
		t.Fatalf("Endpoint() = %v, want [%s]", eps, u.String())
	}

	// Also exercise defensive nil checks in Run/Ready/Endpoint when slices contain nil directly.
	app.opts.servers = append(app.opts.servers, nil)
	app.opts.endpoints = append(app.opts.endpoints, nil)
	app.opts.beforeStart = append(app.opts.beforeStart, nil)
	app.opts.afterStart = append(app.opts.afterStart, nil)
	app.opts.beforeStop = append(app.opts.beforeStop, nil)
	app.opts.afterStop = append(app.opts.afterStop, nil)

	if err := app.Run(); err != nil {
		t.Fatalf("Run() = %v, want nil", err)
	}
	if !beforeStartCalled || !afterStartCalled || !beforeStopCalled || !afterStopCalled {
		t.Fatalf("hooks called = (%v, %v, %v, %v), want all true",
			beforeStartCalled, afterStartCalled, beforeStopCalled, afterStopCalled)
	}
}

func TestContextConvenienceWrappers(t *testing.T) {
	ctx := context.Background()
	ctx = WithRequestMetadataLists(ctx, RequestMetadataLists{"k": {"v1", "v2"}})
	if got := GetRequestMetadataValues(ctx, "k"); !slices.Equal(got, []string{"v1", "v2"}) {
		t.Fatalf("GetRequestMetadataValues = %v, want [v1 v2]", got)
	}

	ctx = WithTraceID(ctx, "t-1")
	ctx = WithUserID(ctx, "u-2")
	ctx = WithColorTag(ctx, "green")
	if GetTraceID(ctx) != "t-1" || GetUserID(ctx) != "u-2" || GetColorTag(ctx) != "green" {
		t.Fatalf("got (%q, %q, %q)", GetTraceID(ctx), GetUserID(ctx), GetColorTag(ctx))
	}
}

type failingEndpointServer struct {
	epErr error
}

func (s failingEndpointServer) Start(ctx context.Context) error { <-ctx.Done(); return nil }
func (s failingEndpointServer) Stop(context.Context) error      { return nil }
func (s failingEndpointServer) Health() bool                    { return true }
func (s failingEndpointServer) Endpoint() (*url.URL, error)     { return nil, s.epErr }

func TestGalaReadyAndEndpointErrorCoverage(t *testing.T) {
	epErr := errors.New("endpoint unavailable")
	g := New(WithServers(failingEndpointServer{epErr: epErr}))
	if g.Ready() {
		t.Fatal("Ready() = true before Run")
	}
	if err := g.Run(); !errors.Is(err, epErr) {
		t.Fatalf("Run() = %v, want %v", err, epErr)
	}
}

type healthToggleServer struct {
	healthy bool
}

func (s *healthToggleServer) Start(ctx context.Context) error { <-ctx.Done(); return nil }
func (s *healthToggleServer) Stop(context.Context) error      { return nil }
func (s *healthToggleServer) Health() bool                    { return s.healthy }

func TestGalaReadyHealthCheck(t *testing.T) {
	srv := &healthToggleServer{healthy: true}
	g := New(WithServers(srv))
	g.opts.servers = append(g.opts.servers, nil)
	g.readyState.Store(1)
	if !g.Ready() {
		t.Fatal("Ready() = false when server healthy")
	}
	srv.healthy = false
	if g.Ready() {
		t.Fatal("Ready() = true when server unhealthy")
	}
	if eps := New().Endpoint(); len(eps) != 0 {
		t.Fatalf("empty Endpoint() = %v, want empty", eps)
	}
}
