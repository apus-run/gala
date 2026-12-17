package metricshttp_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/apus-run/gala/components/observe/examples/http/metricshttp"
	"github.com/apus-run/gala/components/observe/metrics"
)

func TestServerMetrics(t *testing.T) {
	rec := newMetricRecorder()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /items/{id}", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "hello") })
	mux.HandleFunc("/healthz", func(http.ResponseWriter, *http.Request) {})
	h := metricshttp.Handler(mux, metricshttp.WithMeterProvider(rec),
		metricshttp.WithFilter(func(r *http.Request) bool { return r.URL.Path != "/healthz" }))

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/items/1", strings.NewReader("abc")))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("BREW", "/items/2", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/healthz", nil))

	duration := rec.Points("http.server.request.duration")
	if n := len(duration); n != 2 {
		t.Fatalf("duration points = %d, want 2 (healthz filtered)", n)
	}
	if rec.Sum("http.server.request.body.size", "http.route=/items/{id}") != 3 {
		t.Fatal("request body size")
	}
	if rec.Sum("http.server.response.body.size", "http.route=/items/{id}", "http.response.status_code=200") != 5 {
		t.Fatal("response body size")
	}
	if len(rec.Points("http.server.active_requests")) != 4 || // 两个请求各 +1、-1
		rec.Sum("http.server.active_requests") != 0 {
		t.Fatal("active requests")
	}
	other := 0
	for _, p := range duration {
		if p.Attrs["http.request.method"] == "_OTHER" {
			other++
		}
	}
	if other != 1 {
		t.Fatal("non-standard method should be normalized to _OTHER")
	}
}

func TestActiveRequestsAcrossProviderSwitch(t *testing.T) {
	const active = "http.server.active_requests"
	a, b := newMetricRecorder(), newMetricRecorder()
	var requests int
	h := metricshttp.Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests++
		if requests == 1 {
			if a.Sum(active) != 1 {
				t.Fatal("first request should be active on A")
			}
			metrics.SetMeterProvider(b)
		} else if b.Sum(active) != 1 {
			t.Fatal("second request should be active on B")
		}
	}))
	metrics.SetMeterProvider(a)
	t.Cleanup(func() { metrics.SetMeterProvider(nil) })
	for range 2 {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	}
	for _, rec := range []*metricRecorder{a, b} {
		if p := rec.Points(active); len(p) != 2 || p[0].Value != 1 || p[1].Value != -1 {
			t.Errorf("active requests = %+v", p)
		}
	}
}

func TestServerPanicRecords500(t *testing.T) {
	rec := newMetricRecorder()
	h := metricshttp.Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }),
		metricshttp.WithMeterProvider(rec))
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("panic swallowed")
			}
		}()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	}()
	if len(rec.Points("http.server.request.duration")) != 1 ||
		rec.Points("http.server.request.duration")[0].Attrs["http.response.status_code"] != "500" ||
		rec.Points("http.server.request.duration")[0].Attrs["error.type"] != "500" {
		t.Fatalf("%+v", rec.Points("http.server.request.duration"))
	}
	if rec.Sum("http.server.active_requests") != 0 {
		t.Fatal("active requests leaked on panic")
	}
}

type failRT struct{}

func TestFilteredClientUsesDefaultTransport(t *testing.T) {
	rec := newMetricRecorder()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) }))
	defer server.Close()
	client := &http.Client{Transport: metricshttp.Transport(nil, metricshttp.WithMeterProvider(rec), metricshttp.WithFilter(func(*http.Request) bool { return false }))}
	resp, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted || len(rec.Points("http.client.request.duration")) != 0 {
		t.Fatalf("status=%d metrics=%+v", resp.StatusCode, rec.Points("http.client.request.duration"))
	}
}

func (failRT) RoundTrip(*http.Request) (*http.Response, error) { return nil, errors.New("dial failed") }

func TestClientMetrics(t *testing.T) {
	rec := newMetricRecorder()
	client := &http.Client{Transport: metricshttp.Transport(failRT{}, metricshttp.WithMeterProvider(rec),
		metricshttp.WithHostFunc(func(*http.Request) string { return "tenant-api" }))}
	if _, err := client.Get("http://customer-123.example.com/"); err == nil {
		t.Fatal("expected error")
	}
	p := rec.Points("http.client.request.duration")[0]
	if p.Attrs["server.address"] != "tenant-api" || p.Attrs["http.response.status_code"] != "0" ||
		p.Attrs["error.type"] != "*errors.errorString" {
		t.Fatalf("%+v", p.Attrs)
	}
}

type point struct {
	Value float64
	Attrs map[string]string
}

type metricRecorder struct {
	mu     sync.Mutex
	points map[string][]point
}

func newMetricRecorder() *metricRecorder {
	return &metricRecorder{points: make(map[string][]point)}
}

func (r *metricRecorder) Points(name string) []point {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.points[name])
}

func (r *metricRecorder) Sum(name string, filters ...string) float64 {
	var sum float64
next:
	for _, p := range r.Points(name) {
		for _, f := range filters {
			k, v, _ := strings.Cut(f, "=")
			if p.Attrs[k] != v {
				continue next
			}
		}
		sum += p.Value
	}
	return sum
}

func (r *metricRecorder) Meter(scope string) metrics.Meter {
	return httpMeter{metrics.NoopMeterProvider().Meter(scope), r}
}

type httpMeter struct {
	metrics.Meter
	rec *metricRecorder
}

func (m httpMeter) Histogram(name string, opts ...metrics.Option) metrics.Histogram {
	return instrument{m.rec, name, metrics.NewConfig(opts...)}
}

func (m httpMeter) UpDownCounter(name string, opts ...metrics.Option) metrics.UpDownCounter {
	return instrument{m.rec, name, metrics.NewConfig(opts...)}
}

type instrument struct {
	rec  *metricRecorder
	name string
	cfg  metrics.Config
}

func (i instrument) Add(ctx context.Context, v float64, attrs ...slog.Attr) {
	i.Record(ctx, v, attrs...)
}

func (i instrument) Record(_ context.Context, v float64, attrs ...slog.Attr) {
	labels := make(map[string]string)
	for _, a := range i.cfg.Allowed(attrs) {
		labels[a.Key] = a.Value.Resolve().String()
	}
	i.rec.mu.Lock()
	defer i.rec.mu.Unlock()
	i.rec.points[i.name] = append(i.rec.points[i.name], point{v, labels})
}
