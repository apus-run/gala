package ws

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// WebSocket data message frame types re-exported from gorilla/websocket.
// 透传自 gorilla/websocket 的数据帧类型常量。
const (
	TextMessage   = websocket.TextMessage
	BinaryMessage = websocket.BinaryMessage
)

var (
	// ErrSessionClosed is returned when sending to a closed session.
	// ErrSessionClosed 在向已关闭的会话发送消息时返回。
	ErrSessionClosed = errors.New("ws: session closed")

	// ErrSessionNotFound is returned when no active session matches the given ID.
	// ErrSessionNotFound 在指定 ID 的活跃会话不存在时返回。
	ErrSessionNotFound = errors.New("ws: session not found")

	// ErrSendBufferFull is returned by non-blocking sends when a session's
	// outbound buffer is full.
	// ErrSendBufferFull 在非阻塞发送遇到会话写队列满时返回。
	ErrSendBufferFull = errors.New("ws: send buffer full")
)

type outboundFrame struct {
	msgType int
	data    []byte
}

// Session represents a single upgraded WebSocket connection managed by [Server].
// Session 表示由 [Server] 管理的一条已升级 WebSocket 连接。
type Session struct {
	id     string
	ctx    context.Context
	cancel context.CancelFunc
	req    *http.Request
	conn   *websocket.Conn
	send   chan outboundFrame
	done   chan struct{}

	readLimit    int64
	readTimeout  time.Duration
	writeWait    time.Duration
	pingInterval time.Duration

	onMessage    MessageHandler
	onDisconnect DisconnectHandler
	onRemove     func(*Session)

	closing    atomic.Bool
	closed     chan struct{}
	closeErr   error
	causeMu    sync.Mutex
	closeCause error

	wg sync.WaitGroup
}

func newSession(
	id string,
	req *http.Request,
	conn *websocket.Conn,
	opts *ServerOptions,
	onRemove func(*Session),
) *Session {
	// Detach from net/http handler cancellation while keeping values
	// (such as server.RequestMetadata and outer filter values).
	// 与 net/http handler 结束时的取消信号解耦，同时保留请求元数据与外层 Filter 写入的值。
	ctx, cancel := context.WithCancel(context.WithoutCancel(req.Context()))

	return &Session{
		id:           id,
		ctx:          ctx,
		cancel:       cancel,
		req:          req,
		conn:         conn,
		send:         make(chan outboundFrame, opts.sendBufferSize),
		done:         make(chan struct{}),
		closed:       make(chan struct{}),
		readLimit:    opts.readLimit,
		readTimeout:  opts.sessionReadTimeout,
		writeWait:    opts.writeWait,
		pingInterval: opts.pingInterval,
		onMessage:    opts.onMessage,
		onDisconnect: opts.onDisconnect,
		onRemove:     onRemove,
	}
}

// ID returns the unique identifier of this session.
// ID 返回当前会话的唯一标识。
func (s *Session) ID() string {
	return s.id
}

// Context returns the session context carrying request metadata from the
// upgrade request. It is canceled when the session closes.
// Context 返回携带升级请求元数据的会话上下文，会话关闭时自动取消。
func (s *Session) Context() context.Context {
	return s.ctx
}

// Request returns the original HTTP upgrade request for read-only inspection
// (headers, query parameters, remote address, etc.).
// Request 返回升级时的原始 HTTP 请求（只读访问请求头、查询参数、远端地址等）。
func (s *Session) Request() *http.Request {
	return s.req
}

// Send enqueues a WebSocket frame to be written by the session's write pump,
// respecting ctx cancellation and session closure. A defensive copy of data
// is made so the caller may safely reuse the slice.
// Send 将消息帧入队交由会话写泵发送，响应 ctx 取消与会话关闭，并对 data 做防御性拷贝。
func (s *Session) Send(ctx context.Context, msgType int, data []byte) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-s.done:
		return ErrSessionClosed
	default:
	}

	frame := outboundFrame{
		msgType: msgType,
		data:    bytes.Clone(data),
	}

	select {
	case <-s.done:
		return ErrSessionClosed
	case <-ctx.Done():
		return ctx.Err()
	case s.send <- frame:
		return nil
	}
}

// TrySend attempts to enqueue a WebSocket frame without blocking. It returns
// [ErrSessionClosed] if the session is closed or [ErrSendBufferFull] if the
// outbound buffer is full.
// TrySend 非阻塞地将消息帧入队；会话已关闭返回 [ErrSessionClosed]，写队列满返回 [ErrSendBufferFull]。
func (s *Session) TrySend(msgType int, data []byte) error {
	select {
	case <-s.done:
		return ErrSessionClosed
	default:
	}
	return s.trySendShared(msgType, bytes.Clone(data))
}

func (s *Session) trySendShared(msgType int, data []byte) error {
	select {
	case <-s.done:
		return ErrSessionClosed
	default:
	}

	frame := outboundFrame{
		msgType: msgType,
		data:    data,
	}

	select {
	case <-s.done:
		return ErrSessionClosed
	case s.send <- frame:
		return nil
	default:
		return ErrSendBufferFull
	}
}

// Close closes the session idempotently with a normal closure frame.
// Close 幂等地关闭会话并尽力发送正常关闭控制帧。
func (s *Session) Close() error {
	return s.closeWithCode(websocket.CloseNormalClosure, "", nil)
}

func (s *Session) setCloseCause(err error) {
	if err == nil {
		return
	}
	s.causeMu.Lock()
	if s.closeCause == nil {
		s.closeCause = err
	}
	s.causeMu.Unlock()
}

func (s *Session) getCloseCause() error {
	s.causeMu.Lock()
	defer s.causeMu.Unlock()
	return s.closeCause
}

func (s *Session) closeWithCode(code int, reason string, cause error) error {
	return s.closeWithContext(context.Background(), code, reason, cause)
}

func (s *Session) closeWithContext(ctx context.Context, code int, reason string, cause error) error {
	s.setCloseCause(cause)
	if !s.closing.CompareAndSwap(false, true) {
		select {
		case <-s.closed:
			return s.closeErr
		case <-ctx.Done():
			_ = s.conn.Close()
			return ctx.Err()
		}
	}
	defer close(s.closed)
	close(s.done)
	s.cancel()

	if ctx.Err() == nil {
		// Interrupt the current write if the caller cancels before its deadline.
		stop := context.AfterFunc(ctx, func() { _ = s.conn.Close() })
		defer stop()
		deadline := time.Now().Add(closeControlTimeout(s.writeWait))
		if stopDeadline, ok := ctx.Deadline(); ok && stopDeadline.Before(deadline) {
			deadline = stopDeadline
		}
		_ = s.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), deadline)
	}
	s.closeErr = s.conn.Close()

	if s.onRemove != nil {
		s.onRemove(s)
	}
	return s.closeErr
}

func closeControlTimeout(writeWait time.Duration) time.Duration {
	if writeWait > 0 && writeWait < time.Second {
		return writeWait
	}
	return time.Second
}

// start launches readPump and writePump and invokes onDisconnect exactly once
// after both pumps exit. serverWG is decremented only after onDisconnect returns.
// start 启动读写泵，在双泵均退出后至多触发一次 onDisconnect，并随后递减 serverWG。
func (s *Session) start(serverWG *sync.WaitGroup) {
	s.wg.Add(2)
	serverWG.Add(1)

	go s.writePump()
	go func() {
		defer serverWG.Done()
		s.readPump()
		s.wg.Wait()
		s.notifyDisconnect()
	}()
}

func (s *Session) notifyDisconnect() {
	if s.onDisconnect != nil {
		_ = callHook("OnDisconnect", func() error {
			s.onDisconnect(s, s.getCloseCause())
			return nil
		})
	}
}

func (s *Session) readPump() {
	defer s.wg.Done()

	if s.readLimit > 0 {
		s.conn.SetReadLimit(s.readLimit)
	}
	if s.readTimeout > 0 {
		_ = s.conn.SetReadDeadline(time.Now().Add(s.readTimeout))
		origPing := s.conn.PingHandler()
		s.conn.SetPingHandler(func(appData string) error {
			_ = s.conn.SetReadDeadline(time.Now().Add(s.readTimeout))
			return origPing(appData)
		})
		s.conn.SetPongHandler(func(string) error {
			return s.conn.SetReadDeadline(time.Now().Add(s.readTimeout))
		})
	}

	for {
		msgType, data, err := s.readMessage()
		if err != nil {
			code := websocket.CloseNormalClosure
			if errors.Is(err, websocket.ErrReadLimit) {
				code = websocket.CloseMessageTooBig
			}
			_ = s.closeWithCode(code, "", err)
			return
		}
		if s.readTimeout > 0 {
			_ = s.conn.SetReadDeadline(time.Now().Add(s.readTimeout))
		}
		if s.onMessage != nil {
			if err := callHook("OnMessage", func() error { return s.onMessage(s, msgType, data) }); err != nil {
				_ = s.closeWithCode(websocket.CloseNormalClosure, "", err)
				return
			}
		}
	}
}

func (s *Session) readMessage() (int, []byte, error) {
	messageType, r, err := s.conn.NextReader()
	if err != nil {
		return 0, nil, err
	}
	// Gorilla applies SetReadLimit before decompression. Also bound the
	// decoded reader so compressed messages use the same application limit.
	if s.readLimit > 0 && s.readLimit < math.MaxInt64 {
		r = io.LimitReader(r, s.readLimit+1)
	}
	data, err := io.ReadAll(r)
	if s.readLimit > 0 && int64(len(data)) > s.readLimit {
		return 0, nil, websocket.ErrReadLimit
	}
	return messageType, data, err
}

func callHook(name string, fn func() error) (err error) {
	defer func() {
		if value := recover(); value != nil {
			err = fmt.Errorf("ws: %s panicked: %v", name, value)
			slog.Error("websocket callback panicked", "callback", name, "error", err, "stack", string(debug.Stack()))
		}
	}()
	return fn()
}

func (s *Session) writePump() {
	defer s.wg.Done()

	var ticker *time.Ticker
	var tickCh <-chan time.Time
	if s.pingInterval > 0 {
		ticker = time.NewTicker(s.pingInterval)
		tickCh = ticker.C
		defer ticker.Stop()
	}

	for {
		select {
		case <-s.done:
			return
		case frame := <-s.send:
			if s.writeWait > 0 {
				_ = s.conn.SetWriteDeadline(time.Now().Add(s.writeWait))
			}
			if err := s.conn.WriteMessage(frame.msgType, frame.data); err != nil {
				_ = s.closeWithCode(websocket.CloseNormalClosure, "", err)
				return
			}
		case <-tickCh:
			deadline := time.Now().Add(closeControlTimeout(s.writeWait))
			if s.writeWait > 0 {
				deadline = time.Now().Add(s.writeWait)
			}
			if err := s.conn.WriteControl(websocket.PingMessage, nil, deadline); err != nil {
				_ = s.closeWithCode(websocket.CloseNormalClosure, "", err)
				return
			}
		}
	}
}
