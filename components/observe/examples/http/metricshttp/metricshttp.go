// Package metricshttp 演示如何用 metrics 接口记录 net/http 指标。
//
//	handler := metricshttp.Handler(mux)
//	client  := &http.Client{Transport: metricshttp.Transport(nil)}
//
// 和 tracinghttp 一起用时放在里层：tracinghttp.Handler(metricshttp.Handler(mux))。
//
// 指标名遵循 OpenTelemetry HTTP 语义约定；Prometheus 适配器会转换为
// http_server_request_duration_seconds{http_request_method,http_route,http_response_status_code,error_type}。
package metricshttp

import (
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/apus-run/gala/components/observe/examples/http/internal/httproute"
	"github.com/apus-run/gala/components/observe/metrics"
)

// scope 沿用已导出的指标使用的名称。
const scope = "github.com/apus-run/gala/components/observe/metrics/metricshttp"

const (
	attrMethod    = "http.request.method"
	attrRoute     = "http.route"
	attrStatus    = "http.response.status_code"
	attrScheme    = "url.scheme"
	attrHost      = "server.address"
	attrErrorType = "error.type"
)

// OpenTelemetry 语义约定建议的 HTTP 耗时分桶（秒）。
var durationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10}

// body 大小分桶（字节）：100B … 100MB，按 10 倍增长。
var sizeBuckets = []float64{100, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8}

type config struct {
	mp      metrics.MeterProvider
	route   func(*http.Request) string
	filters []func(*http.Request) bool
	host    func(*http.Request) string
}

// Option 配置中间件；不传时跟随 metrics 的全局设置。
type Option func(*config)

func WithMeterProvider(mp metrics.MeterProvider) Option {
	return func(c *config) {
		if mp != nil {
			c.mp = mp
		}
	}
}

// WithRouteFunc 自定义路由名，必须返回低基数的值（路由模板）。返回空串时回退到默认规则。
func WithRouteFunc(f func(*http.Request) string) Option { return func(c *config) { c.route = f } }

// WithFilter 添加过滤器：任一过滤器返回 false 的请求不记录指标（例如 /healthz、/metrics）。
func WithFilter(f func(*http.Request) bool) Option {
	return func(c *config) {
		if f != nil {
			c.filters = append(c.filters, f)
		}
	}
}

// WithHostFunc 自定义客户端指标的 server.address 值，默认是 URL 的主机名。
// 访问大量不同主机（例如按租户域名）时，用它映射成服务名来控制基数。
func WithHostFunc(f func(*http.Request) string) Option { return func(c *config) { c.host = f } }

func newConfig(opts []Option) config {
	c := config{mp: metrics.GlobalMeterProvider()}
	for _, o := range opts {
		o(&c)
	}
	return c
}

func (c *config) skip(r *http.Request) bool {
	for _, f := range c.filters {
		if !f(r) {
			return true
		}
	}
	return false
}

// Middleware 返回 func(http.Handler) http.Handler 形式，适合 chi、alice 等中间件链。
func Middleware(opts ...Option) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler { return Handler(next, opts...) }
}

// Handler 记录服务端请求耗时、进行中的请求数、请求/响应 body 大小。
func Handler(next http.Handler, opts ...Option) http.Handler {
	c := newConfig(opts)
	m := c.mp.Meter(scope)
	reqLabels := metrics.WithLabels(attrMethod, attrRoute, attrStatus, attrScheme, attrErrorType)
	duration := m.Histogram("http.server.request.duration",
		metrics.WithUnit("s"),
		metrics.WithDescription("Duration of HTTP server requests."),
		reqLabels,
		metrics.WithBuckets(durationBuckets...),
	)
	active := m.UpDownCounter("http.server.active_requests",
		metrics.WithUnit("{request}"),
		metrics.WithDescription("Number of in-flight HTTP server requests."),
		metrics.WithLabels(attrMethod, attrScheme),
	)
	reqSize := m.Histogram("http.server.request.body.size",
		metrics.WithUnit("By"),
		metrics.WithDescription("Size of HTTP server request bodies (from Content-Length)."),
		metrics.WithLabels(attrMethod, attrRoute, attrStatus, attrScheme),
		metrics.WithBuckets(sizeBuckets...),
	)
	respSize := m.Histogram("http.server.response.body.size",
		metrics.WithUnit("By"),
		metrics.WithDescription("Size of HTTP server response bodies."),
		metrics.WithLabels(attrMethod, attrRoute, attrStatus, attrScheme),
		metrics.WithBuckets(sizeBuckets...),
	)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c.skip(r) {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		ctx := r.Context()
		method := slog.String(attrMethod, httproute.Method(r.Method))
		scheme := slog.String(attrScheme, httproute.Scheme(r))
		inFlight := metrics.Snapshot(active)
		inFlight.Add(ctx, 1, method, scheme)
		rec := httproute.NewStatusRecorder(w)

		record := func(status int, errType string) {
			inFlight.Add(ctx, -1, method, scheme)
			// 注意用 r（而不是新请求）：外层 tracinghttp 也能在同一个 r 上看到 Pattern
			route := slog.String(attrRoute, httproute.Route(r, c.route))
			code := slog.Int(attrStatus, status)
			if status >= 500 {
				errType = strconv.Itoa(status)
			}
			duration.Record(ctx, time.Since(start).Seconds(), method, route, code, scheme, slog.String(attrErrorType, errType))
			if r.ContentLength >= 0 {
				reqSize.Record(ctx, float64(r.ContentLength), method, route, code, scheme)
			}
			respSize.Record(ctx, float64(rec.Bytes), method, route, code, scheme)
		}
		defer func() {
			if v := recover(); v != nil {
				status := rec.Status
				errType := ""
				if !httproute.IsAbort(v) {
					status, errType = rec.StatusOnPanic(), "panic"
				}
				record(status, errType)
				panic(v)
			}
			record(rec.Status, "")
		}()
		next.ServeHTTP(rec, r) // 不替换 r
	})
}

// Transport 记录客户端请求耗时（到拿到响应头为止）。base 为 nil 时使用 http.DefaultTransport。
func Transport(base http.RoundTripper, opts ...Option) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	c := newConfig(opts)
	return &transport{base: base, cfg: c, duration: c.mp.Meter(scope).Histogram("http.client.request.duration",
		metrics.WithUnit("s"),
		metrics.WithDescription("Duration of HTTP client requests."),
		metrics.WithLabels(attrMethod, attrHost, attrStatus, attrErrorType),
		metrics.WithBuckets(durationBuckets...),
	)}
}

type transport struct {
	base     http.RoundTripper
	cfg      config
	duration metrics.Histogram
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.cfg.skip(req) {
		return t.base.RoundTrip(req)
	}
	start := time.Now()
	resp, err := t.base.RoundTrip(req)
	code, errType := 0, metrics.ErrorType(err) // code 0 表示没有拿到响应
	if err == nil {
		code = resp.StatusCode
		if code >= 400 {
			errType = strconv.Itoa(code)
		}
	}
	host := req.URL.Hostname()
	if t.cfg.host != nil {
		host = t.cfg.host(req)
	}
	t.duration.Record(req.Context(), time.Since(start).Seconds(),
		slog.String(attrMethod, httproute.Method(req.Method)),
		slog.String(attrHost, host),
		slog.Int(attrStatus, code),
		slog.String(attrErrorType, errType))
	return resp, err
}
