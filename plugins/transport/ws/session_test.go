package ws

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apus-run/gala/server"
	"github.com/gorilla/websocket"
)

func TestSessionConcurrentSendAndBroadcast(t *testing.T) {
	var ids sync.Map
	connected := make(chan string, 2)
	var seq atomic.Int64

	srv, wsBase, cleanup := startTestServer(t,
		WithSessionIDGenerator(func(r *http.Request) string {
			return "sess-" + strconv.FormatInt(seq.Add(1), 10)
		}),
		WithOnConnect(func(s *Session) error {
			ids.Store(s.ID(), s)
			if s.Request() == nil || s.Request().URL.Path != "/ws" {
				return errors.New("missing request")
			}
			connected <- s.ID()
			return nil
		}),
	)
	defer cleanup()

	c1, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	c2, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()

	id1 := <-connected
	id2 := <-connected

	if srv.SessionCount() != 2 {
		t.Fatalf("SessionCount() = %d, want 2", srv.SessionCount())
	}
	if _, ok := srv.Session(id1); !ok {
		t.Fatalf("Session(%q) not found", id1)
	}

	// RangeSessions early stop.
	visited := 0
	srv.RangeSessions(func(*Session) bool {
		visited++
		return false
	})
	if visited != 1 {
		t.Fatalf("RangeSessions visited = %d, want 1", visited)
	}

	// Verify defensive copy: mutating caller slice after Send does not corrupt payload.
	buf := []byte("original")
	if err := srv.Send(context.Background(), id1, TextMessage, buf); err != nil {
		t.Fatalf("Send = %v", err)
	}
	copy(buf, "MUTATED!")
	_, got, err := c1.ReadMessage()
	if err != nil || string(got) != "original" {
		t.Fatalf("c1 got (%q, %v), want original", got, err)
	}

	// Broadcast delivers to both clients.
	if n := srv.Broadcast(TextMessage, []byte("broadcast-msg")); n != 2 {
		t.Fatalf("Broadcast() = %d, want 2", n)
	}
	for i, c := range []*websocket.Conn{c1, c2} {
		_, got, err := c.ReadMessage()
		if err != nil || string(got) != "broadcast-msg" {
			t.Fatalf("client %d broadcast = (%q, %v), want broadcast-msg", i, got, err)
		}
	}

	// Concurrent TrySend under -race.
	const workers = 8
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(i int) {
			defer wg.Done()
			_ = srv.TrySend(id2, TextMessage, []byte("m-"+strconv.Itoa(i)))
		}(i)
	}
	wg.Wait()

	for range workers {
		if _, _, err := c2.ReadMessage(); err != nil {
			t.Fatalf("c2 concurrent read = %v", err)
		}
	}
}

func TestSessionSlowConsumerNonBlocking(t *testing.T) {
	sessCh := make(chan *Session, 1)
	srv, wsBase, cleanup := startTestServer(t,
		WithSendBufferSize(1),
		WithOnConnect(func(s *Session) error {
			sessCh <- s
			return nil
		}),
	)
	defer cleanup()

	conn, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	sess := <-sessCh

	// Create a synthetic full buffer scenario directly on a detached session
	// to deterministically test ErrSendBufferFull and Send(canceledCtx) without
	// relying on kernel TCP buffer sizing.
	detached := &Session{
		send: make(chan outboundFrame, 1),
		done: make(chan struct{}),
	}
	if err := detached.TrySend(TextMessage, []byte("1")); err != nil {
		t.Fatalf("first TrySend = %v", err)
	}
	if err := detached.TrySend(TextMessage, []byte("2")); !errors.Is(err, ErrSendBufferFull) {
		t.Fatalf("second TrySend = %v, want ErrSendBufferFull", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := detached.Send(canceledCtx, TextMessage, []byte("3")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Send(canceled) = %v, want context.Canceled", err)
	}

	timeoutCtx, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel2()
	if err := detached.Send(timeoutCtx, TextMessage, []byte("3")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Send(timeout) = %v, want context.DeadlineExceeded", err)
	}

	// Verify closed session returns ErrSessionClosed.
	_ = sess.Close()
	if err := sess.TrySend(TextMessage, []byte("after-close")); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("TrySend after Close = %v, want ErrSessionClosed", err)
	}
	if err := sess.Send(context.Background(), TextMessage, []byte("after-close")); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("Send after Close = %v, want ErrSessionClosed", err)
	}
	_ = srv
}

func TestSessionReadLimitClosesConnection(t *testing.T) {
	discErr := make(chan error, 1)
	_, wsBase, cleanup := startTestServer(t,
		WithReadLimit(16),
		WithOnDisconnect(func(_ *Session, err error) {
			discErr <- err
		}),
	)
	defer cleanup()

	conn, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if err := conn.WriteMessage(TextMessage, bytes.Repeat([]byte("a"), 64)); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-discErr:
		if err == nil {
			t.Fatal("expected non-nil disconnect error when read limit exceeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for read-limit disconnect")
	}
}

func TestSessionReadTimeoutAndPingRenewal(t *testing.T) {
	discCh := make(chan struct{}, 2)
	_, wsBase, cleanup := startTestServer(t,
		WithSessionReadTimeout(90*time.Millisecond),
		WithOnDisconnect(func(*Session, error) {
			discCh <- struct{}{}
		}),
	)
	defer cleanup()

	// 1. Idle connection closes after timeout.
	cIdle, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cIdle.Close()

	select {
	case <-discCh:
	case <-time.After(time.Second):
		t.Fatal("idle connection did not time out")
	}

	// 2. Connection sending Ping frames stays alive past timeout.
	cKeepAlive, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cKeepAlive.Close()

	for range 4 {
		time.Sleep(35 * time.Millisecond)
		if err := cKeepAlive.WriteControl(websocket.PingMessage, []byte("hb"), time.Now().Add(time.Second)); err != nil {
			t.Fatalf("WriteControl(ping) = %v", err)
		}
	}
	select {
	case <-discCh:
		t.Fatal("keepalive connection was closed despite ping frames")
	default:
	}
}

func TestServerPingInterval(t *testing.T) {
	_, wsBase, cleanup := startTestServer(t,
		WithPingInterval(25*time.Millisecond),
		WithWriteWait(time.Second),
	)
	defer cleanup()

	conn, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	pingSeen := make(chan struct{}, 1)
	conn.SetPingHandler(func(string) error {
		select {
		case pingSeen <- struct{}{}:
		default:
		}
		return conn.WriteControl(websocket.PongMessage, nil, time.Now().Add(time.Second))
	})

	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	select {
	case <-pingSeen:
	case <-time.After(time.Second):
		t.Fatal("did not receive server-initiated Ping frame")
	}
}

func TestOnConnectCanSendBeyondQueueCapacity(t *testing.T) {
	_, endpoint, _ := startTestServer(t, WithSendBufferSize(1), WithOnConnect(func(s *Session) error {
		ctx, cancel := context.WithTimeout(s.Context(), 2*time.Second)
		defer cancel()
		for _, msg := range []string{"welcome", "snapshot"} {
			if err := s.Send(ctx, TextMessage, []byte(msg)); err != nil {
				return err
			}
		}
		return nil
	}))
	conn := dialSession(t, endpoint+"/ws", nil)
	for _, want := range []string{"welcome", "snapshot"} {
		_, got, err := conn.ReadMessage()
		if err != nil || string(got) != want {
			t.Fatalf("read %q, %v, want %q", got, err, want)
		}
	}
}

func TestOnConnectRejectsWithoutDisconnect(t *testing.T) {
	var discCount atomic.Int32
	entered := make(chan string, 1)
	release := make(chan struct{})
	reject := sync.OnceFunc(func() { close(release) })
	srv, wsBase, cleanup := startTestServer(t,
		WithOnConnect(func(session *Session) error {
			entered <- session.ID()
			<-release
			return errors.New("rejected")
		}),
		WithOnDisconnect(func(*Session, error) {
			discCount.Add(1)
		}),
	)
	defer cleanup()
	defer reject()

	conn, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	id := awaitValue(t, entered)
	if _, visible := srv.Session(id); visible || srv.Broadcast(TextMessage, []byte("update")) != 0 {
		t.Fatal("pending session was visible before acceptance")
	}
	reject()
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("expected connection to close after OnConnect rejection")
	}
	if srv.SessionCount() != 0 {
		t.Fatalf("SessionCount() = %d, want 0", srv.SessionCount())
	}
	if discCount.Load() != 0 {
		t.Fatalf("OnDisconnect called %d times for rejected session, want 0", discCount.Load())
	}
}

func TestOnMessageErrorAndCloseInCallbackNoDeadlock(t *testing.T) {
	var discCount atomic.Int32
	discDone := make(chan error, 2)
	boom := errors.New("handler boom")

	_, wsBase, cleanup := startTestServer(t,
		WithOnMessage(func(s *Session, _ int, data []byte) error {
			if string(data) == "self-close" {
				_ = s.Close()
				return nil
			}
			return boom
		}),
		WithOnDisconnect(func(_ *Session, err error) {
			discCount.Add(1)
			discDone <- err
		}),
	)
	defer cleanup()

	// Case 1: OnMessage returns error.
	c1, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	_ = c1.WriteMessage(TextMessage, []byte("fail"))
	select {
	case err := <-discDone:
		if !errors.Is(err, boom) {
			t.Fatalf("disconnect cause = %v, want %v", err, boom)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for error disconnect")
	}

	// Case 2: OnMessage calls s.Close() directly without deadlocking.
	c2, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	_ = c2.WriteMessage(TextMessage, []byte("self-close"))
	select {
	case <-discDone:
	case <-time.After(2 * time.Second):
		t.Fatal("self-close inside OnMessage deadlocked")
	}

	if discCount.Load() != 2 {
		t.Fatalf("OnDisconnect total = %d, want 2", discCount.Load())
	}
}

func TestSessionSendUnblocksOnClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sess := &Session{send: make(chan outboundFrame), done: make(chan struct{})}
		result := make(chan error, 1)
		go func() { result <- sess.Send(nil, TextMessage, []byte("pending")) }()
		synctest.Wait()
		close(sess.done)
		if err := <-result; !errors.Is(err, ErrSessionClosed) {
			t.Fatalf("blocked Send returned %v, want ErrSessionClosed", err)
		}
	})
}

func TestSessionWriteErrorClosesConnection(t *testing.T) {
	connected := make(chan *Session, 1)
	disconnected := make(chan error, 1)
	_, wsBase, _ := startTestServer(t,
		WithWriteWait(100*time.Millisecond),
		WithOnConnect(func(sess *Session) error { connected <- sess; return nil }),
		WithOnDisconnect(func(_ *Session, err error) { disconnected <- err }),
	)
	dialSession(t, wsBase+"/ws", nil)
	sess := awaitValue(t, connected)
	if err := sess.Send(t.Context(), -1, nil); err != nil {
		t.Fatalf("queue frame: %v", err)
	}
	if err := awaitValue(t, disconnected); err == nil {
		t.Fatal("write error was not reported to OnDisconnect")
	}
}

func TestSessionPingWriteFailureCancelsBlockedReader(t *testing.T) {
	messages := make(chan *Session, 1)
	release := make(chan struct{})
	releaseReader := sync.OnceFunc(func() { close(release) })
	defer releaseReader()
	disconnect := make(chan error, 1)
	_, wsBase, _ := startTestServer(t,
		WithPingInterval(10*time.Millisecond), WithWriteWait(0),
		WithSessionReadTimeout(time.Second), WithMetadataHeaders("X-Trace"),
		WithOnMessage(func(sess *Session, _ int, _ []byte) error {
			messages <- sess
			<-release
			return nil
		}),
		WithOnDisconnect(func(_ *Session, err error) { disconnect <- err }),
	)
	conn := dialSession(t, wsBase+"/ws", http.Header{"X-Trace": {"request-1"}})
	if err := conn.WriteControl(websocket.PongMessage, nil, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteMessage(TextMessage, []byte("work")); err != nil {
		t.Fatal(err)
	}
	sess := awaitValue(t, messages)
	if trace := server.GetRequestMetadata(sess.Context(), "X-Trace"); trace != "request-1" {
		t.Fatalf("session trace = %q, want request-1", trace)
	}
	// Fail subsequent writes while the read pump is still in the callback.
	if err := sess.conn.UnderlyingConn().Close(); err != nil {
		t.Fatal(err)
	}
	awaitValue(t, sess.Context().Done())
	releaseReader()
	if err := awaitValue(t, disconnect); err == nil {
		t.Fatal("ping write failure was not reported to OnDisconnect")
	}
}

func TestDuplicateSessionIDReplacesOldWithoutDeletingNew(t *testing.T) {
	connected := make(chan *Session, 2)
	disconnected := make(chan *Session, 2)

	srv, wsBase, cleanup := startTestServer(t,
		WithSessionIDGenerator(func(*http.Request) string { return "user-1" }),
		WithOnConnect(func(s *Session) error {
			connected <- s
			return nil
		}),
		WithOnDisconnect(func(s *Session, _ error) {
			disconnected <- s
		}),
	)
	defer cleanup()

	if got := srv.Broadcast(TextMessage, []byte("empty")); got != 0 {
		t.Fatalf("Broadcast() with 0 sessions = %d, want 0", got)
	}

	c1 := dialSession(t, wsBase+"/ws", nil)
	s1 := awaitValue(t, connected)

	// Second connection with the same ID should replace s1, close c1, and keep s2 registered.
	c2 := dialSession(t, wsBase+"/ws", nil)
	s2 := awaitValue(t, connected)
	if s1 == s2 {
		t.Fatal("expected distinct session instances")
	}

	// Old client must be closed and its disconnect callback must fire without removing s2.
	if _, _, err := c1.ReadMessage(); err == nil {
		t.Fatal("expected replaced client c1 to be closed")
	}
	if gone := awaitValue(t, disconnected); gone != s1 {
		t.Fatalf("disconnected session = %p, want old session %p", gone, s1)
	}

	if got := srv.SessionCount(); got != 1 {
		t.Fatalf("SessionCount() = %d, want 1", got)
	}
	cur, ok := srv.Session("user-1")
	if !ok || cur != s2 {
		t.Fatalf("Session(user-1) = (%p, %v), want (%p, true)", cur, ok, s2)
	}

	if err := srv.Send(t.Context(), "user-1", TextMessage, []byte("hello-c2")); err != nil {
		t.Fatalf("Send to replacement session = %v", err)
	}
	_, msg, err := c2.ReadMessage()
	if err != nil || string(msg) != "hello-c2" {
		t.Fatalf("c2 ReadMessage = (%q, %v), want hello-c2", msg, err)
	}
}
