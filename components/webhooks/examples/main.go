// Command examples demonstrates a local outbox with a 429 followed by a 204.
// Run go run ./examples -sqlite -provider=mq from the webhooks module.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/apus-run/gala/components/rdb"
	"github.com/apus-run/gala/components/webhooks"
)

// The demo never contacts an external endpoint. Use NewHTTPSender in a service.
type demoSender struct{}

func (demoSender) Send(_ context.Context, d *webhooks.Delivery) webhooks.Attempt {
	if d.Attempts == 0 {
		return webhooks.Attempt{StatusCode: 429, RetryAfter: time.Second}
	}
	return webhooks.Attempt{StatusCode: 204}
}

func main() {
	sqlite := flag.Bool("sqlite", false, "use a temporary SQLite database instead of memory")
	provider := flag.String("provider", "redis", "redis or mq (Redis Streams)")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := demo(ctx, *sqlite, *provider); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func demo(ctx context.Context, sqlite bool, kind string) (err error) {
	var path string
	if sqlite {
		dir, err := os.MkdirTemp("", "gala-outbox-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		path = filepath.Join(dir, "demo.db")
	}
	key := make([]byte, 32)
	rand.Read(key)
	s, closeStore, err := openStore(ctx, path, key, webhooks.StoreConfig{Ordered: true})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeStore()) }()

	server, err := miniredis.Run()
	if err != nil {
		return err
	}
	defer server.Close()
	cache, err := rdb.Connect(ctx, &rdb.Options{Addr: server.Addr(), ContextTimeoutEnabled: true, MaxRetries: -1})
	if err != nil {
		return err
	}
	defer cache.Close()
	p, err := newWakeup(cache, "invoices", kind)
	if err != nil {
		return err
	}
	engine, err := webhooks.NewEngine(s, demoSender{}, webhooks.EngineConfig{Provider: p.Provider})
	if err != nil {
		return err
	}
	stop, err := start(ctx, engine, p)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, stop()) }()

	ev := webhooks.Event{Tenant: "shop", ID: "paid-1", Type: "invoice.paid", Payload: []byte(`{"amount":10}`)}
	err = s.PutEndpoint(ctx, webhooks.Subscription{
		Tenant: ev.Tenant,
		Endpoint: webhooks.Endpoint{
			ID: "accounting", URL: "https://example.org/invoices", Scheme: webhooks.SchemeV2a,
		},
	})
	if err != nil {
		return err
	}
	if err := s.Transaction(ctx, func(tx context.Context) error { return s.Publish(tx, ev) }); err != nil {
		return err
	}
	ids, err := s.DeliveryIDs(ctx, ev.Key())
	if err != nil {
		return err
	}
	if len(ids) != 1 {
		return fmt.Errorf("expected one delivery, got %d", len(ids))
	}

	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			log, err := s.History(ctx, ev.Tenant, ids[0])
			if err != nil {
				return err
			}
			if len(log) == 0 || log[len(log)-1].Outcome.Action == webhooks.Retry {
				continue
			}
			for i, r := range log {
				fmt.Printf("%s attempt %d: HTTP %d\n", ev.ID, i+1, r.Attempt.StatusCode)
			}
			if log[len(log)-1].Outcome.Action != webhooks.Succeed {
				return errors.New("delivery failed")
			}
			return nil
		}
	}
}

// Drain the engine before closing the provider it uses.
func start(ctx context.Context, engine *webhooks.Engine, p wakeup) (func() error, error) {
	stop, err := p.start(ctx)
	if err != nil {
		return nil, err
	}
	run, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- engine.Run(run) }()
	return func() error {
		cancel()
		err := <-done
		if errors.Is(err, context.Canceled) {
			err = nil
		}
		return errors.Join(err, stop())
	}, nil
}
