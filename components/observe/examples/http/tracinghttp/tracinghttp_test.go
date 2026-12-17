package tracinghttp_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/apus-run/gala/components/observe/adapters/oteltrace"
	"github.com/apus-run/gala/components/observe/examples/http/tracinghttp"
	"github.com/apus-run/gala/components/observe/tracing"
	"go.opentelemetry.io/otel/propagation"
)

const (
	upstreamTraceID     = "11111111111111111111111111111111"
	upstreamTraceparent = "00-" + upstreamTraceID + "-2222222222222222-01"
)

func serve(t *testing.T, h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestFilterSkipsSpanButKeepsUpstream(t *testing.T) {
	rec := newTraceRecorder()
	var seen string
	h := tracinghttp.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = tracing.TraceID(r.Context())
	}), tracinghttp.WithTracerProvider(rec), tracinghttp.WithPropagator(rec),
		tracinghttp.WithFilter(func(r *http.Request) bool { return r.URL.Path != "/healthz" }))

	req := httptest.NewRequest("GET", "/healthz", nil)
	req.Header.Set("Traceparent", upstreamTraceparent)
	serve(t, h, req)
	if len(rec.Spans()) != 0 {
		t.Fatalf("filtered request produced spans: %+v", rec.Spans())
	}
	if seen != upstreamTraceID {
		t.Fatalf("upstream trace not propagated through filtered request: %q", seen)
	}
}

func TestPublicEndpointWithNoServerSpan(t *testing.T) {
	for _, mode := range []string{"filtered", "noop"} {
		t.Run(mode, func(t *testing.T) {
			tp := tracing.NoopTracerProvider()
			opts := []tracinghttp.Option{tracinghttp.WithPublicEndpoint(),
				tracinghttp.WithPropagator(oteltrace.NewPropagator(propagation.TraceContext{}))}
			if mode == "filtered" {
				tp = newTraceRecorder()
				opts = append(opts, tracinghttp.WithFilter(func(*http.Request) bool { return false }))
			}
			opts = append(opts, tracinghttp.WithTracerProvider(tp))
			req := httptest.NewRequest("GET", "/", nil)
			req.Header.Set("Traceparent", upstreamTraceparent)
			serve(t, tracinghttp.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				out := propagation.MapCarrier{}
				propagation.TraceContext{}.Inject(r.Context(), out)
				if id := tracing.TraceID(r.Context()); id != "" || out.Get("traceparent") != "" {
					t.Errorf("public request inherited external parent %q", id)
				}
			}), opts...), req)
		})
	}
}

func TestPublicEndpointStartsNewTraceWithLink(t *testing.T) {
	rec := newTraceRecorder()
	h := tracinghttp.Handler(http.NotFoundHandler(),
		tracinghttp.WithTracerProvider(rec), tracinghttp.WithPropagator(rec), tracinghttp.WithPublicEndpoint())
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Traceparent", upstreamTraceparent)
	serve(t, h, req)

	s := rec.Spans()[0]
	if s.TraceID == upstreamTraceID || s.ParentID != "" {
		t.Fatalf("public endpoint trusted upstream: %+v", s)
	}
	if len(s.Links) != 1 || s.Links[0].SpanContext.TraceID != upstreamTraceID {
		t.Fatalf("missing link to upstream: %+v", s.Links)
	}
}

func TestNameFormatterMethodNormalizationAndAttrs(t *testing.T) {
	rec := newTraceRecorder()
	mux := http.NewServeMux()
	mux.HandleFunc("/items/{id}", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "12345") })
	h := tracinghttp.Handler(mux, tracinghttp.WithTracerProvider(rec),
		tracinghttp.WithSpanNameFormatter(func(r *http.Request, route string) string { return "HTTP " + route }),
		tracinghttp.WithRequestAttrs(func(r *http.Request) []slog.Attr {
			return []slog.Attr{slog.String("tenant", r.Header.Get("X-Tenant"))}
		}))

	req := httptest.NewRequest("PURGE", "/items/7", nil)
	req.Header.Set("X-Tenant", "acme")
	serve(t, h, req)

	s, ok := rec.SpanByName("HTTP /items/{id}")
	if !ok {
		t.Fatalf("spans: %+v", rec.Spans())
	}
	want := map[string]string{
		"http.request.method": "_OTHER", "http.request.method_original": "PURGE",
		"tenant": "acme", "http.response.body.size": "5", "http.route": "/items/{id}",
	}
	for k, v := range want {
		if s.Attrs[k] != v {
			t.Errorf("attr %s = %q, want %q", k, s.Attrs[k], v)
		}
	}
}

func TestUnmatchedRouteUsesMethodOnly(t *testing.T) {
	rec := newTraceRecorder()
	serve(t, tracinghttp.Handler(http.NotFoundHandler(), tracinghttp.WithTracerProvider(rec)),
		httptest.NewRequest("GET", "/random/123", nil))
	if _, ok := rec.SpanByName("GET"); !ok {
		t.Fatalf("raw path must never become the span name: %+v", rec.Spans())
	}
}

func TestPanicIsRecordedAndRepanicked(t *testing.T) {
	rec := newTraceRecorder()
	h := tracinghttp.Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }),
		tracinghttp.WithTracerProvider(rec))
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("panic swallowed")
			}
		}()
		serve(t, h, httptest.NewRequest("GET", "/", nil))
	}()
	s := rec.Spans()[0]
	if s.Status != tracing.StatusError || s.Attrs["http.response.status_code"] != "500" || len(s.Errors) != 1 {
		t.Fatalf("panic span = %+v", s)
	}

	// http.ErrAbortHandler 是约定的静默中止，不算错误
	rec.Reset()
	h = tracinghttp.Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }),
		tracinghttp.WithTracerProvider(rec))
	func() {
		defer func() { recover() }()
		serve(t, h, httptest.NewRequest("GET", "/", nil))
	}()
	if s := rec.Spans()[0]; len(s.Errors) != 0 {
		t.Fatalf("ErrAbortHandler recorded as error: %+v", s)
	}
}

func TestResponseWriterCapabilities(t *testing.T) {
	dst := httptest.NewRecorder()
	h := tracinghttp.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("ResponseController.Flush: %v", err)
		}
		if u, ok := w.(interface{ Unwrap() http.ResponseWriter }); !ok || u.Unwrap() != dst {
			t.Error("Unwrap did not return the original ResponseWriter")
		}
		if _, _, err := http.NewResponseController(w).Hijack(); !errors.Is(err, http.ErrNotSupported) {
			t.Errorf("Hijack = %v, want ErrNotSupported", err)
		}
	}), tracinghttp.WithTracerProvider(newTraceRecorder()))
	h.ServeHTTP(dst, httptest.NewRequest("GET", "/", nil))
	if !dst.Flushed {
		t.Error("Flush did not reach the underlying ResponseWriter")
	}
}

func TestClientSpanEndsWhenBodyClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Traceparent") == "" {
			t.Error("trace header not injected")
		}
		if r.URL.Query().Get("token") != "1" {
			t.Error("outgoing request lost its query")
		}
		io.WriteString(w, strings.Repeat("x", 1024))
	}))
	defer srv.Close()

	rec := newTraceRecorder()
	client := &http.Client{Transport: tracinghttp.Transport(nil,
		tracinghttp.WithTracerProvider(rec), tracinghttp.WithPropagator(rec))}
	resp, err := client.Get(srv.URL + "/orders/a%2Fb?token=1#private")
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Spans()) != 0 {
		t.Fatal("client span ended before body was consumed")
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	spans := rec.Spans()
	if len(spans) != 1 || spans[0].Kind != tracing.SpanKindClient || spans[0].Attrs["http.response.status_code"] != "200" {
		t.Fatalf("spans = %+v", spans)
	}
	if got := spans[0].Attrs["url.full"]; got != srv.URL+"/orders/a%2Fb" {
		t.Errorf("span url.full = %q", got)
	}
}

func TestClientMarks4xxAsError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	rec := newTraceRecorder()
	client := &http.Client{Transport: tracinghttp.Transport(nil, tracinghttp.WithTracerProvider(rec))}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if s := rec.Spans()[0]; s.Status != tracing.StatusError {
		t.Fatalf("client 404 status = %v", s.Status)
	}
}

func TestTruncatedResponseBodyRecordsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "10")
		io.WriteString(w, "short")
	}))
	defer srv.Close()
	rec := newTraceRecorder()
	client := &http.Client{Transport: tracinghttp.Transport(nil, tracinghttp.WithTracerProvider(rec))}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	spans := rec.Spans()
	if !errors.Is(err, io.ErrUnexpectedEOF) || len(spans) != 1 || spans[0].Status != tracing.StatusError ||
		len(spans[0].Errors) != 1 || !errors.Is(spans[0].Errors[0], err) {
		t.Fatalf("read=%v spans=%+v", err, spans)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestClientFilterAndTransportError(t *testing.T) {
	rec := newTraceRecorder()
	ctx, parent := rec.Tracer("app").Start(t.Context(), "caller")
	defer parent.End()
	want := errors.New("connection refused")
	var sent []string
	base := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		c := tracinghttp.HeaderCarrier(r.Header)
		keys := c.Keys()
		slices.Sort(keys)
		if !slices.Equal(keys, []string{"Traceparent", "X-Tenant"}) {
			t.Errorf("carrier keys=%v", keys)
		}
		sent = append(sent, c.Get("Traceparent"))
		return nil, want
	})
	client := tracinghttp.Transport(base, tracinghttp.WithTracerProvider(rec), tracinghttp.WithPropagator(rec),
		tracinghttp.WithFilter(func(r *http.Request) bool { return r.URL.Path != "/health" }),
		tracinghttp.WithRequestAttrs(func(*http.Request) []slog.Attr { return []slog.Attr{slog.String("tenant", "one")} }))
	for _, path := range []string{"/health", "/orders"} {
		req := httptest.NewRequestWithContext(ctx, "GET", "http://orders.example"+path, nil)
		req.Header.Set("X-Tenant", "one")
		if _, err := client.RoundTrip(req); err != want || req.Header.Get("Traceparent") != "" {
			t.Fatalf("path=%s err=%v headers=%v", path, err, req.Header)
		}
	}
	spans := rec.Spans()
	if len(sent) != 2 || len(spans) != 1 || len(spans[0].Errors) != 1 || spans[0].Errors[0] != want || spans[0].Attrs["tenant"] != "one" ||
		!strings.Contains(sent[0], parent.SpanContext().SpanID) || !strings.Contains(sent[1], spans[0].SpanID) {
		t.Fatalf("headers=%v spans=%+v", sent, spans)
	}
}

type failingCloseBody struct {
	io.Reader
	err error
}

func (b failingCloseBody) Close() error { return b.err }

func TestResponseBodyCloseErrorEndsSpanOnce(t *testing.T) {
	want := errors.New("close failed")
	rec := newTraceRecorder()
	base := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: failingCloseBody{strings.NewReader("ok"), want}}, nil
	})
	resp, err := tracinghttp.Transport(base, tracinghttp.WithTracerProvider(rec)).RoundTrip(httptest.NewRequest("GET", "/", nil))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := resp.Body.Close(); !errors.Is(err, want) {
			t.Fatal(err)
		}
	}
	spans := rec.Spans()
	if len(spans) != 1 || spans[0].Status != tracing.StatusError || len(spans[0].Errors) != 1 || spans[0].Errors[0] != want {
		t.Fatalf("spans=%+v", spans)
	}
}

// Keep the original error values so transport tests can check error identity.
type traceRecorder struct {
	oteltrace.Propagator
	mu    sync.Mutex
	spans []spanData
}

func newTraceRecorder() *traceRecorder {
	return &traceRecorder{Propagator: oteltrace.NewPropagator(propagation.TraceContext{})}
}

type spanData struct {
	Name                      string
	Kind                      tracing.SpanKind
	TraceID, SpanID, ParentID string
	Attrs                     map[string]string
	Status                    tracing.StatusCode
	Errors                    []error
	Links                     []tracing.Link
}

func (r *traceRecorder) Spans() []spanData {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.spans)
}

func (r *traceRecorder) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.spans = nil
}

func (r *traceRecorder) SpanByName(name string) (spanData, bool) {
	for _, s := range r.Spans() {
		if s.Name == name {
			return s, true
		}
	}
	return spanData{}, false
}

var nextSpanID atomic.Uint64

func (r *traceRecorder) Tracer(string) tracing.Tracer { return r }

func (r *traceRecorder) Start(ctx context.Context, name string, opts ...tracing.SpanOption) (context.Context, tracing.Span) {
	cfg := tracing.NewSpanConfig(opts...)
	parent := tracing.SpanFromContext(ctx).SpanContext()
	id := nextSpanID.Add(1)
	data := spanData{Name: name, Kind: cfg.Kind, TraceID: fmt.Sprintf("%032x", id), SpanID: fmt.Sprintf("%016x", id), Attrs: make(map[string]string), Links: cfg.Links}
	if parent.IsValid() && !cfg.NewRoot {
		data.TraceID, data.ParentID = parent.TraceID, parent.SpanID
	}
	s := &recordedSpan{rec: r, data: data}
	s.SetAttributes(cfg.Attrs...)
	return tracing.ContextWithSpan(ctx, s), s
}

type recordedSpan struct {
	rec   *traceRecorder
	data  spanData
	ended bool
}

func (s *recordedSpan) SpanContext() tracing.SpanContext {
	return tracing.SpanContext{TraceID: s.data.TraceID, SpanID: s.data.SpanID, Sampled: true}
}

func (s *recordedSpan) End() {
	s.rec.mu.Lock()
	defer s.rec.mu.Unlock()
	if !s.ended {
		s.rec.spans = append(s.rec.spans, s.data)
		s.ended = true
	}
}

func (s *recordedSpan) IsRecording() bool             { s.rec.mu.Lock(); defer s.rec.mu.Unlock(); return !s.ended }
func (s *recordedSpan) AddEvent(string, ...slog.Attr) {}
func (s *recordedSpan) SetName(name string) {
	s.rec.mu.Lock()
	defer s.rec.mu.Unlock()
	if !s.ended {
		s.data.Name = name
	}
}
func (s *recordedSpan) SetAttributes(attrs ...slog.Attr) {
	s.rec.mu.Lock()
	defer s.rec.mu.Unlock()
	if s.ended {
		return
	}
	for _, a := range attrs {
		s.data.Attrs[a.Key] = a.Value.Resolve().String()
	}
}
func (s *recordedSpan) RecordError(err error) {
	s.rec.mu.Lock()
	defer s.rec.mu.Unlock()
	if !s.ended && err != nil {
		s.data.Errors = append(s.data.Errors, err)
		s.data.Status = tracing.StatusError
	}
}
func (s *recordedSpan) SetStatus(code tracing.StatusCode, _ string) {
	s.rec.mu.Lock()
	defer s.rec.mu.Unlock()
	if !s.ended {
		s.data.Status = code
	}
}
