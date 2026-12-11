package ws

import (
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	galahttp "github.com/apus-run/gala/server/http"
)

const (
	defaultPath             = "/ws"
	defaultHandshakeTimeout = 10 * time.Second
	defaultReadLimit        = 1 << 20 // 1 MiB
	defaultWriteWait        = 10 * time.Second
	defaultSendBufferSize   = 256
)

// FilterFunc wraps an http.Handler outside the WebSocket upgrade handler.
// Ideal for pre-upgrade authentication, CORS, rate limiting, and logging.
// FilterFunc 在 WebSocket 升级处理器外层包裹 http.Handler，适合升级前鉴权、CORS 与限流。
type FilterFunc func(http.Handler) http.Handler

// ConnectHandler is invoked after a WebSocket connection is upgraded and
// registered. Returning a non-nil error closes the session immediately.
// ConnectHandler 在连接升级并登记后触发；返回非 nil 错误会立即关闭会话。
type ConnectHandler func(s *Session) error

// MessageHandler processes each incoming TextMessage or BinaryMessage frame.
// Returning a non-nil error closes the session.
// MessageHandler 处理每条入站文本或二进制帧；返回非 nil 错误将关闭会话。
type MessageHandler func(s *Session, msgType int, data []byte) error

// DisconnectHandler is invoked at most once when a session closes.
// DisconnectHandler 在会话关闭时最多触发一次。
type DisconnectHandler func(s *Session, err error)

// ErrorHandler observes non-fatal transport errors such as upgrade failures.
// ErrorHandler 用于接收升级失败等非致命传输层错误。
type ErrorHandler func(err error)

// SessionIDGenerator generates a unique ID for a newly upgraded session.
// SessionIDGenerator 为新升级的会话生成唯一 ID。
type SessionIDGenerator func(r *http.Request) string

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
	httpOpts           []galahttp.ServerOption
	endpoint           *url.URL
	path               string
	filters            []FilterFunc
	upgrader           websocket.Upgrader
	readLimit          int64
	sessionReadTimeout time.Duration
	writeWait          time.Duration
	pingInterval       time.Duration
	sendBufferSize     int
	maxSessions        int
	sessionIDGenerator SessionIDGenerator
	onConnect          ConnectHandler
	onMessage          MessageHandler
	onDisconnect       DisconnectHandler
	onError            ErrorHandler
}

// DefaultOptions returns a new ServerOptions with package defaults.
// DefaultOptions 返回包含包默认值的 ServerOptions。
func DefaultOptions() *ServerOptions {
	return &ServerOptions{
		path: defaultPath,
		upgrader: websocket.Upgrader{
			HandshakeTimeout: defaultHandshakeTimeout,
		},
		readLimit:          defaultReadLimit,
		writeWait:          defaultWriteWait,
		sendBufferSize:     defaultSendBufferSize,
		sessionIDGenerator: defaultSessionID,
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

// WithPath sets the HTTP route path used for WebSocket upgrades (default "/ws").
// Empty strings are ignored.
// WithPath 设置 WebSocket 升级路由路径（默认 "/ws"），空字符串会被忽略。
func WithPath(path string) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if path == "" {
			return
		}
		o.path = path
	})
}

// WithReadTimeout sets the HTTP handshake read timeout (default 5s).
// WithReadTimeout 设置 HTTP 握手阶段读超时（默认 5s）。
func WithReadTimeout(d time.Duration) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.httpOpts = append(o.httpOpts, galahttp.WithReadTimeout(d))
	})
}

// WithWriteTimeout sets the HTTP handshake write timeout (default 30s).
// WithWriteTimeout 设置 HTTP 握手阶段写超时（默认 30s）。
func WithWriteTimeout(d time.Duration) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.httpOpts = append(o.httpOpts, galahttp.WithWriteTimeout(d))
	})
}

// WithIdleTimeout sets the HTTP idle connection timeout (default 60s).
// WithIdleTimeout 设置 HTTP 空闲连接超时（默认 60s）。
func WithIdleTimeout(d time.Duration) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.httpOpts = append(o.httpOpts, galahttp.WithIdleTimeout(d))
	})
}

// WithMaxHeaderBytes sets the maximum size of HTTP handshake headers (default 1MB).
// WithMaxHeaderBytes 设置 HTTP 握手请求头上限（默认 1MB）。
func WithMaxHeaderBytes(n int) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.httpOpts = append(o.httpOpts, galahttp.WithMaxHeaderBytes(n))
	})
}

// WithMetadataHeaders configures the HTTP request headers automatically
// extracted into server.RequestMetadata and exposed on [Session.Context].
// Passing no arguments disables automatic extraction.
// WithMetadataHeaders 设置自动提取到 server.RequestMetadata 的请求头；不传参数即禁用自动提取。
func WithMetadataHeaders(headers ...string) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.httpOpts = append(o.httpOpts, galahttp.WithMetadataHeaders(headers...))
	})
}

// WithFilters appends outer HTTP filters executed from outermost to innermost
// before handling WebSocket upgrades. Nil filters are skipped.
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

// WithUpgrader replaces the WebSocket upgrader with a shallow copy of u; nil is ignored.
// WithUpgrader 使用 u 的浅拷贝替换 WebSocket 升级器（nil 忽略）。
func WithUpgrader(u *websocket.Upgrader) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if u == nil {
			return
		}
		cp := *u
		cp.Subprotocols = slices.Clone(u.Subprotocols)
		o.upgrader = cp
	})
}

// WithCheckOrigin sets the Origin verification callback on the WebSocket upgrader.
// WithCheckOrigin 设置 WebSocket 升级器的 Origin 校验回调。
func WithCheckOrigin(fn func(*http.Request) bool) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.upgrader.CheckOrigin = fn
	})
}

// WithSubprotocols sets the supported WebSocket subprotocols.
// WithSubprotocols 设置支持的 WebSocket 子协议列表。
func WithSubprotocols(protos ...string) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.upgrader.Subprotocols = slices.Clone(protos)
	})
}

// WithHandshakeTimeout sets the WebSocket handshake timeout (default 10s).
// WithHandshakeTimeout 设置 WebSocket 握手超时（默认 10s）。
func WithHandshakeTimeout(d time.Duration) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.upgrader.HandshakeTimeout = d
	})
}

// WithReadBufferSize sets the I/O read buffer size in bytes for upgraded connections.
// WithReadBufferSize 设置升级后连接的读缓冲区大小（字节）。
func WithReadBufferSize(n int) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.upgrader.ReadBufferSize = n
	})
}

// WithWriteBufferSize sets the I/O write buffer size in bytes for upgraded connections.
// WithWriteBufferSize 设置升级后连接的写缓冲区大小（字节）。
func WithWriteBufferSize(n int) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.upgrader.WriteBufferSize = n
	})
}

// WithEnableCompression enables or disables permessage-deflate compression.
// WithEnableCompression 开启或关闭 permessage-deflate 压缩。
func WithEnableCompression(enable bool) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.upgrader.EnableCompression = enable
	})
}

// WithReadLimit sets the maximum size in bytes for an incoming WebSocket message
// (default 1 MiB). Values <= 0 disable the limit.
// WithReadLimit 设置单条入站消息的最大字节数（默认 1 MiB）；<= 0 表示不限制。
func WithReadLimit(bytes int64) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.readLimit = bytes
	})
}

// WithSessionReadTimeout sets the idle read deadline for each session (default 0, disabled).
// The deadline is renewed on every received data frame, Ping, and Pong control frame.
// WithSessionReadTimeout 设置会话空闲读超时（默认 0 禁用）；每次收到数据帧、Ping 或 Pong 自动续期。
func WithSessionReadTimeout(d time.Duration) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.sessionReadTimeout = d
	})
}

// WithWriteWait sets the per-frame write deadline in the session write pump (default 10s).
// Values <= 0 disable the write deadline.
// WithWriteWait 设置会话写泵单次写帧/控制帧超时（默认 10s）；<= 0 表示不设超时。
func WithWriteWait(d time.Duration) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.writeWait = d
	})
}

// WithPingInterval enables periodic server-initiated Ping control frames when d > 0.
// WithPingInterval 在 d > 0 时开启服务端周期性发送 Ping 控制帧。
func WithPingInterval(d time.Duration) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.pingInterval = d
	})
}

// WithSendBufferSize sets the per-session outbound channel capacity (default 256).
// Values <= 0 are ignored.
// WithSendBufferSize 设置单会话发送队列容量（默认 256），<= 0 忽略。
func WithSendBufferSize(n int) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if n <= 0 {
			return
		}
		o.sendBufferSize = n
	})
}

// WithMaxSessions sets the maximum number of concurrent active sessions (default 0, unlimited).
// Upgrade requests arriving when the cap is reached receive 503 Service Unavailable.
// WithMaxSessions 设置最大活跃连接数（默认 0 不限制）；超限时新升级请求返回 503。
func WithMaxSessions(n int) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if n < 0 {
			n = 0
		}
		o.maxSessions = n
	})
}

// WithSessionIDGenerator sets a custom session ID generator; nil is ignored.
// WithSessionIDGenerator 设置自定义会话 ID 生成器（nil 忽略）。
func WithSessionIDGenerator(fn SessionIDGenerator) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		if fn == nil {
			return
		}
		o.sessionIDGenerator = fn
	})
}

// WithOnConnect sets the callback invoked when a session is established.
// WithOnConnect 设置会话建立回调。
func WithOnConnect(fn ConnectHandler) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.onConnect = fn
	})
}

// WithOnMessage sets the callback invoked for each incoming text or binary message.
// WithOnMessage 设置入站消息回调。
func WithOnMessage(fn MessageHandler) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.onMessage = fn
	})
}

// WithOnDisconnect sets the callback invoked at most once when a session closes.
// WithOnDisconnect 设置会话断开回调。
func WithOnDisconnect(fn DisconnectHandler) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.onDisconnect = fn
	})
}

// WithOnError sets the callback for non-fatal transport errors such as upgrade failures.
// WithOnError 设置非致命传输错误（如升级失败）回调。
func WithOnError(fn ErrorHandler) ServerOption {
	return ServerOptionFunc(func(o *ServerOptions) {
		o.onError = fn
	})
}

var fallbackSessionSeq atomic.Uint64

func defaultSessionID(_ *http.Request) string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return "ws-" + strconv.FormatUint(fallbackSessionSeq.Add(1), 10)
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
