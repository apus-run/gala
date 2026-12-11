package ws

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestSessionCallbackPanicIsIsolated(t *testing.T) {
	disconnected := make(chan error, 1)
	_, endpoint, _ := startTestServer(t,
		WithOnMessage(func(*Session, int, []byte) error { panic("message callback failed") }),
		WithOnDisconnect(func(_ *Session, err error) {
			disconnected <- err
			panic("disconnect callback failed")
		}),
	)
	conn, _, err := websocket.DefaultDialer.Dial(endpoint+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.WriteMessage(websocket.TextMessage, []byte("message")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-disconnected:
		if got == nil || !strings.Contains(got.Error(), "OnMessage panicked") {
			t.Fatalf("disconnect error = %v, want recovered message callback panic", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("session was not closed after the callback panic")
	}
}

type slowCloseListener struct {
	net.Listener
	closeWrites chan struct{}
	release     <-chan struct{}
}

func (l slowCloseListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &slowCloseConn{Conn: conn, closeWrites: l.closeWrites, release: l.release, closed: make(chan struct{})}, nil
}

type slowCloseConn struct {
	net.Conn
	closeWrites chan struct{}
	release     <-chan struct{}
	closed      chan struct{}
	closeOnce   sync.Once
}

func (c *slowCloseConn) Write(data []byte) (int, error) {
	if len(data) != 0 && data[0] == 0x80|websocket.CloseMessage {
		c.closeWrites <- struct{}{}
		select {
		case <-c.closed:
		case <-c.release:
		}
		return 0, net.ErrClosed
	}
	return c.Conn.Write(data)
}

func (c *slowCloseConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func TestStopCancelsPendingCloseFrameAndReleasesRemainingSessions(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closeWrites, release := make(chan struct{}, 2), make(chan struct{})
	connected := make(chan struct{}, 2)
	srv, endpoint, _ := startTestServer(t,
		WithListener(slowCloseListener{Listener: lis, closeWrites: closeWrites, release: release}),
		WithOnConnect(func(*Session) error { connected <- struct{}{}; return nil }),
	)
	t.Cleanup(func() { close(release) })
	for range 2 {
		conn, _, err := websocket.DefaultDialer.Dial(endpoint+"/ws", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		<-connected
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- srv.Stop(ctx) }()
	select {
	case <-closeWrites:
	case <-time.After(time.Second):
		t.Fatal("server did not send the first close frame")
	}
	cancel()
	select {
	case err := <-stopped:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Stop() = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Stop remained blocked on a close frame")
	}
	if srv.SessionCount() != 0 || len(closeWrites) != 0 {
		t.Fatal("Stop did not force-close all remaining sessions")
	}
}

func startTestServer(t *testing.T, opts ...ServerOption) (*Server, string, func()) {
	t.Helper()
	srv := NewServer(append([]ServerOption{WithAddress("127.0.0.1:0")}, opts...)...)
	startDone := make(chan error, 1)
	go func() { startDone <- srv.Start(t.Context()) }()

	cleanup := sync.OnceFunc(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Stop(ctx); err != nil {
			t.Errorf("Stop: %v", err)
		}
		select {
		case err := <-startDone:
			if err != nil {
				t.Errorf("Start: %v", err)
			}
		case <-ctx.Done():
			t.Error("Start did not exit after Stop")
		}
	})
	t.Cleanup(cleanup)

	select {
	case <-srv.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("server did not become ready")
	}
	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatalf("Endpoint: %v", err)
	}
	return srv, ep.String(), cleanup
}

func TestStopPreventsStartingPumpsAfterOnConnect(t *testing.T) {
	entered := make(chan *Session, 1)
	release := make(chan struct{})
	handlerDone := make(chan struct{})
	releaseConnect := sync.OnceFunc(func() { close(release) })
	defer releaseConnect()
	var disconnects atomic.Int32

	srv, wsBase, _ := startTestServer(t,
		WithFilters(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(handlerDone)
				next.ServeHTTP(w, r)
			})
		}),
		WithOnConnect(func(sess *Session) error {
			entered <- sess
			<-release
			return nil
		}),
		WithOnDisconnect(func(*Session, error) { disconnects.Add(1) }),
	)
	conn, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var sess *Session
	select {
	case sess = <-entered:
	case <-ctx.Done():
		t.Fatal("OnConnect did not run")
	}
	stopCtx, stopCancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stopCancel()
	if err := srv.Stop(stopCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop with OnConnect pending = %v, want deadline exceeded", err)
	}
	if sess.Context().Err() == nil || srv.SessionCount() != 0 {
		t.Fatal("Stop did not close and remove the pending session")
	}
	releaseConnect()
	select {
	case <-handlerDone:
	case <-ctx.Done():
		t.Fatal("upgrade handler did not finish")
	}
	if err := srv.Stop(ctx); err != nil {
		t.Fatalf("Stop after OnConnect: %v", err)
	}
	if got := disconnects.Load(); got != 1 {
		t.Fatalf("OnDisconnect called %d times after the stopped session resumed", got)
	}
}

func TestReadLimitAppliesAfterDecompression(t *testing.T) {
	const limit = 64
	var messages atomic.Int32
	_, endpoint, _ := startTestServer(t, WithEnableCompression(true), WithReadLimit(limit),
		WithOnMessage(func(*Session, int, []byte) error { messages.Add(1); return nil }))
	dialer := *websocket.DefaultDialer
	dialer.EnableCompression = true
	conn, resp, err := dialer.DialContext(t.Context(), endpoint+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if !strings.Contains(resp.Header.Get("Sec-WebSocket-Extensions"), "permessage-deflate") {
		t.Fatal("compression was not negotiated")
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if err := conn.WriteMessage(websocket.TextMessage, []byte(strings.Repeat("event data ", 10))); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
		t.Fatalf("client read = %v, want MessageTooBig", err)
	}
	if got := messages.Load(); got != 0 {
		t.Fatalf("OnMessage called %d times for an oversized decoded message", got)
	}
}

func TestUpgradeAdmissionRecheckedAfterHandshake(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop bool
	}{
		{name: "capacity reached during upgrade"},
		{name: "stopped during upgrade", stop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waiting := make(chan struct{})
			resume := make(chan struct{})
			resumeUpgrade := sync.OnceFunc(func() { close(resume) })
			defer resumeUpgrade()
			active := make(chan *Session, 1)
			srv, wsBase, _ := startTestServer(t,
				WithMaxSessions(1),
				WithSessionIDGenerator(func(r *http.Request) string {
					if r.URL.RawQuery == "wait" {
						close(waiting)
						<-resume
						return "pending"
					}
					// A custom generator may ask the server to produce the ID.
					return ""
				}),
				WithOnConnect(func(sess *Session) error { active <- sess; return nil }),
			)
			pending := dialSession(t, wsBase+"/ws?wait", nil)
			awaitValue(t, waiting)
			if tc.stop {
				if err := srv.Stop(nil); err != nil {
					t.Fatalf("Stop: %v", err)
				}
			} else {
				dialSession(t, wsBase+"/ws", nil)
				sess := awaitValue(t, active)
				if sess.ID() == "" || !srv.Health() || srv.SessionCount() != 1 {
					t.Fatal("ready server did not register the admitted session")
				}
				srv.RangeSessions(nil)
				if err := srv.Send(t.Context(), "missing", TextMessage, nil); !errors.Is(err, ErrSessionNotFound) {
					t.Fatalf("Send missing session: %v", err)
				}
				if err := srv.TrySend("missing", TextMessage, nil); !errors.Is(err, ErrSessionNotFound) {
					t.Fatalf("TrySend missing session: %v", err)
				}
			}

			res := httptest.NewRecorder()
			srv.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/ws", nil))
			if res.Code != http.StatusServiceUnavailable {
				t.Fatalf("new request status = %d, want 503", res.Code)
			}
			resumeUpgrade()
			if _, _, err := pending.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseGoingAway) {
				t.Fatalf("pending upgrade read = %v, want GoingAway", err)
			}
		})
	}
}

func TestStopDeadlineWhileDisconnectCallbackRuns(t *testing.T) {
	connected := make(chan struct{}, 1)
	disconnecting := make(chan struct{}, 1)
	release := make(chan struct{})
	releaseCallback := sync.OnceFunc(func() { close(release) })
	defer releaseCallback()
	srv, wsBase, _ := startTestServer(t,
		WithOnConnect(func(*Session) error { connected <- struct{}{}; return nil }),
		WithOnDisconnect(func(*Session, error) { disconnecting <- struct{}{}; <-release }),
	)
	conn := dialSession(t, wsBase+"/ws", nil)
	awaitValue(t, connected)
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	awaitValue(t, disconnecting)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := srv.Stop(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop with a pending callback = %v, want deadline exceeded", err)
	}
	releaseCallback()
	if err := srv.Stop(t.Context()); err != nil {
		t.Fatalf("Stop after draining callback: %v", err)
	}
}

func dialSession(t *testing.T, target string, headers http.Header) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.DialContext(t.Context(), target, headers)
	if err != nil {
		t.Fatalf("dial %s: %v", target, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return conn
}

func awaitValue[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for session event")
		var zero T
		return zero
	}
}
