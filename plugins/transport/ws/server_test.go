package ws

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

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
	if err := srv.Stop(ctx); err != nil {
		t.Fatalf("Stop with OnConnect pending: %v", err)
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
	if got := disconnects.Load(); got != 0 {
		t.Fatalf("OnDisconnect called %d times after the stopped session resumed", got)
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
