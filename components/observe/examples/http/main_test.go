package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/apus-run/gala/components/observe/adapters/oteltrace"
	"github.com/apus-run/gala/components/observe/examples/cache"
	"github.com/apus-run/gala/components/observe/examples/http/metricshttp"
	"github.com/apus-run/gala/components/observe/examples/http/order"
	"github.com/apus-run/gala/components/observe/examples/http/tracinghttp"
	"github.com/apus-run/gala/components/observe/metrics"
	"github.com/apus-run/gala/components/observe/tracing"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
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

// 两个独立中间件嵌套使用：tracing 在外，metrics 在内。
func TestHTTPTracingAndMetricsComposed(t *testing.T) {
	tr, mr := newTraceRecorder(), newMetricRecorder()

	handlerTraceIDs := map[string]string{} // 请求路径 -> handler 内看到的 trace id
	mux := http.NewServeMux()
	mux.HandleFunc("GET /orders/{id}", func(w http.ResponseWriter, r *http.Request) {
		handlerTraceIDs[r.URL.Path] = tracing.TraceID(r.Context())
		io.WriteString(w, r.PathValue("id"))
	})
	mux.HandleFunc("GET /fail", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})

	h := tracinghttp.Handler(
		metricshttp.Handler(mux, metricshttp.WithMeterProvider(mr)),
		tracinghttp.WithTracerProvider(tr), tracinghttp.WithPropagator(tr),
	)
	srv := httptest.NewServer(h)
	defer srv.Close()

	client := &http.Client{Transport: metricshttp.Transport(
		tracinghttp.Transport(nil, tracinghttp.WithTracerProvider(tr), tracinghttp.WithPropagator(tr)),
		metricshttp.WithMeterProvider(mr),
	)}
	for _, path := range []string{"/orders/1", "/orders/2", "/fail"} {
		resp, err := client.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	// tracing：路由模板作为 span 名，client → server 链路贯通
	server, ok := tr.SpanByName("GET /orders/{id}")
	if !ok {
		t.Fatalf("server span missing: %+v", tr.Ended())
	}
	var parent sdktrace.ReadOnlySpan
	for _, s := range tr.Ended() {
		if s.SpanContext().SpanID() == server.Parent().SpanID() {
			parent = s
		}
	}
	if parent == nil || parent.SpanKind() != trace.SpanKindClient || parent.SpanContext().TraceID() != server.SpanContext().TraceID() ||
		handlerTraceIDs[spanAttr(server, "url.path")] != server.SpanContext().TraceID().String() {
		t.Fatalf("trace not propagated: parent=%+v server=%+v", parent, server)
	}
	fail, ok := tr.SpanByName("GET /fail")
	if !ok || fail.Status().Code != codes.Error {
		t.Fatal("5xx should mark span as error")
	}

	// metrics：外层（tracing）和内层（metrics）都拿到了路由模板
	if n := len(mr.Points("http.server.request.duration")); n != 3 {
		t.Fatalf("server points = %d", n)
	}
	for _, p := range mr.Points("http.server.request.duration") {
		if r := p.Attrs["http.route"]; r != "/orders/{id}" && r != "/fail" {
			t.Fatalf("route label = %q", r)
		}
	}
	if len(mr.Points("http.client.request.duration")) != 3 {
		t.Fatal("client duration missing")
	}
	if mr.Sum("http.server.active_requests") != 0 {
		t.Fatal("active requests should net to zero")
	}
}

func TestHTTPServerFinalStatusCode(t *testing.T) {
	for _, status := range []int{http.StatusSwitchingProtocols, http.StatusCreated} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			tr, mr := newTraceRecorder(), newMetricRecorder()
			next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusEarlyHints)
				w.WriteHeader(status)
			})
			server := httptest.NewServer(tracinghttp.Handler(
				metricshttp.Handler(next, metricshttp.WithMeterProvider(mr)),
				tracinghttp.WithTracerProvider(tr),
			))
			resp, err := server.Client().Get(server.URL)
			server.Close() // 等待服务端中间件完成记录。
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != status {
				t.Fatalf("HTTP status = %d, want %d", resp.StatusCode, status)
			}

			want := fmt.Sprint(status)
			spans := tr.Ended()
			points := mr.Points("http.server.request.duration")
			if len(spans) != 1 || len(points) != 1 {
				t.Fatalf("got %d server spans and %d duration points, want one of each", len(spans), len(points))
			}
			if got := spanAttr(spans[0], "http.response.status_code"); got != want {
				t.Errorf("span status = %s, want %s", got, want)
			}
			if got := points[0].Attrs["http.response.status_code"]; got != want {
				t.Errorf("duration metric status = %s, want %s", got, want)
			}
		})
	}
}

func TestRoutingThroughMiddlewareFactories(t *testing.T) {
	route := func(r *http.Request) string {
		if r.URL.Path == "/custom" {
			return "/tenant/{id}"
		}
		return ""
	}
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { r.Pattern = "GET shop.example/orders/{id}" })
	for _, tc := range []struct{ path, route string }{{"/custom", "/tenant/{id}"}, {"/orders/42", "/orders/{id}"}} {
		t.Run(tc.path, func(t *testing.T) {
			tr, mr := newTraceRecorder(), newMetricRecorder()
			h := tracinghttp.Middleware(tracinghttp.WithTracerProvider(tr), tracinghttp.WithRouteFunc(route))(
				metricshttp.Middleware(metricshttp.WithMeterProvider(mr), metricshttp.WithRouteFunc(route))(next))
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "https://shop.example"+tc.path, nil))
			s, ok := tr.SpanByName("GET " + tc.route)
			p := mr.Points("http.server.request.duration")
			if !ok || spanAttr(s, "http.route") != tc.route || spanAttr(s, "url.scheme") != "https" ||
				len(p) != 1 || p[0].Attrs["http.route"] != tc.route || p[0].Attrs["url.scheme"] != "https" {
				t.Fatalf("span=%+v points=%+v", s, p)
			}
		})
	}
}

type writerWithoutFlush struct{ http.ResponseWriter }

func TestHTTPStatusAfterFlushAndPanic(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		errType   string
		wantPanic any
	}{
		{"committed", http.StatusCreated, "panic", "handler failed"},
		{"flushed", http.StatusOK, "panic", "handler failed"},
		{"unsupported flush", http.StatusServiceUnavailable, "503", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr, mr := newTraceRecorder(), newMetricRecorder()
			dst := httptest.NewRecorder()
			var w http.ResponseWriter = dst
			if tc.name == "unsupported flush" {
				w = writerWithoutFlush{w}
			}
			h := tracinghttp.Handler(metricshttp.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				switch tc.name {
				case "flushed":
					flusher, ok := w.(http.Flusher)
					if !ok {
						t.Fatal("wrapped ResponseWriter lost http.Flusher")
					}
					flusher.Flush()
					if !dst.Flushed {
						t.Error("Flush did not reach the underlying ResponseWriter")
					}
				case "unsupported flush":
					if err := http.NewResponseController(w).Flush(); !errors.Is(err, http.ErrNotSupported) {
						t.Errorf("Flush = %v", err)
					}
					w.WriteHeader(tc.status)
				default:
					w.WriteHeader(tc.status)
				}
				if tc.wantPanic != nil {
					panic(tc.wantPanic)
				}
			}), metricshttp.WithMeterProvider(mr)), tracinghttp.WithTracerProvider(tr))
			func() {
				defer func() {
					if got := recover(); got != tc.wantPanic {
						t.Errorf("panic = %v, want %v", got, tc.wantPanic)
					}
				}()
				h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
			}()
			spans, points := tr.Ended(), mr.Points("http.server.request.duration")
			if len(spans) != 1 || len(points) != 1 {
				t.Fatalf("got %d spans and %d duration points, want one of each", len(spans), len(points))
			}
			s, p := spans[0], points[0]
			want := fmt.Sprint(tc.status)
			wantErrors := 0
			if tc.wantPanic != nil {
				wantErrors = 1
			}
			if dst.Code != tc.status || spanAttr(s, "http.response.status_code") != want || p.Attrs["http.response.status_code"] != want ||
				p.Attrs["error.type"] != tc.errType || countExceptions(s) != wantErrors {
				t.Fatalf("HTTP %d span=%+v point=%+v", dst.Code, s, p)
			}
		})
	}
}

type httpTracer struct {
	*oteltrace.TracerProvider
	oteltrace.Propagator
	*tracetest.SpanRecorder
}

func newTraceRecorder() httpTracer {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	return httpTracer{oteltrace.New(tp), oteltrace.NewPropagator(propagation.TraceContext{}), rec}
}

func (tr httpTracer) SpanByName(name string) (sdktrace.ReadOnlySpan, bool) {
	for _, span := range tr.Ended() {
		if span.Name() == name {
			return span, true
		}
	}
	return nil, false
}

func spanAttr(span sdktrace.ReadOnlySpan, key string) string {
	for _, a := range span.Attributes() {
		if string(a.Key) == key {
			return a.Value.Emit()
		}
	}
	return ""
}

func countExceptions(span sdktrace.ReadOnlySpan) int {
	n := 0
	for _, ev := range span.Events() {
		if ev.Name == "exception" {
			n++
		}
	}
	return n
}

type metricRecorder struct {
	mu           sync.Mutex
	measurements map[string][]point
}

type point struct {
	Value float64
	Attrs map[string]string
}

func newMetricRecorder() *metricRecorder {
	return &metricRecorder{measurements: make(map[string][]point)}
}

func (r *metricRecorder) Points(name string) []point {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.measurements[name])
}

func (r *metricRecorder) Sum(name string) float64 {
	var sum float64
	for _, p := range r.Points(name) {
		sum += p.Value
	}
	return sum
}

func (r *metricRecorder) Meter(scope string) metrics.Meter {
	return httpMeter{metrics.NoopMeterProvider().Meter(scope), r}
}

type httpMeter struct {
	metrics.Meter
	r *metricRecorder
}

func (m httpMeter) Histogram(name string, opts ...metrics.Option) metrics.Histogram {
	return measurement{m.r, name, metrics.NewConfig(opts...)}
}
func (m httpMeter) UpDownCounter(name string, opts ...metrics.Option) metrics.UpDownCounter {
	return measurement{m.r, name, metrics.NewConfig(opts...)}
}

type measurement struct {
	r    *metricRecorder
	name string
	cfg  metrics.Config
}

func (m measurement) Add(ctx context.Context, v float64, attrs ...slog.Attr) {
	m.Record(ctx, v, attrs...)
}
func (m measurement) Record(_ context.Context, v float64, attrs ...slog.Attr) {
	labels := make(map[string]string)
	for _, a := range m.cfg.Allowed(attrs) {
		labels[a.Key] = a.Value.Resolve().String()
	}
	m.r.mu.Lock()
	defer m.r.mu.Unlock()
	m.r.measurements[m.name] = append(m.r.measurements[m.name], point{v, labels})
}
