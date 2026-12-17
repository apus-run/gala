//go:build webhookintegration

package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	standard "github.com/standard-webhooks/standard-webhooks/libraries/go"

	w "github.com/apus-run/gala/components/webhooks"
	whdb "github.com/apus-run/gala/components/webhooks/provider/db"
)

type observedStore struct {
	outbox
	initial chan struct{}
	commits chan w.Action
	once    sync.Once
}

func (s *observedStore) ClaimDue(ctx context.Context, r w.ClaimRequest) ([]*w.Delivery, error) {
	ds, err := s.outbox.ClaimDue(ctx, r)
	s.once.Do(func() { close(s.initial) })
	return ds, err
}

func (s *observedStore) Complete(ctx context.Context, d *w.Delivery, a w.Attempt, out w.Outcome) error {
	if err := s.outbox.Complete(ctx, d, a, out); err != nil {
		return err
	}
	select {
	case s.commits <- out.Action:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func receiver(t *testing.T, secret, raw []byte) http.HandlerFunc {
	t.Helper()
	var mu sync.Mutex
	var count int
	var last string
	return func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		count++
		body, err := io.ReadAll(r.Body)
		ts := r.Header.Get("webhook-timestamp")
		sig := r.Header.Get("webhook-signature")
		h := hmac.New(sha256.New, secret)
		h.Write([]byte("paid-1." + ts + "."))
		h.Write(body)
		if err != nil || !bytes.Equal(body, raw) || r.Header.Get("webhook-id") != "paid-1" || sig != "v1,"+base64.StdEncoding.EncodeToString(h.Sum(nil)) || sig == last {
			t.Error("body or re-signing mismatch")
		}
		last = sig
		if count == 1 {
			rw.Header().Set("Retry-After", "1")
			rw.WriteHeader(429)
			return
		}
		rw.WriteHeader(204)
	}
}

func TestRealPipeline(t *testing.T) {
	for _, backend := range []string{"redis", "mq"} {
		t.Run(backend, func(t *testing.T) {
			provider := testWakeup(t, backend)
			path := filepath.Join(t.TempDir(), "pipeline.sqlite")
			key := bytes.Repeat([]byte{1}, 32)
			open := func() (outbox, func() error) {
				store, closeStore, err := openStore(t.Context(), path, key, w.StoreConfig{Ordered: true})
				check(t, err)
				return store, closeStore
			}
			store, closeStore := open()
			s := &observedStore{outbox: store, initial: make(chan struct{}), commits: make(chan w.Action, 2)}
			closeStore = sync.OnceValue(closeStore)
			defer closeStore()
			secret := bytes.Repeat([]byte{42}, 32)
			raw := []byte("{ \"amount\" : 10 }\n")
			sender, url := w.LocalTLSSender(t, receiver(t, secret, raw))
			check(t, s.PutEndpoint(t.Context(), w.Subscription{
				Tenant: "a",
				Endpoint: w.Endpoint{
					ID: "ep", URL: url, Scheme: w.SchemeV1,
					Secrets: []w.Secret{w.NewSecret("whsec_" + base64.StdEncoding.EncodeToString(secret))},
				},
			}))
			// A periodic sweep must not hide a missing wake-up from the provider.
			e, err := w.NewEngine(s, sender, w.EngineConfig{
				Provider:     provider.Provider,
				PollInterval: time.Hour,
				OnError:      func(err error) { t.Error(err) },
			})
			check(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			stop, err := start(ctx, e, provider)
			check(t, err)
			stop = sync.OnceValue(stop)
			defer stop()
			select {
			case <-s.initial:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			ev := w.Event{Tenant: "a", ID: "paid-1", Type: "invoice.paid", Payload: raw}
			check(t, s.Transaction(ctx, func(tx context.Context) error { return s.Publish(tx, ev) }))
			for _, want := range []w.Action{w.Retry, w.Succeed} {
				select {
				case action := <-s.commits:
					if action != want {
						t.Fatalf("got %v, want %v", action, want)
					}
				case <-ctx.Done():
					t.Fatalf("no notification before timeout for %d", want)
				}
			}
			check(t, stop())
			check(t, closeStore())
			reopened, closeReopened := open()
			defer closeReopened()
			check(t, reopened.Publish(t.Context(), ev))
			ids, err := reopened.DeliveryIDs(t.Context(), ev.Key())
			check(t, err)
			if len(ids) != 1 {
				t.Fatal(ids)
			}
			logs, err := reopened.History(t.Context(), "a", ids[0])
			check(t, err)
			if len(logs) != 2 || logs[0].Attempt.StatusCode != 429 || logs[0].Attempt.RetryAfter != time.Second || logs[1].Attempt.StatusCode != 204 {
				t.Fatalf("persisted attempts %+v", logs)
			}
			rows, err := reopened.ClaimDue(t.Context(), w.ClaimRequest{Limit: 1, Lease: time.Minute})
			check(t, err)
			if len(rows) != 0 {
				t.Fatal("completed delivery claimed again")
			}
		})
	}
}

// Exercise the same signed bytes through a real TLS exchange, tenant-scoped
// replay and a transactional inbox. The receiver still uses the previous key.
func TestSignedReplay(t *testing.T) {
	for _, kind := range []string{"sqlite", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			var store *whdb.Store
			if kind == "postgres" {
				store, _ = postgresFixture(t)(w.StoreConfig{})
			} else {
				s, closeStore, err := openStore(ctx, filepath.Join(t.TempDir(), "demo.db"), bytes.Repeat([]byte{9}, 32), w.StoreConfig{})
				check(t, err)
				defer closeStore()
				store = s.(*whdb.Store)
			}
			secret := w.GenerateSecret()
			wh, err := standard.NewWebhook(secret)
			check(t, err)
			raw := []byte("{ \"amount\" : 10 }\n")
			var calls atomic.Int32
			handler := w.NewReceiver(wh, func(tx context.Context, id string, body []byte) error {
				if id != "invoice" || !bytes.Equal(body, raw) {
					return errors.New("wrong signed event")
				}
				calls.Add(1)
				return store.Publish(tx, w.Event{Tenant: "internal", ID: "processed", Type: "ledger.updated", Payload: body})
			}, w.WithDeduper("billing/shop/accounting", store))
			sender, url := w.LocalTLSSender(t, handler.ServeHTTP)
			defer sender.CloseIdleConnections()
			admin := store.Tenant("shop")
			ep, err := admin.CreateEndpoint(ctx, whdb.Endpoint{URL: url, Secrets: []w.Secret{w.NewSecret(secret)}})
			check(t, err)
			_, err = admin.RotateSecret(ctx, ep.ID, time.Hour)
			check(t, err)
			ev := w.Event{Tenant: "shop", ID: "invoice", Type: "invoice.paid", Payload: raw}
			check(t, store.Publish(ctx, ev))
			engine, err := w.NewEngine(store, sender, w.EngineConfig{})
			check(t, err)
			check(t, engine.RunOnce(ctx))
			ids, err := store.DeliveryIDs(ctx, ev.Key())
			check(t, err)
			if len(ids) != 1 {
				t.Fatal(ids)
			}
			check(t, admin.Replay(ctx, ids[0]))
			check(t, engine.RunOnce(ctx))
			history, err := admin.Attempts(ctx, ids[0])
			check(t, err)
			if len(history) != 2 || history[0].Attempt.StatusCode != 204 || history[1].Attempt.StatusCode != 204 || calls.Load() != 1 {
				t.Fatal("signed replay", history, calls.Load())
			}
			_, err = store.DeliveryIDs(ctx, w.EventKey{Tenant: "internal", ID: "processed"})
			check(t, err)
		})
	}
}

func TestReceiverRequiresCommittedInbox(t *testing.T) {
	for _, kind := range []string{"sqlite", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t, w.StoreConfig{}, kind)
			s := f.store.(*whdb.Store)
			key, err := standard.NewWebhook(w.GenerateSecret())
			check(t, err)
			ev := event("a", "effect")
			calls := 0
			h := w.NewReceiver(key, func(ctx context.Context, _ string, _ []byte) error {
				calls++
				return s.Publish(ctx, ev)
			}, w.WithDeduper("billing/shop", s))
			send := func(ctx context.Context) int {
				now := time.Now()
				sig, err := key.Sign("msg", now, ev.Payload)
				check(t, err)
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/event", bytes.NewReader(ev.Payload))
				r.Header.Set("webhook-id", "msg")
				r.Header.Set("webhook-timestamp", strconv.FormatInt(now.Unix(), 10))
				r.Header.Set("webhook-signature", sig)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, r)
				return rec.Code
			}
			abort := errors.New("outer rollback")
			err = s.Transaction(f.ctx, func(tx context.Context) error {
				if got := send(tx); got != 500 || calls != 0 {
					t.Fatalf("premature receipt: status=%d calls=%d", got, calls)
				}
				if err := s.Once(tx, "billing/shop", "msg", func(inner context.Context) error { return s.Publish(inner, ev) }); err != nil {
					return err
				}
				return abort
			})
			if !errors.Is(err, abort) {
				t.Fatal(err)
			}
			if _, err := s.DeliveryIDs(f.ctx, ev.Key()); !errors.Is(err, w.ErrNotFound) {
				t.Fatal("rolled back effect persisted", err)
			}
			if send(f.ctx) != 204 || send(f.ctx) != 204 || calls != 1 {
				t.Fatal("retry or dedup failed", calls)
			}
		})
	}
}

func TestInvalidResponseUsesRetryBudget(t *testing.T) {
	sender, url := w.LocalTLSSender(t, func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(600) })
	f := newFixture(t, w.StoreConfig{Ordered: true}, "memory")
	f.advance(time.Now().Sub(f.now()))
	check(t, f.store.PutEndpoint(f.ctx, w.Subscription{Tenant: "a", Endpoint: w.Endpoint{ID: "ep-a", URL: url, Scheme: w.SchemeV1, Secrets: []w.Secret{w.NewSecret(w.GenerateSecret())}}}))
	id := f.publish(event("a", "head"))
	next := f.publish(event("a", "next"))
	e, err := w.NewEngine(f.store, sender, w.EngineConfig{Backoff: w.Schedule{0}})
	check(t, err)
	for range 3 {
		check(t, e.RunOnce(f.ctx))
	}
	log, err := f.store.History(f.ctx, "a", id)
	check(t, err)
	if len(log) != 2 || log[0].Attempt.Failure != w.FailureNetwork || log[0].Outcome.Action != w.Retry || log[1].Outcome.Action != w.Exhaust {
		t.Fatal(log)
	}
	log, err = f.store.History(f.ctx, "a", next)
	if err != nil || len(log) != 1 {
		t.Fatal("ordered successor blocked", log, err)
	}
}
