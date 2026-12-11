package sse_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apus-run/gala"
	csse "github.com/apus-run/gala/components/sse"
	galasse "github.com/apus-run/gala/plugins/transport/sse"
	"github.com/apus-run/gala/server"
)

type httpStatusError struct {
	code int
	msg  string
}

func (e httpStatusError) Error() string   { return e.msg }
func (e httpStatusError) StatusCode() int { return e.code }

func startTestServer(t *testing.T, opts ...galasse.ServerOption) (*galasse.Server, *url.URL, func()) {
	t.Helper()
	allOpts := append([]galasse.ServerOption{galasse.WithAddress("127.0.0.1:0")}, opts...)
	srv := galasse.NewServer(allOpts...)

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Start(context.Background())
	}()

	select {
	case <-srv.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Ready()")
	}

	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatalf("Endpoint() error = %v", err)
	}

	cleanup := func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Stop(stopCtx); err != nil {
			t.Errorf("Stop() error = %v", err)
		}
		if err := <-errCh; err != nil {
			t.Errorf("Start() error = %v", err)
		}
	}
	return srv, ep, cleanup
}

func TestServerLifecycleAndPublishBroadcast(t *testing.T) {
	var subscribed, unsubscribed atomic.Int32
	srv, ep, cleanup := startTestServer(t,
		galasse.WithPath("/events"),
		galasse.WithOnSubscribe(func(streamID string, _ *http.Request) {
			if streamID == "news" {
				subscribed.Add(1)
			}
		}),
		galasse.WithOnUnsubscribe(func(streamID string, _ *http.Request) {
			if streamID == "news" {
				unsubscribed.Add(1)
			}
		}),
	)

	if !srv.CreateStream("news") {
		t.Fatal("CreateStream(news) = false, want true")
	}
	if srv.CreateStream("news") {
		t.Fatal("duplicate CreateStream(news) = true, want false")
	}
	if !srv.StreamExists("news") {
		t.Fatal("StreamExists(news) = false, want true")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.String()+"/events?stream=news", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	for srv.SubscriberCount("news") == 0 {
		select {
		case <-ctx.Done():
			t.Fatal("subscriber did not attach")
		default:
			time.Sleep(time.Millisecond)
		}
	}

	payload := []byte("hello")
	if err := srv.Publish("news", csse.Event{ID: "1", Type: "msg", Data: payload}); err != nil {
		t.Fatalf("Publish() error = %v", err)
	}
	payload[0] = 'X'

	if err := srv.PublishJSON("news", "json", map[string]string{"k": "v"}); err != nil {
		t.Fatalf("PublishJSON() error = %v", err)
	}
	if err := srv.BroadcastJSON("broadcast", map[string]int{"n": 7}); err != nil {
		t.Fatalf("BroadcastJSON() error = %v", err)
	}

	reader := csse.NewReader(resp.Body)
	ev1, err := reader.Next()
	if err != nil {
		t.Fatalf("reader.Next(1) error = %v", err)
	}
	if ev1.ID != "1" || ev1.Type != "msg" || string(ev1.Data) != "hello" {
		t.Fatalf("ev1 = %+v, want id=1 type=msg data=hello", ev1)
	}

	ev2, err := reader.Next()
	if err != nil {
		t.Fatalf("reader.Next(2) error = %v", err)
	}
	if ev2.Type != "json" || string(ev2.Data) != `{"k":"v"}` {
		t.Fatalf("ev2 = %+v, want type=json data={\"k\":\"v\"}", ev2)
	}

	ev3, err := reader.Next()
	if err != nil {
		t.Fatalf("reader.Next(3) error = %v", err)
	}
	if ev3.Type != "broadcast" || string(ev3.Data) != `{"n":7}` {
		t.Fatalf("ev3 = %+v, want type=broadcast data={\"n\":7}", ev3)
	}

	cleanup()

	if _, err := reader.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("reader.Next() after Stop = %v, want io.EOF", err)
	}
	if subscribed.Load() != 1 {
		t.Fatalf("subscribed = %d, want 1", subscribed.Load())
	}
	if err := srv.Publish("news", csse.Event{Data: []byte("late")}); !errors.Is(err, galasse.ErrServerClosed) {
		t.Fatalf("Publish after Stop = %v, want ErrServerClosed", err)
	}
}

func TestReplayWithLastEventIDAndTTL(t *testing.T) {
	srv, ep, cleanup := startTestServer(t,
		galasse.WithReplay(3),
		galasse.WithBufferSize(1),
		galasse.WithEventTTL(5*time.Second),
	)
	defer cleanup()

	srv.CreateStream("chat")
	for i, msg := range []string{"m1", "m2", "m3", "m4"} {
		if err := srv.Publish("chat", csse.Event{ID: fmt.Sprint(i + 1), Data: []byte(msg)}); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.String()+"/?stream=chat", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Last-Event-ID", "2")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	reader := csse.NewReader(resp.Body)
	for _, want := range []struct{ id, data string }{{"3", "m3"}, {"4", "m4"}} {
		ev, err := reader.Next()
		if err != nil {
			t.Fatalf("reader.Next() error = %v", err)
		}
		if ev.ID != want.id || string(ev.Data) != want.data {
			t.Fatalf("replayed ev = (id=%q, data=%q), want (%q, %q)", ev.ID, ev.Data, want.id, want.data)
		}
	}
	if err := srv.Publish("chat", csse.Event{ID: "5", Data: []byte("m5")}); err != nil {
		t.Fatal(err)
	}
	ev, err := reader.Next()
	if err != nil || ev.ID != "5" || string(ev.Data) != "m5" {
		t.Fatalf("live event after replay = %+v, error = %v", ev, err)
	}
}

func TestBackpressurePolicies(t *testing.T) {
	t.Run("drop newest", func(t *testing.T) {
		srv, ep, cleanup := startTestServer(t,
			galasse.WithAutoStream(true),
			galasse.WithBufferSize(1),
			galasse.WithBackpressure(galasse.BackpressureDropNewest),
		)
		defer cleanup()

		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()

		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ep.String()+"/?stream=bp1", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		for srv.SubscriberCount("bp1") == 0 {
			time.Sleep(time.Millisecond)
		}
		for range 50 {
			_ = srv.Publish("bp1", csse.Event{Data: []byte("burst")})
		}
	})

	t.Run("disconnect slow subscriber", func(t *testing.T) {
		srv := galasse.NewServer(
			galasse.WithAutoStream(true),
			galasse.WithBufferSize(1),
			galasse.WithBackpressure(galasse.BackpressureDisconnect),
		)
		defer srv.Close()

		srv.CreateStream("slow")
		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan struct{})
		bw := &blockingResponseWriter{
			header:  make(http.Header),
			entered: entered,
			release: release,
		}
		req := httptest.NewRequest(http.MethodGet, "/?stream=slow", nil)
		go func() {
			defer close(done)
			srv.ServeHTTP(bw, req)
		}()

		for srv.SubscriberCount("slow") == 0 {
			time.Sleep(time.Millisecond)
		}
		_ = srv.Publish("slow", csse.Event{Data: []byte("e1")})
		<-entered
		_ = srv.Publish("slow", csse.Event{Data: []byte("e2")})
		_ = srv.Publish("slow", csse.Event{Data: []byte("e3")})

		if got := srv.SubscriberCount("slow"); got != 0 {
			t.Fatalf("SubscriberCount(slow) = %d, want 0 after disconnect backpressure", got)
		}
		close(release)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("disconnected subscriber handler did not exit")
		}
	})
}

type blockingResponseWriter struct {
	header  http.Header
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *blockingResponseWriter) Header() http.Header { return w.header }
func (w *blockingResponseWriter) WriteHeader(int)     {}
func (w *blockingResponseWriter) Flush()              {}
func (w *blockingResponseWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		close(w.entered)
		<-w.release
	})
	return len(p), nil
}

func TestHeartbeat(t *testing.T) {
	_, ep, cleanup := startTestServer(t,
		galasse.WithAutoStream(true),
		galasse.WithHeartbeat(20*time.Millisecond),
	)
	defer cleanup()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ep.String()+"/?stream=hb", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("ReadString() error = %v", err)
	}
	if line != ": ping\n" {
		t.Fatalf("heartbeat line = %q, want \": ping\\n\"", line)
	}
}

func TestHTTPValidationAuthorizerFiltersAndMetadata(t *testing.T) {
	var seenTrace string
	srv := galasse.NewServer(
		galasse.WithPath("/events"),
		galasse.WithFilters(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Filter", "applied")
				next.ServeHTTP(w, r)
			})
		}),
		galasse.WithAuthorizer(func(r *http.Request) error {
			seenTrace = server.GetTraceID(r.Context())
			switch r.Header.Get("Authorization") {
			case "Bearer ok":
				return nil
			case "Bearer forbidden":
				return httpStatusError{code: http.StatusForbidden, msg: "forbidden"}
			default:
				return errors.New("missing token")
			}
		}),
	)
	defer srv.Close()

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/other?stream=a", nil))
	if rec.Code != http.StatusNotFound || rec.Header().Get("X-Filter") != "applied" {
		t.Fatalf("wrong path = (%d, filter=%q), want (404, applied)", rec.Code, rec.Header().Get("X-Filter"))
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/events?stream=a", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("wrong method = %d, want 405", rec.Code)
	}

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/events?stream=a", nil)
	req.Header.Set("X-App-Trace-Id", "trace-sse-1")
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || seenTrace != "trace-sse-1" {
		t.Fatalf("unauth = (%d, trace=%q), want (401, trace-sse-1)", rec.Code, seenTrace)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/events?stream=a", nil)
	req.Header.Set("Authorization", "Bearer forbidden")
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("forbidden = %d, want 403", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/events", nil)
	req.Header.Set("Authorization", "Bearer ok")
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing stream = %d, want 400", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/events?stream=missing", nil)
	req.Header.Set("Authorization", "Bearer ok")
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown stream = %d, want 404", rec.Code)
	}

	_ = srv.Close()
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/events?stream=a", nil)
	req.Header.Set("Authorization", "Bearer ok")
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("stopping = %d, want 503", rec.Code)
	}
}

func TestCloseReleasesPreboundListener(t *testing.T) {
	srv := galasse.NewServer(galasse.WithAddress("127.0.0.1:0"))
	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	lis, err := net.Listen("tcp", ep.Host)
	if err != nil {
		t.Fatalf("port %s leaked after Close(): %v", ep.Host, err)
	}
	_ = lis.Close()
}

func TestGalaIntegration(t *testing.T) {
	srv := galasse.NewServer(
		galasse.WithAddress("127.0.0.1:0"),
		galasse.WithAutoStream(true),
	)

	app := gala.New(
		gala.WithName("sse-integration-test"),
		gala.WithServers(srv),
		gala.WithStopTimeout(2*time.Second),
	)

	runErr := make(chan error, 1)
	go func() { runErr <- app.Run() }()

	select {
	case <-srv.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Ready() under gala.App")
	}

	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ep.String()+"/?stream=app", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	for srv.SubscriberCount("app") == 0 {
		time.Sleep(time.Millisecond)
	}

	if err := srv.Publish("app", csse.Event{Data: []byte("ok")}); err != nil {
		t.Fatal(err)
	}
	ev, err := csse.NewReader(resp.Body).Next()
	if err != nil || string(ev.Data) != "ok" {
		t.Fatalf("got (%+v, %v), want data=ok", ev, err)
	}

	if err := app.Stop(); err != nil {
		t.Fatalf("app.Stop() = %v", err)
	}
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("app.Run() = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("app.Run() did not exit after app.Stop()")
	}
}
