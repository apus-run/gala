// Command receiver demonstrates in-process deduplication after signature verification.
// Entries last for this demo's lifetime. In production commit the marker and
// business changes in the same durable transaction.
package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"time"

	standard "github.com/standard-webhooks/standard-webhooks/libraries/go"

	"github.com/apus-run/gala/components/webhooks"
)

type inbox struct{ entries sync.Map }

type delivery struct {
	done      chan struct{}
	committed bool
}

func (q *inbox) Once(ctx context.Context, source, id string, fn func(context.Context) error) error {
	key := [2]string{source, id}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		current := &delivery{done: make(chan struct{})}
		actual, loaded := q.entries.LoadOrStore(key, current)
		if !loaded {
			defer func() {
				if !current.committed {
					q.entries.Delete(key)
				}
				close(current.done)
			}()
			err := fn(ctx)
			current.committed = err == nil
			return err
		}
		prior := actual.(*delivery)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-prior.done:
			if prior.committed {
				return nil
			}
		}
	}
}

func main() {
	// The sender and receiver share a generated key only for this demonstration.
	verifier, err := standard.NewWebhook(webhooks.GenerateSecret())
	if err != nil {
		panic(err)
	}
	handler := webhooks.NewReceiver(verifier, func(ctx context.Context, id string, body []byte) error {
		fmt.Println("processed", id)
		return nil
	}, webhooks.WithDeduper("billing/shop/accounting", &inbox{}))
	body := []byte(`{"amount":10}`)
	for range 2 {
		now := time.Now()
		sig, err := verifier.Sign("paid-1", now, body)
		if err != nil {
			panic(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/invoice", bytes.NewReader(body))
		r.Header.Set("webhook-id", "paid-1")
		r.Header.Set("webhook-timestamp", strconv.FormatInt(now.Unix(), 10))
		r.Header.Set("webhook-signature", sig)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, r)
		if response.Code != http.StatusNoContent {
			panic(response.Code)
		}
	}
}
