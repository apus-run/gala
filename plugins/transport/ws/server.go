// Package ws provides a WebSocket transport server implementing the Gala
// server.Server, server.Endpointer, server.Readier, io.Closer, and http.Handler
// contracts | ws 包提供实现 Gala server.Server、Endpointer、Readier、io.Closer 与
// http.Handler 契约的 WebSocket 传输服务.
//
// # Notes | 说明
//
// Server delegates HTTP listening, readiness signaling, TLS, endpoint host
// extraction, and zero-alloc request metadata extraction to gala/server/http.Server,
// rewriting derived endpoint schemes to ws/wss. Upgraded connections are managed
// as protocol-neutral Sessions with single-writer read/write pumps, optional
// ping/read-timeout/read-limit guards, and race-free graceful shutdown that
// rejects late upgrades (503) and drains active session goroutines within Stop's
// context budget.
// Server 将 HTTP 监听、就绪信号、TLS、端点地址推导与零分配请求头元数据提取委托给
// gala/server/http.Server，并将推导出的端点协议头规范为 ws/wss。升级后的连接以协议中立的
// Session 托管，内置单写者读写泵、可选心跳/读超时/帧大小限制与无竞态优雅停机。
//
// # Example | 示例
//
//	srv := galaws.NewServer(
//		galaws.WithAddress("127.0.0.1:8080"),
//		galaws.WithPath("/ws"),
//		galaws.WithOnMessage(func(s *galaws.Session, msgType int, data []byte) error {
//			return s.Send(s.Context(), msgType, data)
//		}),
//	)
package ws

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/apus-run/gala/server"
	httpServer "github.com/apus-run/gala/server/http"
)

var (
	_ server.Server     = (*Server)(nil)
	_ server.Endpointer = (*Server)(nil)
	_ server.Readier    = (*Server)(nil)
	_ io.Closer         = (*Server)(nil)
	_ http.Handler      = (*Server)(nil)
)

// Server is a Gala WebSocket transport server.
// Server 是 Gala WebSocket 传输服务器。
type Server struct {
	opts     *ServerOptions
	httpSrv  *httpServer.Server
	endpoint *url.URL

	stopping atomic.Bool

	mu        sync.RWMutex
	sessions  map[string]*Session
	wg        sync.WaitGroup
	drainOnce sync.Once
	drained   chan struct{}
}

// NewServer constructs a WebSocket transport server from the supplied options.
// NewServer 根据传入选项构造 WebSocket 传输服务器。
func NewServer(opts ...ServerOption) *Server {
	o := NewOptions(opts...)

	srv := &Server{
		opts:     o,
		endpoint: cloneURL(o.endpoint),
		sessions: make(map[string]*Session),
		drained:  make(chan struct{}),
	}

	mux := http.NewServeMux()
	mux.HandleFunc(o.path, srv.handleUpgrade)

	var handler http.Handler = mux
	for i := len(o.filters) - 1; i >= 0; i-- {
		if wrapped := o.filters[i](handler); wrapped != nil {
			handler = wrapped
		}
	}

	httpOpts := make([]httpServer.ServerOption, 0, len(o.httpOpts)+1)
	httpOpts = append(httpOpts, o.httpOpts...)
	httpOpts = append(httpOpts, httpServer.WithHandler(handler))

	srv.httpSrv = httpServer.NewServer(httpOpts...)
	return srv
}

// Start listens and serves WebSocket connections until Stop is called or serving fails.
// Start 监听并启动 WebSocket 服务，直到调用 Stop 或发生错误。
func (s *Server) Start(ctx context.Context) error {
	return s.httpSrv.Start(ctx)
}

// Stop stops accepting new connections, shuts down the HTTP server, closes all
// active WebSocket sessions with CloseGoingAway, and waits for session pumps
// to exit within ctx.
// Stop 拒绝新升级请求、关闭底层 HTTP 服务、向所有活跃会话发送 CloseGoingAway 并关闭连接，
// 随后在 ctx 预算内等待所有会话读写泵退出。
func (s *Server) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.stopping.Store(true)

	httpDone := make(chan error, 1)
	go func() { httpDone <- s.httpSrv.Stop(ctx) }()
	s.closeAllSessions(ctx, websocket.CloseGoingAway, "server shutting down")
	httpErr := <-httpDone

	s.drainOnce.Do(func() {
		go func() {
			s.wg.Wait()
			close(s.drained)
		}()
	})

	select {
	case <-s.drained:
		return errors.Join(httpErr, ctx.Err())
	case <-ctx.Done():
		return errors.Join(httpErr, ctx.Err())
	}
}

// Close releases the underlying HTTP server, any pre-bound listener, and all
// active WebSocket sessions without waiting for session goroutines.
// Close 立即释放底层 HTTP 服务、预绑定监听器与所有活跃会话。
func (s *Server) Close() error {
	s.stopping.Store(true)
	err := s.httpSrv.Close()
	s.closeAllSessions(context.Background(), websocket.CloseGoingAway, "server closed")
	return err
}

// Health reports whether the server is actively serving connections.
// Health 报告服务器是否处于运行服务状态。
func (s *Server) Health() bool {
	return s.httpSrv.Health()
}

// Ready returns a channel closed once Start has prepared the listener and begun serving.
// Ready 返回在 Start 准备好监听器并开始服务时关闭的通道。
func (s *Server) Ready() <-chan struct{} {
	return s.httpSrv.Ready()
}

// Endpoint returns the explicit endpoint copy if configured via WithEndpoint,
// or delegates to the underlying HTTP server with its scheme rewritten to ws/wss.
// Endpoint 若配置了 WithEndpoint 则返回其拷贝副本，否则委托底层 HTTP 服务器推导并将协议头规范为 ws/wss。
func (s *Server) Endpoint() (*url.URL, error) {
	if s.endpoint != nil {
		return cloneURL(s.endpoint), nil
	}
	ep, err := s.httpSrv.Endpoint()
	if err != nil {
		return nil, err
	}
	cp := cloneURL(ep)
	switch cp.Scheme {
	case "https":
		cp.Scheme = "wss"
	case "http":
		cp.Scheme = "ws"
	}
	return cp, nil
}

// ServeHTTP executes the full HTTP pipeline (metadata extraction, outer filters,
// and WebSocket upgrade handling).
// ServeHTTP 执行完整的请求处理链路（请求头元数据提取、外层 Filter 与 WebSocket 升级）。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.httpSrv.ServeHTTP(w, r)
}

// HTTPServer returns the underlying *http.Server for advanced hooks such as
// RegisterOnShutdown.
// HTTPServer 返回底层 *http.Server，便于注册 RegisterOnShutdown 等高级钩子。
func (s *Server) HTTPServer() *http.Server {
	return s.httpSrv.Server
}

// Session looks up an active session by ID.
// Session 按 ID 查找活跃会话。
func (s *Server) Session(id string) (*Session, bool) {
	s.mu.RLock()
	sess, ok := s.sessions[id]
	if ok && sess.connecting {
		sess, ok = nil, false
	}
	s.mu.RUnlock()
	return sess, ok
}

// SessionCount returns the number of currently active sessions.
// SessionCount 返回当前活跃会话数量。
func (s *Server) SessionCount() int {
	s.mu.RLock()
	n := len(s.sessions)
	s.mu.RUnlock()
	return n
}

// RangeSessions iterates over a snapshot of currently active sessions.
// Iteration stops early when fn returns false.
// RangeSessions 遍历当前活跃会话的快照，fn 返回 false 时提前结束。
func (s *Server) RangeSessions(fn func(*Session) bool) {
	if fn == nil {
		return
	}
	for _, sess := range s.snapshotSessions(false) {
		if !fn(sess) {
			return
		}
	}
}

// Send sends a frame to the session identified by id, blocking until enqueued,
// ctx is canceled, or the session closes.
// Send 向指定 ID 的会话发送消息帧，阻塞直至入队、ctx 取消或会话关闭。
func (s *Server) Send(ctx context.Context, id string, msgType int, data []byte) error {
	sess, ok := s.Session(id)
	if !ok {
		return ErrSessionNotFound
	}
	return sess.Send(ctx, msgType, data)
}

// TrySend attempts a non-blocking send to the session identified by id.
// TrySend 尝试非阻塞地向指定 ID 的会话发送消息帧。
func (s *Server) TrySend(id string, msgType int, data []byte) error {
	sess, ok := s.Session(id)
	if !ok {
		return ErrSessionNotFound
	}
	return sess.TrySend(msgType, data)
}

// Broadcast performs a non-blocking fan-out of a frame to all active sessions
// and returns the number of sessions that successfully enqueued the frame.
// Slow consumers with full buffers are skipped without blocking the caller.
// Broadcast 以非阻塞方式向所有活跃会话广播消息帧，返回成功入队的会话数，慢消费者不会阻塞广播。
func (s *Server) Broadcast(msgType int, data []byte) int {
	sessions := s.snapshotSessions(false)
	if len(sessions) == 0 {
		return 0
	}
	// Clone once and share read-only payload across all session write pumps.
	shared := bytes.Clone(data)
	sent := 0
	for _, sess := range sessions {
		if err := sess.trySendShared(msgType, shared); err == nil {
			sent++
		}
	}
	return sent
}

func (s *Server) handleUpgrade(w http.ResponseWriter, r *http.Request) {
	if s.stopping.Load() {
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	if s.opts.maxSessions > 0 && s.SessionCount() >= s.opts.maxSessions {
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}

	conn, err := s.opts.upgrader.Upgrade(w, r, nil)
	if err != nil {
		if s.opts.onError != nil {
			s.opts.onError(err)
		}
		return
	}

	var id string
	if err := callHook("session ID generator", func() error {
		id = s.opts.sessionIDGenerator(r)
		return nil
	}); err != nil {
		_ = conn.Close()
		return
	}
	if id == "" {
		id = defaultSessionID(r)
	}
	sess := newSession(id, r, conn, s.opts, s.removeSession)

	replaced, ok := s.addSession(sess)
	if !ok {
		_ = sess.closeWithCode(websocket.CloseGoingAway, "server unavailable", nil)
		return
	}
	defer s.wg.Done()
	// OnConnect may send more frames than fit in the outbound queue.
	sess.writer.Go(sess.writePump)
	readerStarted := false
	connected := false
	defer func() {
		if !readerStarted {
			_ = sess.closeWithCode(websocket.CloseGoingAway, "session ended before startup", nil)
			sess.writer.Wait()
			if connected {
				sess.notifyDisconnect()
			}
		}
	}()
	if replaced != nil {
		_ = replaced.closeWithCode(websocket.CloseGoingAway, "session replaced", nil)
	}

	if s.opts.onConnect != nil {
		if err := callHook("OnConnect", func() error { return s.opts.onConnect(sess) }); err != nil {
			_ = sess.closeWithCode(websocket.CloseNormalClosure, "", err)
			return
		}
	}
	connected = true

	// Serialize pump registration with the shutdown snapshot. An upgrade can
	// outlive the HTTP server's shutdown once its connection is hijacked.
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stopping.Load() && sess.Context().Err() == nil {
		sess.connecting = false
		s.wg.Go(func() {
			sess.readPump()
			sess.writer.Wait()
			sess.notifyDisconnect()
		})
		readerStarted = true
	}
}

func (s *Server) addSession(sess *Session) (replaced *Session, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping.Load() {
		return nil, false
	}
	old, exists := s.sessions[sess.id]
	if !exists && s.opts.maxSessions > 0 && len(s.sessions) >= s.opts.maxSessions {
		return nil, false
	}
	sess.connecting = s.opts.onConnect != nil
	s.sessions[sess.id] = sess
	s.wg.Add(1) // Track OnConnect before the connection can appear in a shutdown snapshot.
	return old, true
}

func (s *Server) removeSession(sess *Session) {
	s.mu.Lock()
	if s.sessions[sess.id] == sess {
		delete(s.sessions, sess.id)
	}
	s.mu.Unlock()
}

func (s *Server) snapshotSessions(includeConnecting bool) []*Session {
	s.mu.RLock()
	list := make([]*Session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		if includeConnecting || !sess.connecting {
			list = append(list, sess)
		}
	}
	s.mu.RUnlock()
	return list
}

func (s *Server) closeAllSessions(ctx context.Context, code int, reason string) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	for _, sess := range s.snapshotSessions(true) {
		_ = sess.closeWithContext(ctx, code, reason, nil)
	}
}
