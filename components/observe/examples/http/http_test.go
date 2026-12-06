package main_test

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/apus-run/gala/components/observe/examples/http/metricshttp"
	"github.com/apus-run/gala/components/observe/examples/http/tracinghttp"
	"github.com/apus-run/gala/components/observe/metrics/metricstest"
	"github.com/apus-run/gala/components/observe/tracing"
	"github.com/apus-run/gala/components/observe/tracing/tracingtest"
)

// 两个独立中间件嵌套使用：tracing 在外，metrics 在内。
func TestHTTPTracingAndMetricsComposed(t *testing.T) {
	tr, mr := tracingtest.New(), metricstest.New()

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
		t.Fatalf("server span missing: %+v", tr.Spans())
	}
	var parent tracingtest.SpanData
	for _, s := range tr.Spans() {
		if s.SpanID == server.ParentID {
			parent = s
		}
	}
	if parent.Kind != tracing.SpanKindClient || parent.TraceID != server.TraceID ||
		handlerTraceIDs[server.Attrs["url.path"]] != server.TraceID {
		t.Fatalf("trace not propagated: parent=%+v server=%+v", parent, server)
	}
	fail, _ := tr.SpanByName("GET /fail")
	if fail.Status != tracing.StatusError {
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
			tr, mr := tracingtest.New(), metricstest.New()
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
			spans := tr.Spans()
			points := mr.Points("http.server.request.duration")
			if len(spans) != 1 || len(points) != 1 {
				t.Fatalf("got %d server spans and %d duration points, want one of each", len(spans), len(points))
			}
			if got := spans[0].Attrs["http.response.status_code"]; got != want {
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
			tr, mr := tracingtest.New(), metricstest.New()
			h := tracinghttp.Middleware(tracinghttp.WithTracerProvider(tr), tracinghttp.WithRouteFunc(route))(
				metricshttp.Middleware(metricshttp.WithMeterProvider(mr), metricshttp.WithRouteFunc(route))(next))
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "https://shop.example"+tc.path, nil))
			s, ok := tr.SpanByName("GET " + tc.route)
			p := mr.Points("http.server.request.duration")
			if !ok || s.Attrs["http.route"] != tc.route || s.Attrs["url.scheme"] != "https" ||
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
			tr, mr := tracingtest.New(), metricstest.New()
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
			spans, points := tr.Spans(), mr.Points("http.server.request.duration")
			if len(spans) != 1 || len(points) != 1 {
				t.Fatalf("got %d spans and %d duration points, want one of each", len(spans), len(points))
			}
			s, p := spans[0], points[0]
			want := fmt.Sprint(tc.status)
			wantErrors := 0
			if tc.wantPanic != nil {
				wantErrors = 1
			}
			if dst.Code != tc.status || s.Attrs["http.response.status_code"] != want || p.Attrs["http.response.status_code"] != want ||
				p.Attrs["error.type"] != tc.errType || len(s.Errors) != wantErrors {
				t.Fatalf("HTTP %d span=%+v point=%+v", dst.Code, s, p)
			}
		})
	}
}
