package bdb

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/uptrace/bun"
)

type provider struct {
	master   *node
	replicas []*node
	rr       atomic.Uint64

	expiredOnce sync.Once
	expired     *bun.DB
}

// NewDB opens and pings every configured node. The returned provider owns the pools.
func NewDB(ctx context.Context, drv Driver, dsn string, opts ...OpenOption) (Provider, error) {
	ctx = nonNilContext(ctx)
	if drv == nil {
		return nil, errors.New("bdb: driver is required")
	}
	if dsn == "" {
		return nil, errors.New("bdb: master DSN is required")
	}

	cfg := newOpenOptions(opts)
	p := &provider{}
	master, err := p.openNode(ctx, drv, dsn, "master", cfg)
	if err != nil {
		return nil, fmt.Errorf("bdb: open master: %w", err)
	}
	p.master = master
	for i, replicaDSN := range cfg.replicaDSNs {
		role := fmt.Sprintf("replica-%d", i)
		replica, err := p.openNode(ctx, drv, replicaDSN, role, cfg)
		if err != nil {
			_ = p.Close()
			return nil, fmt.Errorf("bdb: open %s: %w", role, err)
		}
		p.replicas = append(p.replicas, replica)
	}
	return p, nil
}

func (p *provider) DB(ctx context.Context, opts ...Option) bun.IDB {
	db, _ := p.session(ctx, opts)
	return db
}

func (p *provider) SQL(ctx context.Context, opts ...Option) DBTX {
	_, executor := p.session(ctx, opts)
	return executor
}

func (p *provider) session(ctx context.Context, opts []Option) (bun.IDB, DBTX) {
	if tx := p.findTx(ctx); tx != nil {
		if tx.isEnded() {
			p.expiredOnce.Do(func() {
				p.expired = expiredDB(p.master.db.Dialect())
			})
			return p.expired, p.expired.DB
		}
		return tx.bunTx, tx.bunTx.Tx
	}
	n := p.route(ctx, opts)
	return n.db, n.db.DB
}

// Unwrap returns the root Bun handle for migrations and pool diagnostics.
// Its embedded DB is the primary *sql.DB. Both bypass transaction routing.
func Unwrap(p Provider) (*bun.DB, bool) {
	db, ok := p.(*provider)
	if !ok || db == nil {
		return nil, false
	}
	return db.master.db, true
}

// Ping checks the primary and all replicas of a provider created by NewDB.
func Ping(ctx context.Context, p Provider) error {
	db, ok := p.(*provider)
	if !ok || db == nil {
		return errors.New("bdb: Ping requires a provider from NewDB")
	}
	errs := []error{db.master.ping(ctx)}
	for _, replica := range db.replicas {
		errs = append(errs, replica.ping(ctx))
	}
	return errors.Join(errs...)
}

func (p *provider) Close() error {
	errs := []error{p.master.db.Close()}
	// If no scope expired before Close, reuse the already closed handle so
	// later lookups cannot start a new database/sql connection opener.
	p.expiredOnce.Do(func() { p.expired = p.master.db })
	if p.expired != p.master.db {
		errs = append(errs, p.expired.Close())
	}
	for _, replica := range p.replicas {
		errs = append(errs, replica.db.Close())
	}
	return errors.Join(errs...)
}
