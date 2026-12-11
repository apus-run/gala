package sse

import (
	"crypto/tls"
	"net"
	"net/http"
	"net/url"
	"time"

	galahttp "github.com/apus-run/gala/server/http"
)

// DefaultSubscriberBuffer is the default per-subscriber event queue capacity.
// DefaultSubscriberBuffer 是单个订阅者默认事件缓冲队列容量。
const DefaultSubscriberBuffer = 64

// DefaultStreamIDQueryKey is the default query parameter used to identify a stream.
// DefaultStreamIDQueryKey 是默认用于识别流 ID 的查询参数名。
const DefaultStreamIDQueryKey = "stream"

// BackpressurePolicy controls how a stream handles a subscriber whose event
// buffer is full during Publish or Broadcast.
// BackpressurePolicy 控制订阅者缓冲队列写满时的背压策略。
type BackpressurePolicy uint8

const (
	// BackpressureDropNewest drops the incoming event for the slow subscriber
	// without blocking other subscribers (default).
	// BackpressureDropNewest 丢弃当前新事件，不阻塞其他订阅者（默认）。
	BackpressureDropNewest BackpressurePolicy = iota
	// BackpressureDropOldest evicts one oldest queued event from the slow
	// subscriber's buffer to make room for the new event.
	// BackpressureDropOldest 驱逐慢订阅者队列中最旧的一条事件，写入新事件。
	BackpressureDropOldest
	// BackpressureDisconnect closes and removes the slow subscriber so it can
	// reconnect and resume via Last-Event-ID.
	// BackpressureDisconnect 断开并移除慢订阅者，由客户端通过 Last-Event-ID 重连恢复。
	BackpressureDisconnect
)

// FilterFunc wraps an http.Handler outside the SSE handler.
// FilterFunc 在 SSE 处理器外层包裹 http.Handler。
type FilterFunc func(http.Handler) http.Handler

// StreamIDExtractor extracts the target stream ID from an incoming request.
// StreamIDExtractor 从入站 HTTP 请求中提取目标流 ID。
type StreamIDExtractor func(*http.Request) string

// Authorizer validates an incoming SSE subscription request before upgrading
// the response to text/event-stream. Returning a non-nil error rejects the
// connection (HTTP 401 by default, or err.StatusCode() when implemented).
// Authorizer 在建立 SSE 长连接前校验请求；返回非 nil 错误时拒绝连接（默认 401，
// 若错误实现 StatusCode() int 则采用其状态码）。
type Authorizer func(*http.Request) error

// SubscriberHook is called when a subscriber connects to or disconnects from a stream.
// SubscriberHook 在订阅者接入或断开某个流时触发。
type SubscriberHook func(streamID string, r *http.Request)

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
	httpOpts          []galahttp.ServerOption
	endpoint          *url.URL
	filters           []FilterFunc
	path              string
	streamIDExtractor StreamIDExtractor
	authorizer        Authorizer
	onSubscribe       SubscriberHook
	onUnsubscribe     SubscriberHook
	bufferSize        int
	backpressure      BackpressurePolicy
	backpressureSet   bool
	autoStream        bool
	replaySize        int
	eventTTL          time.Duration
	heartbeat         time.Duration
	sendTimeout       time.Duration
	maxSubscribers    int
	maxAutoStreams    int
	autoStreamIdleTTL time.Duration
}

// DefaultOptions returns a new ServerOptions with package defaults.
// DefaultOptions 返回包含包默认值的 ServerOptions。
func DefaultOptions() *ServerOptions {
	return &ServerOptions{
		streamIDExtractor: queryStreamIDExtractor(DefaultStreamIDQueryKey),
		bufferSize:        DefaultSubscriberBuffer,
		backpressure:      BackpressureDropNewest,
		sendTimeout:       10 * time.Second,
		maxSubscribers:    1024,
		maxAutoStreams:    1024,
		autoStreamIdleTTL: 5 * time.Minute,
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
	if !o.backpressureSet {
		o.backpressure = BackpressureDropNewest
		if o.replaySize > 0 {
			o.backpressure = BackpressureDisconnect
		}
	}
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
// before entering the SSE handler. Nil filters are skipped.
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

// WithPath restricts SSE subscriptions to an exact URL path (e.g. "/events").
// Empty string (default) serves SSE on any path.
// WithPath 限定 SSE 订阅路径（如 "/events"）；为空（默认）时匹配任意路径。
func WithPath(path string) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.path = path
	})
}

// WithStreamIDQueryKey sets the query parameter name used to extract the stream
// ID (default "stream"). Empty string is ignored.
// WithStreamIDQueryKey 设置用于提取流 ID 的查询参数名（默认 "stream"）；空字符串忽略。
func WithStreamIDQueryKey(key string) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if key == "" {
			return
		}
		o.streamIDExtractor = queryStreamIDExtractor(key)
	})
}

// WithStreamIDExtractor sets a custom stream ID extractor; nil is ignored.
// WithStreamIDExtractor 自定义流 ID 提取函数（nil 忽略）。
func WithStreamIDExtractor(fn StreamIDExtractor) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if fn == nil {
			return
		}
		o.streamIDExtractor = fn
	})
}

// WithAuthorizer sets the request authorizer executed before upgrading to SSE.
// WithAuthorizer 设置建立 SSE 长连接前的鉴权函数。
func WithAuthorizer(fn Authorizer) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.authorizer = fn
	})
}

// WithOnSubscribe sets a callback invoked after a subscriber attaches to a stream.
// WithOnSubscribe 设置订阅者接入流之后的回调函数。
func WithOnSubscribe(fn SubscriberHook) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.onSubscribe = fn
	})
}

// WithOnUnsubscribe sets a callback invoked after a subscriber detaches from a stream.
// WithOnUnsubscribe 设置订阅者离开流之后的回调函数。
func WithOnUnsubscribe(fn SubscriberHook) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.onUnsubscribe = fn
	})
}

// WithBufferSize sets the per-subscriber buffered channel size (default 64).
// Non-positive values are ignored.
// WithBufferSize 设置单个订阅者的事件缓冲队列长度（默认 64）；非正值忽略。
func WithBufferSize(size int) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if size <= 0 {
			return
		}
		o.bufferSize = size
	})
}

// WithBackpressure sets the slow-subscriber backpressure policy (default
// BackpressureDropNewest).
// WithBackpressure 设置慢订阅者的背压策略（默认 BackpressureDropNewest）。
func WithBackpressure(policy BackpressurePolicy) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		switch policy {
		case BackpressureDropNewest, BackpressureDropOldest, BackpressureDisconnect:
			o.backpressure = policy
			o.backpressureSet = true
		}
	})
}

// WithAutoStream creates streams on demand when a subscriber connects.
// Empty automatic streams are removed immediately without replay and expire
// after an idle period with replay enabled.
// WithAutoStream 开启按需自动建流。未启用回放时，最后一个订阅者断开后仅回收自动创建的流。
func WithAutoStream(enable bool) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.autoStream = enable
	})
}

// WithMaxSubscribers sets the total number of concurrent SSE subscriptions
// (default 1024). Non-positive values leave the configured limit in place.
func WithMaxSubscribers(n int) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if n > 0 {
			o.maxSubscribers = n
		}
	})
}

// WithAutoStreamLimits bounds the number of automatically created streams and
// the idle time they retain replay history (defaults 1024 and five minutes).
// Non-positive values leave the corresponding configured limit in place.
func WithAutoStreamLimits(maxStreams int, idleTTL time.Duration) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if maxStreams > 0 {
			o.maxAutoStreams = maxStreams
		}
		if idleTTL > 0 {
			o.autoStreamIdleTTL = idleTTL
		}
	})
}

// WithReplay retains up to maxEvents per stream and defaults to disconnecting
// slow subscribers so they can resume. HTTP 409 means the cursor is no longer
// usable and the client must resync. Supply globally unique IDs if setting
// Event.ID explicitly. Non-positive disables replay (default 0).
// WithReplay 开启按流的有界 Last-Event-ID 重放，最多保留 maxEvents 条最近事件；
// 非正值禁用（默认 0）。
func WithReplay(maxEvents int) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if maxEvents <= 0 {
			o.replaySize = 0
			return
		}
		o.replaySize = maxEvents
	})
}

// WithEventTTL sets the maximum age of an event before it is skipped during
// delivery or replay. Non-positive disables TTL filtering (default 0).
// WithEventTTL 设置事件最大存活时长，过期事件在推送与重放时均被跳过；非正值禁用。
func WithEventTTL(d time.Duration) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if d <= 0 {
			o.eventTTL = 0
			return
		}
		o.eventTTL = d
	})
}

// WithHeartbeat enables periodic SSE comment heartbeats (": ping") at the given
// interval. Non-positive disables heartbeats (default 0).
// WithHeartbeat 开启周期性 SSE 注释心跳（": ping"）；非正值禁用（默认 0）。
func WithHeartbeat(interval time.Duration) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if interval <= 0 {
			o.heartbeat = 0
			return
		}
		o.heartbeat = interval
	})
}

// WithSendTimeout bounds each SSE frame write on a subscriber connection.
// Non-positive disables per-write deadlines (default 10s).
// WithSendTimeout 限制单帧 SSE 写入超时，避免僵尸连接阻塞 handler；非正值禁用。
func WithSendTimeout(d time.Duration) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if d <= 0 {
			o.sendTimeout = 0
			return
		}
		o.sendTimeout = d
	})
}

func queryStreamIDExtractor(key string) StreamIDExtractor {
	return func(r *http.Request) string {
		return r.URL.Query().Get(key)
	}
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
