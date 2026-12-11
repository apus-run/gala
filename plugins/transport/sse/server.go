// Package sse adapts Gala's stdlib-only components/sse into a Gala transport
// server with multi-stream fan-out, non-blocking backpressure, bounded
// Last-Event-ID replay, and graceful stream shutdown | sse 包将 components/sse
// 适配为 Gala 传输服务器，提供多流扇出、非阻塞背压、有界 Last-Event-ID 重放与优雅停流。
//
// # Notes | 说明
//
// Server delegates listening, readiness signaling, timeouts, TLS, endpoint
// derivation, and request metadata extraction to gala/server/http.Server, and
// uses components/sse.Writer for spec-compliant event-stream framing. Stop and
// Close immediately reject new subscriptions with 503 Service Unavailable and
// close all active streams so Shutdown finishes without waiting on idle clients.
// Server 将监听、就绪信号、超时、TLS、Endpoint 推导与请求头元数据提取委托给
// gala/server/http.Server，并使用 components/sse.Writer 输出符合规范的事件流。
// Stop 与 Close 会立即对新订阅返回 503 并关闭全部活跃流，确保优雅停机不被长连接阻塞。
//
// # Example | 示例
//
//	srv := galasse.NewServer(
//		galasse.WithAddress("127.0.0.1:8080"),
//		galasse.WithPath("/events"),
//		galasse.WithAutoStream(true),
//	)
//	_ = srv.PublishJSON("news", "update", map[string]string{"msg": "hello"})
package sse

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apus-run/gala/components/sse"
	"github.com/apus-run/gala/server"
	httpServer "github.com/apus-run/gala/server/http"
)

var (
	// ErrStreamNotFound is returned by Publish when the target stream does not exist.
	// ErrStreamNotFound 表示 Publish 目标流不存在。
	ErrStreamNotFound = errors.New("sse: stream not found")

	// ErrServerClosed is returned by Publish after the server has started stopping.
	// ErrServerClosed 表示服务器已进入停止状态，无法继续发布事件。
	ErrServerClosed = errors.New("sse: server closed")

	// ErrReplayUnavailable indicates that a client's cursor requires a resync.
	ErrReplayUnavailable = errors.New("sse: replay unavailable, resync required")
	errSubscriptionLimit = errors.New("sse: subscription capacity reached")
)

var (
	_ server.Server     = (*Server)(nil)
	_ server.Endpointer = (*Server)(nil)
	_ server.Readier    = (*Server)(nil)
	_ io.Closer         = (*Server)(nil)
	_ http.Handler      = (*Server)(nil)
)

// Server is a multi-stream SSE transport server implementing Gala's server contracts.
// Server 是实现 Gala 传输服务器契约的多流 SSE 服务器。
type Server struct {
	httpSrv  *httpServer.Server
	endpoint *url.URL

	opts *ServerOptions

	mu              sync.RWMutex
	streams         map[string]*stream
	autoStreamCount int
	subscriberCount int
	stopping        atomic.Bool

	streamCtx    context.Context
	streamCancel context.CancelFunc
}

// NewServer constructs an SSE transport server from the supplied options.
// NewServer 根据传入选项构造 SSE 传输服务器。
func NewServer(opts ...ServerOption) *Server {
	o := NewOptions(opts...)
	streamCtx, streamCancel := context.WithCancel(context.Background())

	s := &Server{
		endpoint:     cloneURL(o.endpoint),
		opts:         o,
		streams:      make(map[string]*stream),
		streamCtx:    streamCtx,
		streamCancel: streamCancel,
	}

	var handler http.Handler = http.HandlerFunc(s.handleSSE)
	for i := len(o.filters) - 1; i >= 0; i-- {
		if wrapped := o.filters[i](handler); wrapped != nil {
			handler = wrapped
		}
	}

	httpOpts := make([]httpServer.ServerOption, 0, len(o.httpOpts)+1)
	httpOpts = append(httpOpts, o.httpOpts...)
	httpOpts = append(httpOpts, httpServer.WithHandler(handler))
	s.httpSrv = httpServer.NewServer(httpOpts...)

	return s
}

// Start listens and serves HTTP or HTTPS until Stop is called or serving fails.
// Start 监听并启动 HTTP/HTTPS 服务，直到调用 Stop 或发生错误。
func (s *Server) Start(ctx context.Context) error {
	return s.httpSrv.Start(ctx)
}

// Stop rejects new subscriptions, closes all active streams, and gracefully
// shuts down the underlying HTTP server.
// Stop 拒绝新订阅、关闭全部活跃流，并优雅关闭底层 HTTP 服务器。
func (s *Server) Stop(ctx context.Context) error {
	s.closeAllStreams()
	return s.httpSrv.Stop(ctx)
}

// Close rejects new subscriptions, closes all active streams, and releases the
// underlying HTTP server and any pre-bound listener.
// Close 拒绝新订阅、关闭全部活跃流，并释放底层 HTTP 服务器及预绑定监听器。
func (s *Server) Close() error {
	s.closeAllStreams()
	return s.httpSrv.Close()
}

// Health reports whether the server is actively serving requests.
// Health 报告服务器是否处于运行服务状态。
func (s *Server) Health() bool {
	return s.httpSrv.Health()
}

// Ready returns a channel closed once Start has prepared the listener and begun
// serving.
// Ready 返回在 Start 准备好监听器并开始服务时关闭的通道。
func (s *Server) Ready() <-chan struct{} {
	return s.httpSrv.Ready()
}

// Endpoint returns a defensive copy of the explicit endpoint configured via
// WithEndpoint (regardless of stop state), or delegates to the underlying HTTP
// server.
// Endpoint 若配置了 WithEndpoint 则返回其拷贝副本（不受停机状态影响），否则委托底层
// HTTP 服务器推导。
func (s *Server) Endpoint() (*url.URL, error) {
	if s.endpoint != nil {
		return cloneURL(s.endpoint), nil
	}
	return s.httpSrv.Endpoint()
}

// ServeHTTP executes the full request pipeline (metadata extraction, outer
// filters, and the SSE handler).
// ServeHTTP 执行完整的请求处理链路（请求头元数据提取、外层 Filter 与 SSE 处理器）。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.httpSrv.ServeHTTP(w, r)
}

// HTTPServer returns the underlying *http.Server for advanced hooks such as
// RegisterOnShutdown.
// HTTPServer 返回底层 *http.Server，便于注册 RegisterOnShutdown 等高级钩子。
func (s *Server) HTTPServer() *http.Server {
	return s.httpSrv.Server
}

// CreateStream ensures a stream with the given id exists. Returns true if a new
// stream was created, or false if it already existed or id is empty / server is
// stopping.
// CreateStream 确保指定 id 的流存在；新建成功返回 true，已存在、id 为空或已停机返回 false。
func (s *Server) CreateStream(id string) bool {
	if id == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping.Load() {
		return false
	}
	if _, exists := s.streams[id]; exists {
		return false
	}
	s.streams[id] = newStream(s.opts, false)
	return true
}

// RemoveStream removes the stream and disconnects all of its subscribers.
// RemoveStream 移除指定流并断开其全部订阅者。
func (s *Server) RemoveStream(id string) {
	s.mu.Lock()
	st, ok := s.streams[id]
	if ok {
		s.removeStreamLocked(id, st)
	}
	s.mu.Unlock()

	if ok {
		st.close()
	}
}

func (s *Server) removeStreamLocked(id string, st *stream) {
	delete(s.streams, id)
	if st.autoCreated {
		s.autoStreamCount--
	}
	if st.idleTimer != nil {
		st.idleTimer.Stop()
		st.idleTimer = nil
	}
}

// StreamExists reports whether a stream with the given id currently exists.
// StreamExists 报告指定 id 的流当前是否存在。
func (s *Server) StreamExists(id string) bool {
	s.mu.RLock()
	_, ok := s.streams[id]
	s.mu.RUnlock()
	return ok
}

// SubscriberCount returns the number of active subscribers on the given stream.
// SubscriberCount 返回指定流当前的活跃订阅者数量。
func (s *Server) SubscriberCount(id string) int {
	s.mu.RLock()
	st := s.streams[id]
	s.mu.RUnlock()
	if st == nil {
		return 0
	}
	return st.subscriberCount()
}

// Publish pushes ev to the target stream. It returns ErrServerClosed if stopping,
// ErrStreamNotFound if the stream does not exist, or sse.ErrInvalidField
// (possibly wrapped) if the event ID or type cannot be sent.
// Publish 向目标流推送事件；停机、流不存在、事件字段非法时返回对应错误。
func (s *Server) Publish(streamID string, ev sse.Event) error {
	if s.stopping.Load() {
		return ErrServerClosed
	}
	s.mu.RLock()
	st := s.streams[streamID]
	s.mu.RUnlock()
	if st == nil {
		return ErrStreamNotFound
	}
	if err := validateEvent(ev); err != nil {
		return err
	}
	if !st.publish(ev, time.Now()) {
		return ErrServerClosed
	}
	return nil
}

// PublishJSON marshals v with encoding/json/v2 and publishes it to streamID.
// PublishJSON 用 encoding/json/v2 序列化 v 并推送到目标流。
func (s *Server) PublishJSON(streamID, eventType string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("sse: marshal event data: %w", err)
	}
	return s.Publish(streamID, sse.Event{Type: eventType, Data: data})
}

// Broadcast fans out ev to every currently registered stream. Events with an
// invalid ID or type are dropped.
// Broadcast 将事件广播至当前全部已注册的流，丢弃 ID 或类型字段非法的事件。
func (s *Server) Broadcast(ev sse.Event) {
	if validateEvent(ev) == nil {
		s.broadcast(ev)
	}
}

func (s *Server) broadcast(ev sse.Event) {
	if s.stopping.Load() {
		return
	}
	s.mu.RLock()
	snapshot := make([]*stream, 0, len(s.streams))
	for _, st := range s.streams {
		snapshot = append(snapshot, st)
	}
	s.mu.RUnlock()

	if len(snapshot) == 0 {
		return
	}
	ev.Data = slices.Clone(ev.Data)
	now := time.Now()
	for _, st := range snapshot {
		st.publishCloned(ev, now)
	}
}

// BroadcastJSON marshals v with encoding/json/v2 and broadcasts it to all streams.
// BroadcastJSON 用 encoding/json/v2 序列化 v 并广播至全部流。
func (s *Server) BroadcastJSON(eventType string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("sse: marshal event data: %w", err)
	}
	ev := sse.Event{Type: eventType, Data: data}
	if err := validateEvent(ev); err != nil {
		return err
	}
	s.broadcast(ev)
	return nil
}

func validateEvent(ev sse.Event) error {
	// The SSE writer validates these fields while encoding a frame. Check them
	// here before the event can reach live queues or replay history.
	if strings.ContainsAny(ev.ID, "\r\n\x00") {
		return fmt.Errorf("%w: id contains a line break or NUL", sse.ErrInvalidField)
	}
	if strings.ContainsAny(ev.Type, "\r\n") {
		return fmt.Errorf("%w: type contains a line break", sse.ErrInvalidField)
	}
	return nil
}

func (s *Server) closeAllStreams() {
	s.stopping.Store(true)
	s.streamCancel()

	s.mu.Lock()
	all := s.streams
	for _, st := range all {
		if st.idleTimer != nil {
			st.idleTimer.Stop()
			st.idleTimer = nil
		}
	}
	s.streams = make(map[string]*stream)
	s.autoStreamCount = 0
	s.mu.Unlock()

	for _, st := range all {
		st.close()
	}
}

func (s *Server) subscribe(id, lastEventID string) (*stream, *subscriber, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping.Load() {
		return nil, nil, ErrServerClosed
	}
	st := s.streams[id]
	if st == nil {
		if s.opts.replaySize > 0 && lastEventID != "" {
			return nil, nil, ErrReplayUnavailable
		}
		if !s.opts.autoStream {
			return nil, nil, ErrStreamNotFound
		}
		if s.autoStreamCount >= s.opts.maxAutoStreams || s.subscriberCount >= s.opts.maxSubscribers {
			return nil, nil, errSubscriptionLimit
		}
		st = newStream(s.opts, true)
		s.streams[id] = st
		s.autoStreamCount++
	}
	if s.subscriberCount >= s.opts.maxSubscribers {
		return nil, nil, errSubscriptionLimit
	}
	sub, err := st.subscribe(lastEventID, time.Now())
	if err != nil {
		return nil, nil, err
	}
	if st.idleTimer != nil {
		st.idleTimer.Stop()
		st.idleTimer = nil
	}
	s.subscriberCount++
	return st, sub, nil
}

func (s *Server) unsubscribe(id string, st *stream, sub *subscriber) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sub.detached {
		return
	}
	sub.detached = true
	s.subscriberCount--
	if st.unsubscribe(sub) != 0 || !st.autoCreated || s.streams[id] != st || st.idleTimer != nil {
		return
	}
	if st.replaySize == 0 {
		s.removeStreamLocked(id, st)
		st.close()
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(s.opts.autoStreamIdleTTL, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.streams[id] == st && st.idleTimer == timer {
			s.removeStreamLocked(id, st)
			st.close()
		}
	})
	st.idleTimer = timer
}

type statusCoder interface {
	error
	StatusCode() int
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	if s.stopping.Load() {
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	if s.opts.path != "" && r.URL.Path != s.opts.path {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}

	if s.opts.authorizer != nil {
		if err := s.opts.authorizer(r); err != nil {
			code := http.StatusUnauthorized
			if sc, ok := errors.AsType[statusCoder](err); ok && sc.StatusCode() >= 400 && sc.StatusCode() < 600 {
				code = sc.StatusCode()
			}
			http.Error(w, http.StatusText(code), code)
			return
		}
	}

	streamID := s.opts.streamIDExtractor(r)
	if streamID == "" {
		http.Error(w, "missing stream id", http.StatusBadRequest)
		return
	}

	st, sub, err := s.subscribe(streamID, sse.LastEventID(r))
	if err != nil {
		switch err {
		case ErrStreamNotFound:
			http.Error(w, "stream not found", http.StatusNotFound)
		case ErrReplayUnavailable:
			http.Error(w, "replay unavailable, resync required", http.StatusConflict)
		default:
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		}
		return
	}

	sw, err := sse.NewWriter(w)
	if err != nil {
		s.unsubscribe(streamID, st, sub)
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	sw.WriteTimeout = s.opts.sendTimeout

	defer func() {
		s.unsubscribe(streamID, st, sub)
		if s.opts.onUnsubscribe != nil {
			s.opts.onUnsubscribe(streamID, r)
		}
	}()
	if s.opts.onSubscribe != nil {
		s.opts.onSubscribe(streamID, r)
	}

	var heartbeatC <-chan time.Time
	if s.opts.heartbeat > 0 {
		ticker := time.NewTicker(s.opts.heartbeat)
		defer ticker.Stop()
		heartbeatC = ticker.C
	}

	reqDone := r.Context().Done()
	srvDone := s.streamCtx.Done()
	for _, item := range sub.replay {
		select {
		case <-reqDone:
			return
		case <-srvDone:
			return
		case <-sub.done:
			return
		default:
		}
		if s.sendEvent(sw, item) != nil {
			return
		}
	}
	sub.replay = nil

	for {
		select {
		case <-reqDone:
			return
		case <-srvDone:
			return
		case <-sub.done:
			return
		case <-heartbeatC:
			if err := sw.Comment("ping"); err != nil {
				return
			}
		case item, ok := <-sub.ch:
			if !ok {
				return
			}
			if s.sendEvent(sw, item) != nil {
				return
			}
		}
	}
}

func (s *Server) sendEvent(w *sse.Writer, item stampedEvent) error {
	if item.expired(time.Now(), s.opts.eventTTL) {
		if s.opts.replaySize > 0 && s.opts.backpressure == BackpressureDisconnect {
			return ErrReplayUnavailable
		}
		return nil
	}
	return w.Send(item.event)
}
