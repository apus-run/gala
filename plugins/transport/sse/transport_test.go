package sse

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	csse "github.com/apus-run/gala/components/sse"
)

func TestStreamLifetime(t *testing.T) {
	for _, tc := range []struct {
		name   string
		manual bool
		replay int
		retain bool
	}{
		{name: "manual stream", manual: true, retain: true},
		{name: "automatic stream without replay"},
		{name: "automatic stream with replay", replay: 1, retain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(WithAutoStream(true), WithReplay(tc.replay))
			t.Cleanup(func() { _ = srv.Close() })
			if tc.manual && !srv.CreateStream("events") {
				t.Fatal("CreateStream() failed")
			}
			st, sub := srv.subscribe("events", "")
			if st == nil || sub == nil {
				t.Fatal("failed to subscribe")
			}
			srv.unsubscribe("events", st, sub)
			if srv.StreamExists("events") != tc.retain {
				t.Fatalf("StreamExists() after disconnect = %t, want %t", srv.StreamExists("events"), tc.retain)
			}
			if got := srv.SubscriberCount("events"); got != 0 {
				t.Fatalf("SubscriberCount() = %d, want 0", got)
			}
		})
	}
}

func TestSubscribeDuringLastUnsubscribe(t *testing.T) {
	srv := NewServer(WithAutoStream(true))
	t.Cleanup(func() { _ = srv.Close() })
	for range 100 {
		oldStream, oldSub := srv.subscribe("events", "")
		disconnected := make(chan struct{})
		go func() {
			srv.unsubscribe("events", oldStream, oldSub)
			close(disconnected)
		}()
		newStream, newSub := srv.subscribe("events", "")
		<-disconnected
		if newStream == nil || newSub == nil || srv.SubscriberCount("events") != 1 {
			t.Fatal("replacement subscriber did not attach to a live stream")
		}
		if err := srv.Publish("events", csse.Event{ID: "still-live"}); err != nil {
			t.Fatal(err)
		}
		assertQueuedEvent(t, newSub, "still-live")
		srv.unsubscribe("events", newStream, newSub)
	}
}

func TestRemoveStreamDisconnectsOnlyItsSubscribers(t *testing.T) {
	srv := NewServer(WithAutoStream(true))
	t.Cleanup(func() { _ = srv.Close() })
	oldStream, oldSub := srv.subscribe("events", "")
	srv.RemoveStream("events")
	if _, ok := <-oldSub.ch; ok || srv.StreamExists("events") {
		t.Fatal("RemoveStream did not close and unregister the old stream")
	}
	if oldStream.publish(csse.Event{Data: []byte("late")}, time.Now()) {
		t.Fatal("removed stream accepted a publication")
	}
	oldStream.close()
	newStream, newSub := srv.subscribe("events", "")
	srv.unsubscribe("events", oldStream, oldSub)
	if newStream == oldStream || newSub == nil || srv.SubscriberCount("events") != 1 {
		t.Fatal("cleanup of old subscriber affected its replacement")
	}
	srv.RemoveStream("missing")
}

func TestPublicationPreservesLiveAndReplayQueuesOnInvalidEvent(t *testing.T) {
	srv := NewServer(WithReplay(4))
	t.Cleanup(func() { _ = srv.Close() })
	if srv.CreateStream("") || srv.SubscriberCount("missing") != 0 {
		t.Fatal("accepted an empty stream ID or counted subscribers on an unknown stream")
	}
	if err := srv.Publish("missing", csse.Event{}); !errors.Is(err, ErrStreamNotFound) {
		t.Fatalf("Publish on unknown stream = %v, want ErrStreamNotFound", err)
	}
	if !srv.CreateStream("events") {
		t.Fatal("CreateStream failed")
	}
	_, live := srv.subscribe("events", "")
	if err := srv.Publish("events", csse.Event{ID: "first"}); err != nil {
		t.Fatal(err)
	}
	assertQueuedEvent(t, live, "first")

	if err := srv.Publish("events", csse.Event{ID: "invalid\x00ID"}); !errors.Is(err, csse.ErrInvalidField) {
		t.Fatalf("Publish with invalid ID = %v, want ErrInvalidField", err)
	}
	if err := srv.PublishJSON("events", "invalid\nname", nil); !errors.Is(err, csse.ErrInvalidField) {
		t.Fatalf("PublishJSON with invalid event type = %v, want ErrInvalidField", err)
	}
	srv.Broadcast(csse.Event{ID: "invalid-broadcast", Type: "invalid\rname"})
	if err := srv.BroadcastJSON("invalid\nname", nil); !errors.Is(err, csse.ErrInvalidField) {
		t.Fatalf("BroadcastJSON with invalid event type = %v, want ErrInvalidField", err)
	}
	unsupported := make(chan struct{})
	if err := srv.PublishJSON("events", "json", unsupported); err == nil {
		t.Fatal("PublishJSON accepted a channel payload")
	}
	if err := srv.BroadcastJSON("json", unsupported); err == nil {
		t.Fatal("BroadcastJSON accepted a channel payload")
	}
	srv.Broadcast(csse.Event{ID: "last"})
	assertQueuedEvent(t, live, "last")
	_, replay := srv.subscribe("events", "first")
	assertQueuedEvent(t, replay, "last")
	if len(live.ch) != 0 || len(replay.ch) != 0 {
		t.Fatal("an unexpected event reached live delivery or replay")
	}

	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	srv.Broadcast(csse.Event{ID: "after-close"})
	if srv.CreateStream("after-close") {
		t.Fatal("CreateStream accepted a stream after Close")
	}
}

func assertQueuedEvent(t *testing.T, sub *subscriber, id string) {
	t.Helper()
	select {
	case event, ok := <-sub.ch:
		if !ok || event.event.ID != id {
			t.Fatalf("received (%+v, %t), want event %q", event.event, ok, id)
		}
	default:
		t.Fatalf("no event queued, want %q", id)
	}
}

func TestReplaySkipsExpiredAndRespectsSubscriberBuffer(t *testing.T) {
	st := newStream(NewOptions(WithReplay(3), WithBufferSize(1), WithEventTTL(time.Second)), false)
	now := time.Unix(1000, 0)
	st.publish(csse.Event{ID: "expired"}, now.Add(-2*time.Second))
	st.publish(csse.Event{ID: "first-live"}, now)
	st.publish(csse.Event{ID: "second-live"}, now)
	sub := st.subscribe("evicted-event", now)
	assertQueuedEvent(t, sub, "first-live")
	if len(sub.ch) != 0 {
		t.Fatal("replay exceeded the subscriber's single-event buffer")
	}
}

func TestBackpressureKeepsNewestQueuedEvent(t *testing.T) {
	st := newStream(NewOptions(WithBufferSize(1), WithBackpressure(BackpressureDropOldest)), false)
	now := time.Now()
	sub := st.subscribe("", now)
	st.publish(csse.Event{ID: "old"}, now)
	st.publish(csse.Event{ID: "new"}, now)
	assertQueuedEvent(t, sub, "new")
}

func TestSubscriptionErrorsAndCleanup(t *testing.T) {
	t.Run("failed response setup", func(t *testing.T) {
		srv := NewServer(WithAutoStream(true))
		t.Cleanup(func() { _ = srv.Close() })
		w := httptest.NewRecorder()
		// Expose only the ResponseWriter methods to disable streaming.
		srv.ServeHTTP(struct{ http.ResponseWriter }{w}, httptest.NewRequest(http.MethodGet, "/?stream=events", nil))
		if w.Code != http.StatusInternalServerError || srv.StreamExists("events") {
			t.Fatalf("failed setup returned status %d and left stream present=%t", w.Code, srv.StreamExists("events"))
		}
	})

	t.Run("stop during request setup", func(t *testing.T) {
		var srv *Server
		srv = NewServer(WithAutoStream(true), WithAuthorizer(func(*http.Request) error {
			return srv.Close()
		}))
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/?stream=events", nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", w.Code)
		}
	})

	t.Run("cancel live subscriptions", func(t *testing.T) {
		var srv *Server
		srv = NewServer(WithAutoStream(true), WithOnSubscribe(func(string, *http.Request) {
			srv.streamCancel()
		}))
		t.Cleanup(func() { _ = srv.Close() })
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/?stream=events", nil))
		if w.Code != http.StatusOK || srv.SubscriberCount("events") != 0 {
			t.Fatalf("canceled stream returned status %d with %d subscribers", w.Code, srv.SubscriberCount("events"))
		}
	})

	t.Run("client disconnects", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		srv := NewServer(WithAutoStream(true), WithOnSubscribe(func(string, *http.Request) { cancel() }))
		t.Cleanup(func() { _ = srv.Close() })
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/?stream=events", nil))
		if w.Code != http.StatusOK || srv.StreamExists("events") {
			t.Fatalf("disconnected request returned status %d and left stream present=%t", w.Code, srv.StreamExists("events"))
		}
	})
}

type streamTestWriter struct {
	*httptest.ResponseRecorder
	write     func([]byte) (int, error)
	deadlines []time.Time
}

func (w *streamTestWriter) SetWriteDeadline(deadline time.Time) error {
	w.deadlines = append(w.deadlines, deadline)
	return nil
}

func (w *streamTestWriter) Write(p []byte) (int, error) { return w.write(p) }

func TestHeartbeatWriteFailureDetachesSubscriber(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(WithAutoStream(true), WithHeartbeat(time.Second))
		t.Cleanup(func() { _ = srv.Close() })
		w := &streamTestWriter{ResponseRecorder: httptest.NewRecorder(), write: func(frame []byte) (int, error) {
			if got := string(frame); got != ": ping\n\n" {
				t.Errorf("frame = %q, want heartbeat", got)
			}
			return 0, io.ErrClosedPipe
		}}
		srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/?stream=events", nil))
		if srv.StreamExists("events") {
			t.Fatal("heartbeat write failure left an idle auto stream")
		}
	})
}

func TestDeliverySkipsExpiredEventsAndAppliesWriteDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var srv *Server
		srv = NewServer(WithAutoStream(true), WithEventTTL(time.Second), WithSendTimeout(time.Second),
			WithOnSubscribe(func(id string, _ *http.Request) {
				if err := srv.Publish(id, csse.Event{Data: []byte("expired")}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(2 * time.Second)
				if err := srv.Publish(id, csse.Event{Data: []byte("current")}); err != nil {
					t.Fatal(err)
				}
			}))
		t.Cleanup(func() { _ = srv.Close() })
		var wrote time.Time
		w := &streamTestWriter{ResponseRecorder: httptest.NewRecorder(), write: func(frame []byte) (int, error) {
			wrote = time.Now()
			if got := string(frame); got != "data: current\n\n" {
				t.Errorf("frame = %q, want only the current event", got)
			}
			return 0, io.ErrClosedPipe
		}}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		srv.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/?stream=events", nil))
		if len(w.deadlines) != 3 || !w.deadlines[0].IsZero() || !w.deadlines[2].IsZero() ||
			!w.deadlines[1].Equal(wrote.Add(time.Second)) {
			t.Fatalf("write deadlines = %v, want cleared initial deadline and 1s deadline around write", w.deadlines)
		}
		if srv.StreamExists("events") {
			t.Fatal("event write failure left an idle auto stream")
		}
	})
}
