package main

import (
	"context"

	"github.com/glebarez/sqlite"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/webhooks"
	whdb "github.com/apus-run/gala/components/webhooks/provider/db"
	"github.com/apus-run/gala/components/webhooks/provider/memory"
	"github.com/apus-run/gala/pkg/crypt"
)

// The application only needs publication, delivery and receipt lookup.
type outbox interface {
	webhooks.Publisher
	webhooks.PublishNotifier
	webhooks.Store
	PutEndpoint(context.Context, webhooks.Subscription) error
	SetEnabled(context.Context, string, string, bool) error
	DeliveryIDs(context.Context, webhooks.EventKey) ([]string, error)
	History(context.Context, string, string) ([]webhooks.AttemptRecord, error)
	Transaction(context.Context, func(context.Context) error) error
}

// SQLite needs the same master key on every reopen. Use a key from trusted
// configuration for a long-lived database. The demo only uses temporary files.
func openStore(ctx context.Context, path string, key []byte, cfg webhooks.StoreConfig) (outbox, func() error, error) {
	if path == "" {
		return memory.New(cfg), func() error { return nil }, nil
	}
	keys, err := crypt.New(key)
	if err != nil {
		return nil, nil, err
	}
	// Acquire the write lock at BEGIN so Gala DB can retry within ctx's deadline.
	dsn := path + "?_txlock=immediate&_pragma=busy_timeout(0)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)"
	p, err := db.NewDB(sqlite.Open(dsn))
	if err != nil {
		return nil, nil, err
	}
	s, err := whdb.New(ctx, p, keys, cfg)
	if err == nil {
		err = s.Migrate(ctx)
	}
	if err != nil {
		p.Close()
		return nil, nil, err
	}
	return s, p.Close, nil
}
