// Package db persists the webhook outbox in PostgreSQL or SQLite through a Gala DB provider.
package db

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/webhooks"
	"github.com/apus-run/gala/components/webhooks/internal/queue"
	"github.com/apus-run/gala/pkg/crypt"
	"github.com/apus-run/gala/pkg/lang/value"
	"github.com/apus-run/gala/pkg/sqljson"
)

var (
	_ webhooks.Publisher       = (*Store)(nil)
	_ webhooks.Store           = (*Store)(nil)
	_ webhooks.PublishNotifier = (*Store)(nil)
	_ webhooks.Deduper         = (*Store)(nil)
)

// Store shares the application's database and is safe for concurrent use.
type Store struct {
	db     db.Provider
	cfg    webhooks.StoreConfig
	keys   *crypt.Encrypter
	mu     sync.Mutex
	notify func([]string)
}

// New borrows the application's PostgreSQL or SQLite provider without modifying its schema.
// Call [Store.Migrate] separately when installing or upgrading the queue.
// The caller owns the connection pool and the master key.
func New(ctx context.Context, p db.Provider, keys *crypt.Encrypter, cfg webhooks.StoreConfig) (*Store, error) {
	if value.IsNil(p) || keys == nil {
		return nil, errors.New("db: provider and encryption key required")
	}
	session := p.DB(ctx)
	if session.Error != nil {
		return nil, session.Error
	}
	dialect := session.Dialector.Name()
	if dialect != "sqlite" && dialect != "postgres" {
		return nil, errors.New("db: webhook outbox requires SQLite or PostgreSQL")
	}
	if cfg.Now == nil && dialect == "sqlite" {
		cfg.Now = time.Now
	}
	derived, err := keys.Derive("webhooks/" + dialect + "/v1")
	if err != nil {
		return nil, err
	}
	return &Store{db: p, keys: derived, cfg: cfg}, nil
}

// Use a common wall clock across PostgreSQL workers. Transaction-start time
// can be stale after waiting for locks. Tests may supply a deterministic clock.
func (s *Store) now(tx *gorm.DB) (time.Time, error) {
	if s.cfg.Now != nil {
		return s.cfg.Now(), nil
	}
	var now time.Time
	err := tx.Raw("SELECT clock_timestamp()").Row().Scan(&now)
	return now, err
}

// SQLite already holds the writer lock. On PostgreSQL all writers that
// change endpoint state lock the endpoint before any of its deliveries.
func lockRow(tx *gorm.DB) *gorm.DB {
	if tx.Dialector.Name() == "postgres" {
		return tx.Clauses(clause.Locking{Strength: "NO KEY UPDATE"})
	}
	return tx
}

// OnPublish registers a local post-commit notification.
func (s *Store) OnPublish(fn func([]string)) {
	s.mu.Lock()
	s.notify = fn
	s.mu.Unlock()
}

// Transaction runs fn through the same Gala provider as the business tables.
// Publish also joins a transaction started directly by the provider.
func (s *Store) Transaction(ctx context.Context, fn func(context.Context) error) error {
	return s.db.TX(ctx, fn, db.WithMaster())
}

// Claims and receipts have to commit before returning to the worker.
// A nested TX is only a savepoint. Starting another connection instead can
// deadlock against the caller's SQLite writer lock.
func (s *Store) requireIndependent(ctx context.Context) error {
	session := s.db.DB(ctx, db.WithMaster())
	if session.Error != nil {
		return session.Error
	}
	if _, nested := session.Statement.ConnPool.(gorm.TxCommitter); nested {
		return webhooks.ErrInTransaction
	}
	return nil
}

func (s *Store) workerTX(ctx context.Context, fn func(*gorm.DB) error) error {
	if err := s.requireIndependent(ctx); err != nil {
		return err
	}
	return s.Transaction(ctx, func(txCtx context.Context) error {
		tx := s.db.DB(txCtx)
		if tx.Dialector.Name() == "postgres" {
			// The eligibility check after SKIP LOCKED must see sibling leases
			// committed since the first snapshot. Only change this worker TX.
			if err := tx.Exec("SET TRANSACTION ISOLATION LEVEL READ COMMITTED").Error; err != nil {
				return err
			}
		}
		return fn(tx)
	})
}

// This private representation is never stored or logged in cleartext.
type credential struct {
	Value     string
	ExpiresAt time.Time
}
type credentials struct {
	URL    string
	Scheme webhooks.SignatureScheme
	Keys   []credential
}

func aad(tenant, id string) []byte { return []byte(fmt.Sprintf("%d:%s%s", len(tenant), tenant, id)) }

func (s *Store) endpoint(tenant, id, encrypted string) (webhooks.Endpoint, bool, error) {
	raw, previous, err := s.keys.DecryptStringWithAAD(encrypted, aad(tenant, id))
	var c credentials
	if err != nil || json.Unmarshal([]byte(raw), &c) != nil {
		return webhooks.Endpoint{}, false, errors.New("db: cannot decrypt endpoint")
	}
	ep := webhooks.Endpoint{ID: id, URL: c.URL, Scheme: c.Scheme}
	for _, k := range c.Keys {
		secret := webhooks.NewSecret(k.Value)
		secret.ExpiresAt = k.ExpiresAt
		ep.Secrets = append(ep.Secrets, secret)
	}
	return ep, previous, nil
}

func (s *Store) encodeEndpoint(sub webhooks.Subscription) (endpointRow, error) {
	if err := sub.Validate(); err != nil {
		return endpointRow{}, err
	}
	ep := sub.Endpoint
	c := credentials{URL: ep.URL, Scheme: ep.Scheme}
	for _, key := range ep.Secrets {
		c.Keys = append(c.Keys, credential{key.Value(), key.ExpiresAt})
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return endpointRow{}, webhooks.ErrInvalidSubscription
	}
	return endpointRow{
		ID: ep.ID, Tenant: sub.Tenant, Types: sub.Types, FailureLimit: sub.FailureLimit, FailureAge: sub.FailureAge,
		Credentials: s.keys.EncryptStringWithAAD(string(raw), aad(sub.Tenant, ep.ID)),
	}, nil
}

// PutEndpoint preserves health and detaches in-flight attempts only when
// the subscription changes. Re-encryption can occur without a configuration change.
func (s *Store) PutEndpoint(ctx context.Context, sub webhooks.Subscription) error {
	return s.putEndpoint(ctx, sub, "")
}

// A nonempty initial status requests creation only. PutEndpoint also accepts
// updates, including two concurrent attempts to install the same subscription.
func (s *Store) putEndpoint(ctx context.Context, sub webhooks.Subscription, initial EndpointStatus) error {
	row, err := s.encodeEndpoint(sub)
	if err != nil {
		return err
	}
	err = s.Transaction(ctx, func(ctx context.Context) error {
		tx := s.db.DB(ctx)
		now, err := s.now(tx)
		if err != nil {
			return err
		}
		row.CreatedNS = now.UnixNano()
		if initial != "" {
			row.Disabled, row.Paused = initial == EndpointDisabled, initial == EndpointPaused
			return tx.Create(&row).Error
		}
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
		if res.Error != nil || res.RowsAffected != 0 {
			return res.Error
		}
		var old endpointRow
		if err := changed(lockRow(tx).Where("id = ? AND tenant = ?", row.ID, row.Tenant).Find(&old), webhooks.ErrNotFound); err != nil {
			return err
		}
		current, previous, err := s.endpoint(old.Tenant, old.ID, old.Credentials)
		if err == nil && queue.SameSubscription(old.subscription(current), sub) {
			if !previous {
				return nil
			}
			// Master key rotation does not invalidate in-flight responses.
			return tx.Model(&old).Update("credentials", row.Credentials).Error
		}
		return old.update(tx, &row, old.status())
	})
	return subscriptionError(err)
}

func subscriptionError(err error) error {
	if _, ok := errors.AsType[*sqljson.Error](err); ok {
		return webhooks.ErrInvalidSubscription
	}
	return err
}

// Apply routing and status changes in a single update under the endpoint
// lock. Only a real change detaches attempts using the old configuration.
func (row *endpointRow) update(tx *gorm.DB, config *endpointRow, status EndpointStatus) error {
	var fields []string
	var next endpointRow
	if config != nil {
		next = *config
		fields = append(fields, "credentials", "types", "failure_limit", "failure_age")
	}
	if row.status() != status {
		health := row.health()
		health.SetEnabled(status != EndpointDisabled)
		next.Disabled, next.Paused = health.Disabled, status == EndpointPaused
		next.Failures, next.FirstFailure = health.Failures, nanos(health.FirstFailure)
		fields = append(fields, "disabled", "paused", "failures", "first_failure")
	}
	if len(fields) == 0 {
		return nil
	}
	if err := tx.Model(row).Select(fields).Updates(&next).Error; err != nil {
		return err
	}
	return tx.Model(&deliveryRow{}).Where("endpoint_id = ? AND NOT done AND NOT stale AND expiry > 0", row.ID).Update("stale", true).Error
}

// SetEnabled suspends or resumes delivery without erasing pending work.
func (s *Store) SetEnabled(ctx context.Context, tenant, id string, enabled bool) error {
	return s.Transaction(ctx, func(ctx context.Context) error {
		tx := s.db.DB(ctx)
		var ep endpointRow
		result := lockRow(tx).Omit("credentials", "types").Where("tenant = ? AND id = ?", tenant, id).Find(&ep)
		if err := changed(result, webhooks.ErrNotFound); err != nil {
			return err
		}
		if enabled {
			return ep.update(tx, nil, EndpointActive)
		}
		return ep.update(tx, nil, EndpointDisabled)
	})
}

func changed(result *gorm.DB, missing error) error {
	if result.Error == nil && result.RowsAffected == 0 {
		return missing
	}
	return result.Error
}
