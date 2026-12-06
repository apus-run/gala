// Package tracinghttp 演示如何用 tracing 接口追踪 net/http 请求。
//
//	handler := tracinghttp.Handler(mux)
//	client  := &http.Client{Transport: tracinghttp.Transport(nil)}
//
// 和 metricshttp 一起用时，tracing 必须在外层：
//
//	tracinghttp.Handler(metricshttp.Handler(mux))
//
// 原因：tracing 要把 span 放进 ctx，只能生成新的 *Request；metricshttp 不改 request，
// 所以 ServeMux 写入的 Pattern 两层都看得到，指标记录时 ctx 里也已有 span（exemplar）。
//
// chi、gorilla、echo 等框架用 Middleware 形式；非 ServeMux 路由用 WithRouteFunc 提供路由模板。
package tracinghttp

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"sync"

	"github.com/apus-run/gala/components/observe/examples/http/internal/httproute"
	"github.com/apus-run/gala/components/observe/tracing"
)

// scope 沿用已导出的追踪数据使用的名称。
const scope = "github.com/apus-run/gala/components/observe/tracing/tracinghttp"

// 属性名遵循 OpenTelemetry HTTP 语义约定。
const (
	attrMethod         = "http.request.method"
	attrMethodOriginal = "http.request.method_original"
	attrRoute          = "http.route"
	attrStatus         = "http.response.status_code"
	attrRespSize       = "http.response.body.size"
	attrPath           = "url.path"
	attrScheme         = "url.scheme"
	attrURL            = "url.full"
	attrHost           = "server.address"
	attrUserAgent      = "user_agent.original"
)

// HeaderCarrier 让 http.Header 满足 tracing.Carrier。
type HeaderCarrier http.Header

func (c HeaderCarrier) Get(k string) string { return http.Header(c).Get(k) }
func (c HeaderCarrier) Set(k, v string)     { http.Header(c).Set(k, v) }
func (c HeaderCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	return keys
}

type config struct {
	tp       tracing.TracerProvider
	prop     tracing.Propagator
	route    func(*http.Request) string
	filters  []func(*http.Request) bool
	nameFmt  func(r *http.Request, route string) string
	public   func(*http.Request) bool
	reqAttrs func(*http.Request) []slog.Attr
}

// Option 配置中间件；不传时跟随 tracing 的全局设置。
type Option func(*config)

func WithTracerProvider(tp tracing.TracerProvider) Option {
	return func(c *config) {
		if tp != nil {
			c.tp = tp
		}
	}
}
func WithPropagator(p tracing.Propagator) Option {
	return func(c *config) {
		if p != nil {
			c.prop = p
		}
	}
}

// WithRouteFunc 自定义路由名，必须返回低基数的值（路由模板）。返回空串时回退到默认规则。
// 默认使用 Go 1.22+ ServeMux 匹配到的模式。gin 可以用 c.FullPath()，echo 用 c.Path()。
func WithRouteFunc(f func(*http.Request) string) Option { return func(c *config) { c.route = f } }

// WithFilter 添加过滤器：任一过滤器返回 false 的请求不创建 span（例如健康检查）。
// 被过滤的私有入口和客户端仍透传上游链路。
func WithFilter(f func(*http.Request) bool) Option {
	return func(c *config) {
		if f != nil {
			c.filters = append(c.filters, f)
		}
	}
}

// WithSpanNameFormatter 自定义服务端 span 名。route 是解析出的路由模板。
// 默认 "GET /orders/{id}"，未匹配路由时只用 method（OTel 语义约定）。
func WithSpanNameFormatter(f func(r *http.Request, route string) string) Option {
	return func(c *config) { c.nameFmt = f }
}

// WithPublicEndpoint 把服务标记为公网入口：不把外部传入的链路当作父 span，
// 而是开启新链路并用 Link 关联它，防止外部伪造 trace id 污染内部链路和采样。
func WithPublicEndpoint() Option {
	return WithPublicEndpointFunc(func(*http.Request) bool { return true })
}

// WithPublicEndpointFunc 按请求判断是否为公网入口（例如根据来源网段）。
func WithPublicEndpointFunc(f func(*http.Request) bool) Option {
	return func(c *config) { c.public = f }
}

// WithRequestAttrs 为每个请求的 span 添加额外属性（例如租户、灰度标记）。
// 只影响 span，不影响指标，所以可以是高基数的值。
func WithRequestAttrs(f func(*http.Request) []slog.Attr) Option {
	return func(c *config) { c.reqAttrs = f }
}

func newConfig(opts []Option) config {
	c := config{tp: tracing.GlobalTracerProvider(), prop: tracing.GlobalPropagator()}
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

// Handler 提取上游链路，为每个请求创建 server span。
func Handler(next http.Handler, opts ...Option) http.Handler {
	c := newConfig(opts)
	tracer := c.tp.Tracer(scope)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream := c.prop.Extract(r.Context(), HeaderCarrier(r.Header))
		ctx := upstream
		public := c.public != nil && c.public(r)
		if public {
			ctx = r.Context()
		}
		if c.skip(r) {
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		method := httproute.Method(r.Method)
		attrs := []slog.Attr{
			slog.String(attrMethod, method),
			slog.String(attrPath, r.URL.Path),
			slog.String(attrScheme, httproute.Scheme(r)),
			slog.String(attrHost, r.Host),
		}
		if method != r.Method {
			attrs = append(attrs, slog.String(attrMethodOriginal, r.Method))
		}
		if ua := r.UserAgent(); ua != "" {
			attrs = append(attrs, slog.String(attrUserAgent, ua))
		}
		if c.reqAttrs != nil {
			attrs = append(attrs, c.reqAttrs(r)...)
		}
		sopts := []tracing.SpanOption{tracing.WithSpanKind(tracing.SpanKindServer), tracing.WithAttrs(attrs...)}
		if public {
			sopts = append(sopts, tracing.WithNewRoot(), tracing.WithLinks(tracing.LinkFromContext(upstream)))
		}

		ctx, span := tracer.Start(ctx, method, sopts...)
		r = r.WithContext(ctx)
		rec := httproute.NewStatusRecorder(w)

		defer func() {
			status := rec.Status
			if v := recover(); v != nil {
				if !httproute.IsAbort(v) {
					status = rec.StatusOnPanic()
					span.RecordError(fmt.Errorf("panic: %v", v))
				}
				finish(span, r, &c, rec, status)
				panic(v) // 交还给 net/http（或外层 recover 中间件）处理
			}
			finish(span, r, &c, rec, status)
		}()
		next.ServeHTTP(rec, r)
	})
}

func finish(span tracing.Span, r *http.Request, c *config, rec *httproute.StatusRecorder, status int) {
	route := httproute.Route(r, c.route)
	name := httproute.Method(r.Method)
	if c.nameFmt != nil {
		name = c.nameFmt(r, route)
	} else if route != "unmatched" {
		name += " " + route
	}
	span.SetName(name)
	span.SetAttributes(
		slog.String(attrRoute, route),
		slog.Int(attrStatus, status),
		slog.Int64(attrRespSize, rec.Bytes),
	)
	if status >= 500 { // 服务端只把 5xx 视为错误，4xx 是调用方的问题
		span.SetStatus(tracing.StatusError, http.StatusText(status))
	}
	span.End()
}

// Transport 为出站请求创建 client span 并注入链路头。base 为 nil 时使用 http.DefaultTransport。
//
// span 在响应 body 读完或关闭时结束，因此包含读取 body 的时间（与 otelhttp 一致）。
// 调用方必须关闭 resp.Body（这本来就是 net/http 的要求），否则 span 不会结束。
func Transport(base http.RoundTripper, opts ...Option) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	c := newConfig(opts)
	return &transport{base: base, tracer: c.tp.Tracer(scope), cfg: c}
}

type transport struct {
	base   http.RoundTripper
	tracer tracing.Tracer
	cfg    config
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.cfg.skip(req) {
		req = req.Clone(req.Context())
		t.cfg.prop.Inject(req.Context(), HeaderCarrier(req.Header))
		return t.base.RoundTrip(req)
	}
	method := httproute.Method(req.Method)
	// 查询串、片段和用户信息可能携带凭据，span 只记录目标地址和路径。
	spanURL := url.URL{Scheme: req.URL.Scheme, Host: req.URL.Host, Path: req.URL.Path, RawPath: req.URL.RawPath}
	attrs := []slog.Attr{
		slog.String(attrMethod, method),
		slog.String(attrHost, req.URL.Hostname()),
		slog.String(attrURL, spanURL.String()),
	}
	if t.cfg.reqAttrs != nil {
		attrs = append(attrs, t.cfg.reqAttrs(req)...)
	}
	ctx, span := t.tracer.Start(req.Context(), method,
		tracing.WithSpanKind(tracing.SpanKindClient), tracing.WithAttrs(attrs...))

	req = req.Clone(ctx) // RoundTripper 不能修改调用方的请求
	t.cfg.prop.Inject(ctx, HeaderCarrier(req.Header))

	resp, err := t.base.RoundTrip(req)
	if err != nil {
		span.RecordError(err)
		span.End()
		return nil, err
	}
	span.SetAttributes(slog.Int(attrStatus, resp.StatusCode))
	if resp.StatusCode >= 400 { // 客户端视角 4xx 也是失败
		span.SetStatus(tracing.StatusError, strconv.Itoa(resp.StatusCode))
	}
	// 101 的 body 是双向连接（io.ReadWriteCloser），包装会破坏它
	if resp.Body == nil || resp.Body == http.NoBody || resp.StatusCode == http.StatusSwitchingProtocols {
		span.End()
		return resp, nil
	}
	resp.Body = &endOnClose{ReadCloser: resp.Body, span: span}
	return resp, nil
}

// endOnClose 在 body 读到 EOF/出错或被关闭时结束 span（只结束一次）。
type endOnClose struct {
	io.ReadCloser
	once sync.Once
	span tracing.Span
}

func (b *endOnClose) finish(err error) {
	b.once.Do(func() {
		if err != nil && !errors.Is(err, io.EOF) {
			b.span.RecordError(err)
		}
		b.span.End()
	})
}

func (b *endOnClose) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.finish(err)
	}
	return n, err
}

func (b *endOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.finish(err)
	return err
}
