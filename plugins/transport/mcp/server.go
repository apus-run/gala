// Package mcp adapts a mark3labs/mcp-go server to the gala server.Server,
// Endpointer and http.Handler interfaces | mcp 包将 mark3labs/mcp-go 服务适配为
// gala 的 server.Server、Endpointer 与 http.Handler 接口.
//
// # Notes | 说明
//
// Server embeds *mcpserver.MCPServer, so MCP tools are registered directly on
// it. Both SSE (default) and Streamable HTTP transports are supported via
// [Type]; stdio mode of mcp-go is not exposed. Start listens on the configured
// address (default "127.0.0.1:8000") and Stop shuts the active HTTP transport down,
// closing the listener too when Start never became healthy. Endpoint returns
// the advertised URL, mapping wildcard hosts to 127.0.0.1; an explicit Endpoint
// option wins over the derived one. Middleware wraps both HTTP entry points.
// Server 内嵌 *mcpserver.MCPServer，MCP 工具直接注册其上。通过 [Type] 支持 SSE
// （默认）与 Streamable HTTP 两种传输模式，未暴露 mcp-go 的 stdio 模式。Start 在
// 配置地址（默认 "127.0.0.1:8000"）上监听，Stop 关闭当前 HTTP 传输服务；Start 从未健康过时
// 还会关闭监听器。Endpoint 返回对外地址，通配 host 映射为 127.0.0.1；显式的
// Endpoint 选项优先于推导值。中间件同样应用于独立监听和挂载入口。
//
// # Example | 示例
//
//	srv := mcp.NewServer("calc", "1.0.0", mcp.Address(":8000"), mcp.Type(mcp.ServerTypeHTTP))
//	// register tools on srv.MCPServer, then:
//	go srv.Start(ctx)
//	ep, err := srv.Endpoint()
package mcp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	galaserver "github.com/apus-run/gala/server"

	mcpserver "github.com/mark3labs/mcp-go/server"
)

var (
	_ galaserver.Server     = (*Server)(nil)
	_ galaserver.Endpointer = (*Server)(nil)
	_ galaserver.Readier    = (*Server)(nil)
	_ io.Closer             = (*Server)(nil)
	_ http.Handler          = (*Server)(nil)
)

// ServerType selects the MCP HTTP transport mode | ServerType 选择 MCP 的 HTTP 传输模式.
type ServerType string

const (
	// ServerTypeSSE uses the SSE transport (default) | ServerTypeSSE 使用 SSE 传输（默认）.
	ServerTypeSSE ServerType = "sse"
	// ServerTypeHTTP uses the Streamable HTTP transport | ServerTypeHTTP 使用 Streamable HTTP 传输.
	ServerTypeHTTP ServerType = "http"
)

type httpTransport interface {
	http.Handler
	Shutdown(ctx context.Context) error
}

// MiddlewareFunc is a function that takes an http.Handler and returns an http.Handler.
// MiddlewareFunc 接收一个 http.Handler 并返回一个 http.Handler.
type MiddlewareFunc func(http.Handler) http.Handler

// ServerOption is an HTTP server option | ServerOption 是 HTTP 服务选项.
type ServerOption interface {
	apply(*Server)
}

// ServerOptionFunc adapts a plain function to ServerOption | ServerOptionFunc
// 把普通函数适配为 ServerOption.
type ServerOptionFunc func(*Server)

func (f ServerOptionFunc) apply(o *Server) {
	f(o)
}

const (
	defaultReadHeaderTimeout  = 5 * time.Second
	defaultRequestReadTimeout = 15 * time.Second
	defaultMaxRequestBytes    = 1 << 20 // 1 MiB
	defaultIdleTimeout        = 60 * time.Second
	defaultMaxHeaderBytes     = 1 << 20 // 1 MiB
)

// Address sets the server address | Address 设置服务监听地址.
func Address(addr string) ServerOption {
	return WithAddress(addr)
}

// WithAddress sets the server address | WithAddress 设置服务监听地址.
func WithAddress(addr string) ServerOption {
	return ServerOptionFunc(func(s *Server) {
		s.address = addr
	})
}

// Endpoint sets the advertised endpoint URL, overriding the derived one
// | Endpoint 设置对外注册的 endpoint 地址，优先于推导值.
func Endpoint(endpoint *url.URL) ServerOption {
	return WithEndpoint(endpoint)
}

// WithEndpoint sets the advertised endpoint URL, overriding the derived one
// | WithEndpoint 设置对外注册的 endpoint 地址，优先于推导值.
func WithEndpoint(endpoint *url.URL) ServerOption {
	return ServerOptionFunc(func(s *Server) {
		s.endpoint = cloneURL(endpoint)
		s.explicitEndpoint = endpoint != nil
	})
}

// Middleware appends an HTTP middleware executed from outermost to innermost
// | Middleware 追加 HTTP 中间件，按传入顺序从外到内执行.
func Middleware(m MiddlewareFunc) ServerOption {
	return WithMiddleware(m)
}

// WithMiddleware appends an HTTP middleware executed from outermost to innermost
// | WithMiddleware 追加 HTTP 中间件，按传入顺序从外到内执行.
func WithMiddleware(m MiddlewareFunc) ServerOption {
	return ServerOptionFunc(func(s *Server) {
		if m != nil {
			s.middlewares = append(s.middlewares, m)
		}
	})
}

// Type selects the MCP HTTP transport mode (default ServerTypeSSE).
// Type 选择 MCP 的 HTTP 传输模式（默认 ServerTypeSSE）.
func Type(t ServerType) ServerOption {
	return WithType(t)
}

// WithType selects the MCP HTTP transport mode (default ServerTypeSSE).
// WithType 选择 MCP 的 HTTP 传输模式（默认 ServerTypeSSE）.
func WithType(t ServerType) ServerOption {
	return ServerOptionFunc(func(s *Server) {
		switch t {
		case ServerTypeSSE, ServerTypeHTTP:
			s.serverType = t
		}
	})
}

// SrvOptions adds options for the embedded mcp-go MCPServer | SrvOptions
// 追加内嵌 mcp-go MCPServer 的选项.
func SrvOptions(opts ...mcpserver.ServerOption) ServerOption {
	return WithSrvOptions(opts...)
}

// WithSrvOptions adds options for the embedded mcp-go MCPServer | WithSrvOptions
// 追加内嵌 mcp-go MCPServer 的选项.
func WithSrvOptions(opts ...mcpserver.ServerOption) ServerOption {
	return ServerOptionFunc(func(s *Server) {
		s.srvOpts = append(s.srvOpts, opts...)
	})
}

// SSEOptions adds options for the SSE transport (effective when Type is
// ServerTypeSSE) | SSEOptions 追加 SSE 传输的选项（仅 ServerTypeSSE 生效）.
func SSEOptions(opts ...mcpserver.SSEOption) ServerOption {
	return WithSSEOptions(opts...)
}

// WithSSEOptions adds options for the SSE transport (effective when Type is
// ServerTypeSSE) | WithSSEOptions 追加 SSE 传输的选项（仅 ServerTypeSSE 生效）.
func WithSSEOptions(opts ...mcpserver.SSEOption) ServerOption {
	return ServerOptionFunc(func(s *Server) {
		s.sseOpts = append(s.sseOpts, opts...)
	})
}

// HTTPOptions adds options for the Streamable HTTP transport (effective when
// Type is ServerTypeHTTP) | HTTPOptions 追加 Streamable HTTP 传输的选项
// （仅 ServerTypeHTTP 生效）.
func HTTPOptions(opts ...mcpserver.StreamableHTTPOption) ServerOption {
	return WithHTTPOptions(opts...)
}

// WithHTTPOptions adds options for the Streamable HTTP transport (effective when
// Type is ServerTypeHTTP) | WithHTTPOptions 追加 Streamable HTTP 传输的选项
// （仅 ServerTypeHTTP 生效）.
func WithHTTPOptions(opts ...mcpserver.StreamableHTTPOption) ServerOption {
	return ServerOptionFunc(func(s *Server) {
		s.httpOpts = append(s.httpOpts, opts...)
	})
}

// WithReadHeaderTimeout sets the HTTP server ReadHeaderTimeout (default 5s).
// WithReadHeaderTimeout 设置 HTTP 服务请求头读取超时（默认 5s）。
func WithReadHeaderTimeout(d time.Duration) ServerOption {
	return ServerOptionFunc(func(s *Server) {
		if d >= 0 {
			s.readHeaderTimeout = d
		}
	})
}

// WithAllowedOrigins allows the listed browser origins, including scheme and
// port if present. Requests without an Origin header remain allowed. Configure
// the transport's CORS options when serving cross-origin browser clients.
func WithAllowedOrigins(origins ...string) ServerOption {
	return ServerOptionFunc(func(s *Server) { s.allowedOrigins = slices.Clone(origins) })
}

// WithMaxRequestBytes sets the maximum POST body size. Non-positive values
// leave the default limit in place.
func WithMaxRequestBytes(n int64) ServerOption {
	return ServerOptionFunc(func(s *Server) {
		if n > 0 {
			s.maxRequestBytes = n
		}
	})
}

// WithRequestReadTimeout sets the time allowed to read a request.
// Non-positive values leave the default timeout in place.
func WithRequestReadTimeout(d time.Duration) ServerOption {
	return ServerOptionFunc(func(s *Server) {
		if d > 0 {
			s.requestReadTimeout = d
		}
	})
}

// WithIdleTimeout sets the HTTP server IdleTimeout (default 60s).
// WithIdleTimeout 设置 HTTP 服务空闲连接超时（默认 60s）。
func WithIdleTimeout(d time.Duration) ServerOption {
	return ServerOptionFunc(func(s *Server) {
		if d >= 0 {
			s.idleTimeout = d
		}
	})
}

// WithMaxHeaderBytes sets the maximum size of request headers (default 1 MiB).
// WithMaxHeaderBytes 设置最大请求头大小（默认 1 MiB）。
func WithMaxHeaderBytes(n int) ServerOption {
	return ServerOptionFunc(func(s *Server) {
		if n >= 0 {
			s.maxHeaderBytes = n
		}
	})
}

// Server is a MCP server | Server 是一个 MCP 服务.
type Server struct {
	*mcpserver.MCPServer
	handler            http.Handler
	requestReadTimeout time.Duration
	maxRequestBytes    int64
	allowedOrigins     []string
	requestCtx         context.Context
	requestCancel      context.CancelFunc
	inFlight           int // guarded by mu
	requestsDrained    chan struct{}

	mu                sync.Mutex
	srv               *http.Server
	transport         httpTransport
	lis               net.Listener
	cancelBase        context.CancelFunc
	streamCtx         context.Context
	streamCancel      context.CancelFunc
	started           bool
	stopped           bool
	stopping          atomic.Bool
	healthy           atomic.Bool
	ready             chan struct{}
	readyOnce         sync.Once
	middlewares       []MiddlewareFunc
	authorizers       []ToolAuthorizer
	taskInputs        sync.Map // tool name -> *inputFields (SDK GetTool omits native tasks)
	address           string
	endpoint          *url.URL
	explicitEndpoint  bool
	serverType        ServerType
	readHeaderTimeout time.Duration
	idleTimeout       time.Duration
	maxHeaderBytes    int
	srvOpts           []mcpserver.ServerOption
	sseOpts           []mcpserver.SSEOption
	httpOpts          []mcpserver.StreamableHTTPOption
	httpConfig        streamableHTTPConfig
	httpConfigErr     error
}

// NewServer creates a new MCP server bound to loopback by default.
// NewServer 创建 MCP 服务，默认监听回环地址。
func NewServer(name, version string, opts ...ServerOption) *Server {
	streamCtx, streamCancel := context.WithCancel(context.Background())
	requestCtx, requestCancel := context.WithCancel(context.Background())
	srv := &Server{
		address:            "127.0.0.1:8000",
		serverType:         ServerTypeSSE,
		readHeaderTimeout:  defaultReadHeaderTimeout,
		requestReadTimeout: defaultRequestReadTimeout,
		maxRequestBytes:    defaultMaxRequestBytes,
		idleTimeout:        defaultIdleTimeout,
		maxHeaderBytes:     defaultMaxHeaderBytes,
		streamCtx:          streamCtx,
		streamCancel:       streamCancel,
		requestCtx:         requestCtx,
		requestCancel:      requestCancel,
		requestsDrained:    make(chan struct{}),
		ready:              make(chan struct{}),
	}
	for _, o := range opts {
		if o != nil {
			o.apply(srv)
		}
	}
	srvOpts := srv.srvOpts
	if len(srv.authorizers) != 0 {
		srvOpts = append([]mcpserver.ServerOption{
			mcpserver.WithToolHandlerMiddleware(srv.authorizeTool),
		}, srvOpts...)
		srvOpts = append(srvOpts, srv.installTaskAdmission, mcpserver.WithToolHandlerMiddleware(checkAuthorizedCall))
	}
	if srv.serverType == ServerTypeSSE {
		// The legacy SDK acknowledges POST before running the MCP handler.
		srvOpts = append([]mcpserver.ServerOption{
			mcpserver.WithToolHandlerMiddleware(func(next mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
				return trackLegacyRequest(srv, next)
			}),
			mcpserver.WithResourceHandlerMiddleware(func(next mcpserver.ResourceHandlerFunc) mcpserver.ResourceHandlerFunc {
				return trackLegacyRequest(srv, next)
			}),
			mcpserver.WithPromptHandlerMiddleware(func(next mcpserver.PromptHandlerFunc) mcpserver.PromptHandlerFunc {
				return trackLegacyRequest(srv, next)
			}),
		}, srvOpts...)
	}
	srv.MCPServer = mcpserver.NewMCPServer(name, version, srvOpts...)

	var handler http.Handler = http.HandlerFunc(srv.serveTransport)
	for _, wrap := range slices.Backward(srv.middlewares) {
		if wrapped := wrap(handler); wrapped != nil {
			handler = wrapped
		}
	}
	srv.handler = handler
	srv.srv = &http.Server{
		Addr:              srv.address,
		Handler:           srv,
		ReadTimeout:       srv.requestReadTimeout,
		ReadHeaderTimeout: srv.readHeaderTimeout,
		IdleTimeout:       srv.idleTimeout,
		MaxHeaderBytes:    srv.maxHeaderBytes,
	}

	switch srv.serverType {
	case ServerTypeHTTP:
		httpOpts := append(slices.Clone(srv.httpOpts), mcpserver.WithStreamableHTTPServer(srv.srv))
		transport := mcpserver.NewStreamableHTTPServer(srv.MCPServer, httpOpts...)
		srv.transport = transport
		srv.httpConfig, srv.httpConfigErr = readStreamableHTTPConfig(transport)
	default:
		sseOpts := append(slices.Clone(srv.sseOpts), mcpserver.WithHTTPServer(srv.srv))
		srv.transport = mcpserver.NewSSEServer(srv.MCPServer, sseOpts...)
	}
	return srv
}

// ServeHTTP implements the http.Handler interface | ServeHTTP 实现 http.Handler
// 接口.
func (s *Server) ServeHTTP(res http.ResponseWriter, req *http.Request) {
	if s.httpConfigErr != nil || !s.beginRequest() {
		http.Error(res, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	defer s.finishRequest()
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	stop := context.AfterFunc(s.requestCtx, cancel)
	defer stop()
	req = req.WithContext(ctx)
	if origins := req.Header.Values("Origin"); len(origins) != 0 {
		if len(origins) != 1 || origins[0] == "" || origins[0] == "null" || !slices.Contains(s.allowedOrigins, origins[0]) {
			http.Error(res, http.StatusText(http.StatusForbidden), http.StatusForbidden)
			return
		}
	}
	if req.Method == http.MethodPost && req.Body != nil && req.Body != http.NoBody {
		if req.ContentLength > s.maxRequestBytes {
			http.Error(res, http.StatusText(http.StatusRequestEntityTooLarge), http.StatusRequestEntityTooLarge)
			return
		}
		req.Body = http.MaxBytesReader(res, req.Body, s.maxRequestBytes)
		rc := http.NewResponseController(res)
		if err := rc.SetReadDeadline(time.Now().Add(s.requestReadTimeout)); err == nil {
			defer rc.SetReadDeadline(time.Time{})
		}
	}
	s.handler.ServeHTTP(res, req)
}

func (s *Server) beginRequest() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping.Load() {
		return false
	}
	s.inFlight++
	return true
}

func (s *Server) finishRequest() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inFlight--
	if s.stopped && s.inFlight == 0 {
		close(s.requestsDrained)
	}
}

func trackLegacyRequest[Request, Result any](s *Server, next func(context.Context, Request) (Result, error)) func(context.Context, Request) (Result, error) {
	return func(ctx context.Context, req Request) (Result, error) {
		if !s.beginRequest() {
			var zero Result
			return zero, http.ErrServerClosed
		}
		defer s.finishRequest()
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(s.requestCtx, cancel)
		defer stop()
		return next(ctx, req)
	}
}

func (s *Server) serveTransport(res http.ResponseWriter, req *http.Request) {
	if s.stopping.Load() || s.httpConfigErr != nil {
		http.Error(res, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	if s.serverType == ServerTypeHTTP && !s.httpConfig.matches(req.URL.Path) {
		http.NotFound(res, req)
		return
	}
	if req.Method == http.MethodGet {
		ctx, cancel := context.WithCancel(req.Context())
		defer cancel()
		stop := context.AfterFunc(s.streamCtx, cancel)
		defer stop()
		req = req.WithContext(ctx)
	}
	if req.Method == http.MethodPost && req.Body != nil && req.Body != http.NoBody {
		var code int
		req, code = readRequestBody(req)
		if code != 0 {
			http.Error(res, http.StatusText(code), code)
			return
		}
	}
	s.transport.ServeHTTP(res, req)
}

func readRequestBody(r *http.Request) (*http.Request, int) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var sizeErr *http.MaxBytesError
		var netErr net.Error
		switch {
		case errors.As(err, &sizeErr):
			return nil, http.StatusRequestEntityTooLarge
		case errors.As(err, &netErr) && netErr.Timeout():
			return nil, http.StatusRequestTimeout
		default:
			return nil, http.StatusBadRequest
		}
	}
	request := r.WithContext(r.Context())
	request.Body = io.NopCloser(bytes.NewReader(body))
	return request, 0
}

// Endpoint return a real address to registry endpoint.
// examples:
// - http://127.0.0.1:8000
//
// Endpoint 返回用于注册的真实地址，例如 http://127.0.0.1:8000.
func (s *Server) Endpoint() (*url.URL, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.httpConfigErr != nil {
		return nil, s.httpConfigErr
	}
	if s.endpoint == nil {
		if s.stopped {
			return nil, http.ErrServerClosed
		}
		if err := s.bindLocked(); err != nil {
			return nil, err
		}
	}
	return cloneURL(s.endpoint), nil
}

// Start start the MCP server | Start 启动 MCP 服务.
func (s *Server) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.stopped || s.started {
		s.mu.Unlock()
		return nil
	}
	if s.httpConfigErr != nil {
		s.mu.Unlock()
		return s.httpConfigErr
	}
	if err := s.bindLocked(); err != nil {
		s.mu.Unlock()
		return err
	}
	s.started = true

	// Detach request base from lifecycle cancellation while preserving any
	// caller deadline so in-flight requests finish draining during Stop;
	// Stop cancels it once Shutdown completes.
	// 将请求基础上下文与生命周期取消解耦并保留调用方截止时间，使在途请求在
	// Stop 排空期间保持存活，待 Shutdown 结束后由 Stop 统一取消。
	detached := context.WithoutCancel(ctx)
	var (
		reqBase    context.Context
		cancelBase context.CancelFunc
	)
	if deadline, ok := ctx.Deadline(); ok {
		reqBase, cancelBase = context.WithDeadline(detached, deadline)
	} else {
		reqBase, cancelBase = context.WithCancel(detached)
	}
	s.srv.BaseContext = func(net.Listener) context.Context {
		s.healthy.Store(true)
		s.readyOnce.Do(func() { close(s.ready) })
		return reqBase
	}
	s.cancelBase = cancelBase
	lis := s.lis
	s.mu.Unlock()

	var err error
	if s.httpConfig.certFile != "" {
		err = s.srv.ServeTLS(lis, s.httpConfig.certFile, s.httpConfig.keyFile)
	} else {
		err = s.srv.Serve(lis)
	}
	s.healthy.Store(false)
	_ = lis.Close()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	cancelBase()
	s.mu.Lock()
	if !s.stopped {
		s.lis, s.cancelBase, s.started = nil, nil, false
		if !s.explicitEndpoint {
			s.endpoint = nil
		}
	}
	s.mu.Unlock()
	return err
}

// Stop stop the MCP server | Stop 停止 MCP 服务.
func (s *Server) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	lis, cancelBase := s.beginShutdown()
	defer s.requestCancel()
	err := s.transport.Shutdown(ctx)
	if cancelBase != nil {
		cancelBase()
	}
	if err != nil {
		_ = s.srv.Close()
	}
	if err == nil {
		select {
		case <-s.requestsDrained:
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	return errors.Join(err, closeListener(lis))
}

// Close releases the MCP server and any pre-bound listener that never entered Serve.
// Close 释放 MCP 服务以及尚未进入 Serve 的预绑定监听器.
func (s *Server) Close() error {
	lis, cancelBase := s.beginShutdown()
	s.requestCancel()
	if cancelBase != nil {
		cancelBase()
	}
	err := s.srv.Close()
	// The transport owns state such as the Streamable HTTP session sweeper.
	transportErr := s.transport.Shutdown(context.Background())
	return errors.Join(err, transportErr, closeListener(lis))
}

func (s *Server) beginShutdown() (net.Listener, context.CancelFunc) {
	s.stopping.Store(true)
	s.streamCancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stopped {
		s.stopped = true
		if s.inFlight == 0 {
			close(s.requestsDrained)
		}
	}
	cancelBase := s.cancelBase
	s.cancelBase = nil
	lis := s.lis
	s.lis = nil
	return lis, cancelBase
}

func closeListener(lis net.Listener) error {
	if lis != nil {
		if err := lis.Close(); !errors.Is(err, net.ErrClosed) {
			return err
		}
	}
	return nil
}

// Ready returns a channel closed once Start has prepared the listener and begun
// serving | Ready 返回在 Start 准备好监听器并开始服务时关闭的通道.
func (s *Server) Ready() <-chan struct{} {
	return s.ready
}

// Health check server is healthy | Health 检查服务是否健康.
func (s *Server) Health() bool {
	return s.healthy.Load()
}

func (s *Server) bindLocked() error {
	if s.lis == nil {
		lis, err := net.Listen("tcp", s.address)
		if err != nil {
			return err
		}
		s.lis = lis
	}
	if s.endpoint == nil {
		scheme := "http"
		if s.httpConfig.certFile != "" {
			scheme = "https"
		}
		s.endpoint = &url.URL{Scheme: scheme, Host: endpointHost(s.address, s.lis.Addr().(*net.TCPAddr))}
	}
	return nil
}

func endpointHost(address string, bound *net.TCPAddr) string {
	host, _, _ := net.SplitHostPort(address) // The same address has already passed net.Listen.
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, strconv.Itoa(bound.Port))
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
