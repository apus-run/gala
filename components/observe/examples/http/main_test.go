package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/apus-run/gala/components/observe/examples/cache"
	"github.com/apus-run/gala/components/observe/examples/http/order"
	"github.com/apus-run/gala/components/observe/metrics"
	"github.com/apus-run/gala/components/observe/tracing"
)

func resetDemoGlobals(t *testing.T) {
	t.Helper()
	logger, writer, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(logger)
		log.SetOutput(writer)
		log.SetFlags(flags)
		metrics.SetMeterProvider(nil)
		tracing.SetTracerProvider(nil)
		tracing.SetPropagator(nil)
	})
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
}

func TestOrderServerLifecycle(t *testing.T) {
	resetDemoGlobals(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := run(t.Context(), ln.Addr().String()); !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("second server on the same address: %v, want EADDRINUSE", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- serveOrders(ctx, ln) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("shutdown: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("HTTP server did not shut down")
		}
	}()
	client := &http.Client{Timeout: 3 * time.Second}
	get := func(path string, status int) []byte {
		t.Helper()
		resp, err := client.Get("http://" + ln.Addr().String() + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != status {
			t.Fatalf("GET %s: HTTP %d, body=%s, err=%v", path, resp.StatusCode, body, err)
		}
		return body
	}
	if body := get("/healthz", http.StatusOK); string(body) != "ok" {
		t.Errorf("health = %s", body)
	}
	want := order.Order{ID: "demo", Amount: 9.9}
	for range 2 {
		var got order.Order
		body := get("/orders/demo", http.StatusOK)
		if err := json.Unmarshal(body, &got); err != nil || got != want {
			t.Fatalf("GET /orders/demo: body=%s, err=%v", body, err)
		}
	}
	scrape := string(get("/metrics", http.StatusOK))
	for _, sample := range []struct{ name, label string }{
		{"cache_lookups_total", `result="hit"`},
		{"cache_lookups_total", `result="miss"`},
		{"order_repo_operation_duration_seconds_count", `operation="OrderRepo.Get"`},
	} {
		var values []string
		for line := range strings.SplitSeq(scrape, "\n") {
			fields, ok := strings.CutPrefix(line, sample.name+"{")
			if !ok {
				continue
			}
			labels, value, _ := strings.Cut(fields, "} ")
			if slices.Contains(strings.Split(labels, ","), sample.label) {
				values = append(values, value)
			}
		}
		if len(values) != 1 || values[0] != "1" {
			t.Errorf("%s with %s = %v, want one series with value 1", sample.name, sample.label, values)
		}
	}
	if body := get("/orders/missing", http.StatusNotFound); !strings.Contains(string(body), "not found") {
		t.Errorf("missing order = %s", body)
	}
}

func TestServerReturnsListenerFailure(t *testing.T) {
	resetDemoGlobals(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	if err := serveOrders(t.Context(), ln); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("serve on closed listener = %v", err)
	}
}

func TestInvalidTraceExporterEndpointStopsStartup(t *testing.T) {
	resetDemoGlobals(t)
	// 路径解码后留下单个 %，无法作为 gRPC 目标地址。
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1/%25")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var escape url.EscapeError
	if err := run(ctx, "127.0.0.1:0"); !errors.As(err, &escape) {
		t.Fatalf("startup error = %v, want an invalid target URL", err)
	}
}

type unavailableRepo struct{ order.Repo }

func (unavailableRepo) Get(context.Context, string) (order.Order, error) {
	return order.Order{}, errors.New("database offline")
}

type disconnectedClient struct{ *httptest.ResponseRecorder }

func (disconnectedClient) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestOrderRouteReportsReadAndResponseErrors(t *testing.T) {
	resetDemoGlobals(t)
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	hot := cache.New("orders")
	defer hot.Close()
	hot.Set(t.Context(), "cached", order.Order{ID: "cached"})
	h := routes(unavailableRepo{}, hot, prometheus.NewRegistry())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/orders/new", nil))
	if w.Code != 500 || strings.Contains(w.Body.String(), "database offline") || !strings.Contains(logs.String(), "database offline") {
		t.Fatalf("status=%d body=%s logs=%s", w.Code, w.Body, logs.String())
	}
	logs.Reset()
	h.ServeHTTP(disconnectedClient{httptest.NewRecorder()}, httptest.NewRequest("GET", "/orders/cached", nil))
	if !strings.Contains(logs.String(), "write order") || !strings.Contains(logs.String(), io.ErrClosedPipe.Error()) {
		t.Fatalf("missing response write error: %s", logs.String())
	}
}

func TestConfiguredOTLPEndpointInstallsPropagation(t *testing.T) {
	resetDemoGlobals(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://"+ln.Addr().String())
	p, err := setupTracing(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := p.Shutdown(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	// 这个 trace ID 会被 10% 根采样器选中，子 span 应继承上游的未采样决定。
	const traceID = "00000000000000000000000000000001"
	in := tracing.MapCarrier{"traceparent": "00-" + traceID + "-00f067aa0ba902b7-00"}
	ctx := tracing.GlobalPropagator().Extract(t.Context(), in)
	child, s := tracing.GetTracer("test").Start(ctx, "work")
	s.End()
	out := tracing.MapCarrier{}
	tracing.GlobalPropagator().Inject(child, out)
	if val := out.Get("traceparent"); !strings.HasPrefix(val, "00-"+traceID+"-") || !strings.HasSuffix(val, "-00") || val == in.Get("traceparent") {
		t.Fatalf("downstream header=%q", val)
	}
}
