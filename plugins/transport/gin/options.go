package gin

import (
	"crypto/tls"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/gin-gonic/gin"

	galahttp "github.com/apus-run/gala/server/http"
	"github.com/apus-run/gala/server/middleware"
)

// FilterFunc wraps an http.Handler outside the Gin engine.
// FilterFunc 在 Gin 引擎外层包裹 http.Handler。
type FilterFunc func(http.Handler) http.Handler

// ErrorEncoder writes an error response when a bridged middleware returns an
// error before any response bytes are written.
// ErrorEncoder 在桥接中间件返回错误且尚未写入响应时负责输出错误响应。
type ErrorEncoder func(http.ResponseWriter, *http.Request, error)

// ServerOption configures ServerOptions.
// ServerOption 用于配置 ServerOptions 的选项接口。
type ServerOption interface {
	apply(*ServerOptions)
}

// ServerOptionFunc adapts a plain function to ServerOption.
// ServerOptionFunc 将普通函数适配为 ServerOption。
type ServerOptionFunc func(*ServerOptions)

func (f ServerOptionFunc) apply(o *ServerOptions) {
	f(o)
}

// ServerOptions holds the configuration for constructing a [Server].
// ServerOptions 保存构造 [Server] 所需的配置选项。
type ServerOptions struct {
	engine         *gin.Engine
	httpOpts       []galahttp.ServerOption
	endpoint       *url.URL
	filters        []FilterFunc
	middlewares    []middleware.Middleware
	errorEncoder   ErrorEncoder
	requestTimeout time.Duration
	strictSlash    *bool
}

// DefaultOptions returns a new ServerOptions with package defaults.
// DefaultOptions 返回包含包默认值的 ServerOptions。
func DefaultOptions() *ServerOptions {
	return &ServerOptions{
		errorEncoder: DefaultErrorEncoder,
	}
}

// NewOptions builds ServerOptions from defaults and applies opts in order.
// NewOptions 从默认值出发按顺序应用 opts 构造 ServerOptions。
func NewOptions(opts ...ServerOption) *ServerOptions {
	o := DefaultOptions()
	o.Apply(opts...)
	return o
}

// Apply applies opts in place, ignoring any nil options.
// Apply 按顺序原地应用选项，自动忽略 nil 选项。
func (o *ServerOptions) Apply(opts ...ServerOption) {
	for _, opt := range opts {
		if opt != nil {
			opt.apply(o)
		}
	}
}

// WithEngine injects a pre-configured *gin.Engine; nil is ignored. The caller
// owns the injected engine's trusted proxy configuration.
// NewServer never calls gin.SetMode to avoid global data races.
// WithEngine 注入自定义的 *gin.Engine（nil 忽略）；NewServer 不调用 gin.SetMode 以避免全局数据竞争。
func WithEngine(engine *gin.Engine) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if engine == nil {
			return
		}
		o.engine = engine
	})
}

// WithNetwork sets the listening network type (default "tcp").
// WithNetwork 设置监听的网络类型（默认 "tcp"）。
func WithNetwork(network string) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.httpOpts = append(o.httpOpts, galahttp.WithNetwork(network))
	})
}

// WithAddress sets the listening address (default ":0").
// WithAddress 设置监听地址（默认 ":0"）。
func WithAddress(addr string) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.httpOpts = append(o.httpOpts, galahttp.WithAddress(addr))
	})
}

// WithListener injects a pre-bound net.Listener.
// WithListener 注入预绑定的 net.Listener。
func WithListener(lis net.Listener) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.httpOpts = append(o.httpOpts, galahttp.WithListener(lis))
	})
}

// WithTLSConfig configures TLS for the server.
// WithTLSConfig 设置服务器的 TLS 配置。
func WithTLSConfig(cfg *tls.Config) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.httpOpts = append(o.httpOpts, galahttp.WithTlsConfig(cfg))
	})
}

// WithEndpoint explicitly overrides the URL returned by [Server.Endpoint].
// A defensive copy is stored so caller mutations do not affect the server.
// WithEndpoint 显式覆盖 [Server.Endpoint] 的返回值，内部做防御性拷贝。
func WithEndpoint(ep *url.URL) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.endpoint = cloneURL(ep)
	})
}

// WithReadTimeout sets the HTTP server read timeout (default 5s).
// WithReadTimeout 设置读取超时时间（默认 5s）。
func WithReadTimeout(d time.Duration) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.httpOpts = append(o.httpOpts, galahttp.WithReadTimeout(d))
	})
}

// WithWriteTimeout sets the HTTP server write timeout (default 30s).
// WithWriteTimeout 设置写入超时时间（默认 30s）。
func WithWriteTimeout(d time.Duration) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.httpOpts = append(o.httpOpts, galahttp.WithWriteTimeout(d))
	})
}

// WithIdleTimeout sets the HTTP server idle connection timeout (default 60s).
// WithIdleTimeout 设置空闲连接超时时间（默认 60s）。
func WithIdleTimeout(d time.Duration) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.httpOpts = append(o.httpOpts, galahttp.WithIdleTimeout(d))
	})
}

// WithMaxHeaderBytes sets the maximum size of request headers (default 1MB).
// WithMaxHeaderBytes 设置最大请求头大小（默认 1MB）。
func WithMaxHeaderBytes(n int) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.httpOpts = append(o.httpOpts, galahttp.WithMaxHeaderBytes(n))
	})
}

// WithMetadataHeaders configures the HTTP request headers automatically
// extracted into server.RequestMetadata. Passing no arguments disables
// automatic extraction.
// WithMetadataHeaders 设置自动提取到 server.RequestMetadata 的请求头；不传参数即禁用自动提取。
func WithMetadataHeaders(headers ...string) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.httpOpts = append(o.httpOpts, galahttp.WithMetadataHeaders(headers...))
	})
}

// WithFilters appends outer HTTP filters executed from outermost to innermost
// before entering the Gin engine. Nil filters are skipped.
// WithFilters 追加外层 HTTP Filter，按传入顺序从外到内执行，自动跳过 nil。
func WithFilters(filters ...FilterFunc) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		for _, f := range filters {
			if f != nil {
				o.filters = append(o.filters, f)
			}
		}
	})
}

// WithMiddlewares appends protocol-independent Gala middlewares executed from
// outermost to innermost inside the Gin engine. Nil middlewares are skipped.
// WithMiddlewares 追加 Gala 协议无关中间件，按传入顺序从外到内执行，自动跳过 nil。
func WithMiddlewares(mws ...middleware.Middleware) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		for _, mw := range mws {
			if mw != nil {
				o.middlewares = append(o.middlewares, mw)
			}
		}
	})
}

// WithErrorEncoder sets the error encoder for bridged middlewares; nil is ignored.
// WithErrorEncoder 自定义桥接中间件错误编码器（nil 忽略）。
func WithErrorEncoder(enc ErrorEncoder) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if enc == nil {
			return
		}
		o.errorEncoder = enc
	})
}

// WithRequestTimeout enables a per-request context.WithTimeout middleware when
// d > 0. Zero or negative disables it (default).
// WithRequestTimeout 在 d > 0 时挂载请求级 context.WithTimeout 中间件，默认关闭（0）。
func WithRequestTimeout(d time.Duration) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.requestTimeout = d
	})
}

// WithStrictSlash explicitly sets Engine.RedirectTrailingSlash.
// When omitted, the engine's existing setting is preserved.
// WithStrictSlash 显式设置 Engine.RedirectTrailingSlash；未调用时保持 Engine 原值。
func WithStrictSlash(enable bool) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		v := enable
		o.strictSlash = &v
	})
}

func cloneURL(u *url.URL) *url.URL {
	if u == nil {
		return nil
	}
	cp := *u
	if u.User != nil {
		user := *u.User
		cp.User = &user
	}
	return &cp
}
