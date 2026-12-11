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
			st, sub, _ := srv.subscribe("events", "")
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
		oldStream, oldSub, _ := srv.subscribe("events", "")
		disconnected := make(chan struct{})
		go func() {
			srv.unsubscribe("events", oldStream, oldSub)
			close(disconnected)
		}()
		newStream, newSub, _ := srv.subscribe("events", "")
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
	oldStream, oldSub, _ := srv.subscribe("events", "")
	srv.RemoveStream("events")
	if _, ok := <-oldSub.ch; ok || srv.StreamExists("events") {
		t.Fatal("RemoveStream did not close and unregister the old stream")
	}
	if oldStream.publish(csse.Event{Data: []byte("late")}, time.Now()) {
		t.Fatal("removed stream accepted a publication")
	}
	oldStream.close()
	newStream, newSub, _ := srv.subscribe("events", "")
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
	_, live, _ := srv.subscribe("events", "")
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
	_, replay, _ := srv.subscribe("events", "first")
	if len(replay.replay) != 1 || replay.replay[0].event.ID != "last" {
		t.Fatalf("replayed events = %+v, want last", replay.replay)
	}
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

func TestReplayLeavesRoomForLiveEvents(t *testing.T) {
	st := newStream(NewOptions(WithReplay(3), WithBufferSize(1), WithEventTTL(time.Second)), false)
	now := time.Unix(1000, 0)
	st.publish(csse.Event{ID: "expired"}, now.Add(-2*time.Second))
	st.publish(csse.Event{ID: "first-live"}, now)
	st.publish(csse.Event{ID: "second-live"}, now)
	sub, err := st.subscribe("expired", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(sub.replay) != 2 || sub.replay[0].event.ID != "first-live" || sub.replay[1].event.ID != "second-live" {
		t.Fatalf("replay snapshot = %+v, want both unexpired events", sub.replay)
	}
	st.publish(csse.Event{ID: "new-live"}, now)
	assertQueuedEvent(t, sub, "new-live")
}

func TestReplayDisconnectsSlowSubscribersAndResumesWithoutGap(t *testing.T) {
	srv := NewServer(WithReplay(4), WithBufferSize(1))
	defer srv.Close()
	srv.CreateStream("news")
	_, sub, err := srv.subscribe("news", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Publish("news", csse.Event{ID: "first"}); err != nil {
		t.Fatal(err)
	}
	assertQueuedEvent(t, sub, "first")
	for _, id := range []string{"second", "third"} {
		if err := srv.Publish("news", csse.Event{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-sub.done:
	default:
		t.Fatal("overflow with replay enabled should disconnect the subscriber")
	}
	_, resumed, err := srv.subscribe("news", "first")
	if err != nil || len(resumed.replay) != 2 || resumed.replay[0].event.ID != "second" || resumed.replay[1].event.ID != "third" {
		t.Fatalf("resumed subscription = %+v, error = %v", resumed, err)
	}
}

func TestReplayRequiresResyncForUnavailableCursor(t *testing.T) {
	srv := NewServer(WithReplay(1))
	defer srv.Close()
	srv.CreateStream("news")
	if err := srv.Publish("news", csse.Event{Data: []byte("message")}); err != nil {
		t.Fatal(err)
	}
	old := srv.streams["news"].history[0].event.ID
	srv.RemoveStream("news")
	srv.CreateStream("news")
	if err := srv.Publish("news", csse.Event{Data: []byte("new message")}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/?stream=news", nil)
	req.Header.Set("Last-Event-ID", old)
	resp := httptest.NewRecorder()
	srv.ServeHTTP(resp, req)
	if resp.Code != http.StatusConflict || srv.SubscriberCount("news") != 0 {
		t.Fatalf("unavailable cursor returned %d or left a subscriber", resp.Code)
	}
}

func TestReplayRequiresResyncWhenEventsAfterCursorExpired(t *testing.T) {
	st := newStream(NewOptions(WithReplay(4), WithEventTTL(time.Second)), false)
	now := time.Unix(1000, 0)
	st.publish(csse.Event{ID: "anchor"}, now.Add(-3*time.Second))
	st.publish(csse.Event{ID: "expired"}, now.Add(-2*time.Second))
	st.publish(csse.Event{ID: "recent"}, now)
	if _, err := st.subscribe("anchor", now); !errors.Is(err, ErrReplayUnavailable) {
		t.Fatalf("resume across expired event = %v, want resync", err)
	}
}

func TestAutoStreamLimitsAndIdleExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(WithAutoStream(true), WithReplay(4), WithAutoStreamLimits(1, time.Minute), WithMaxSubscribers(1))
		defer srv.Close()
		st, sub, _ := srv.subscribe("first", "")
		if st == nil || sub == nil {
			t.Fatal("first subscriber was not admitted")
		}
		busy := httptest.NewRecorder()
		srv.ServeHTTP(busy, httptest.NewRequest(http.MethodGet, "/?stream=first", nil))
		if busy.Code != http.StatusServiceUnavailable {
			t.Fatalf("subscription at capacity returned %d", busy.Code)
		}
		srv.unsubscribe("first", st, sub)
		if _, next, _ := srv.subscribe("second", ""); next != nil {
			t.Fatal("idle replay stream did not count against the stream limit")
		}
		time.Sleep(30 * time.Second)
		reconnected, active, _ := srv.subscribe("first", "")
		if reconnected != st || active == nil {
			t.Fatal("reconnect did not retain the replay stream")
		}
		srv.unsubscribe("first", st, active)
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if !srv.StreamExists("first") {
			t.Fatal("original idle timer evicted the reconnected stream")
		}
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if srv.StreamExists("first") {
			t.Fatal("idle stream still exists after its retention period")
		}
		if _, next, _ := srv.subscribe("second", ""); next == nil {
			t.Fatal("expired stream did not release capacity")
		}
	})
}

func TestBackpressureKeepsNewestQueuedEvent(t *testing.T) {
	st := newStream(NewOptions(WithBufferSize(1), WithBackpressure(BackpressureDropOldest)), false)
	now := time.Now()
	sub, _ := st.subscribe("", now)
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
