package db

import (
	"cmp"
	"context"
	"strings"
	"time"
	"uuid"

	"gorm.io/gorm"

	"github.com/apus-run/gala/components/db"
	w "github.com/apus-run/gala/components/webhooks"
	"github.com/apus-run/gala/components/webhooks/internal/queue"
)

// EndpointStatus controls matching and delivery independently.
type EndpointStatus string

const (
	EndpointActive   EndpointStatus = "active"
	EndpointPaused   EndpointStatus = "paused"   // Accept new events, hold dispatch.
	EndpointDisabled EndpointStatus = "disabled" // Stop both matching and dispatch.
)

func (status EndpointStatus) valid() bool {
	return status == EndpointActive || status == EndpointPaused || status == EndpointDisabled
}

func (r endpointRow) status() EndpointStatus {
	if r.Disabled {
		return EndpointDisabled
	}
	if r.Paused {
		return EndpointPaused
	}
	return EndpointActive
}

// Endpoint is the tenant administration view. Lists omit signing keys.
type Endpoint struct {
	w.Endpoint
	EventTypes   []string
	Status       EndpointStatus
	FailureLimit int
	FailureAge   time.Duration
}

// EndpointUpdate changes only non-nil fields. An empty slice clears the filter.
type EndpointUpdate struct {
	URL        *string
	EventTypes *[]string
	Status     *EndpointStatus
}

// TenantAdmin restricts all reads and changes to one authenticated tenant.
type TenantAdmin struct {
	store  *Store
	tenant string
}

// Tenant returns a lightweight administration handle. Get the tenant ID from
// the application's trusted identity, never from an unverified webhook.
func (s *Store) Tenant(id string) TenantAdmin { return TenantAdmin{s, id} }

func (t TenantAdmin) conn(ctx context.Context) (*gorm.DB, error) {
	if strings.TrimSpace(t.tenant) == "" {
		return nil, w.ErrNotFound
	}
	return t.store.db.DB(ctx, db.WithMaster()), nil
}

// CreateEndpoint allocates an ID and, for v1 without explicit keys, a secret.
func (t TenantAdmin) CreateEndpoint(ctx context.Context, ep Endpoint) (Endpoint, error) {
	if _, err := t.conn(ctx); err != nil {
		return Endpoint{}, err
	}
	ep.Status = cmp.Or(ep.Status, EndpointActive)
	ep.Scheme = cmp.Or(ep.Scheme, w.SchemeV1)
	if !ep.Status.valid() || w.ValidateURL(ep.URL, false) != nil {
		return Endpoint{}, w.ErrInvalidSubscription
	}
	if ep.Scheme == w.SchemeV1 {
		if len(ep.Secrets) == 0 {
			ep.Secrets = []w.Secret{w.NewSecret(w.GenerateSecret())}
		}
		for _, key := range ep.Secrets {
			if w.ValidateSecret(key.Value()) != nil {
				return Endpoint{}, w.ErrInvalidSubscription
			}
		}
	} else if len(ep.Secrets) != 0 {
		return Endpoint{}, w.ErrInvalidSubscription
	}
	ep.ID = "ep_" + uuid.NewV7().String()
	if err := t.store.putEndpoint(ctx, w.Subscription{
		Tenant: t.tenant, Endpoint: ep.Endpoint, Types: ep.EventTypes,
		FailureLimit: ep.FailureLimit, FailureAge: ep.FailureAge,
	}, ep.Status); err != nil {
		return Endpoint{}, err
	}
	return ep, nil
}

func (t TenantAdmin) view(row endpointRow) (Endpoint, error) {
	ep, _, err := t.store.endpoint(row.Tenant, row.ID, row.Credentials)
	if err != nil {
		return Endpoint{}, err
	}
	return Endpoint{Endpoint: ep, EventTypes: row.Types, Status: row.status(), FailureLimit: row.FailureLimit, FailureAge: row.FailureAge}, nil
}

// Endpoint retrieves one subscription, including its signing credentials.
func (t TenantAdmin) Endpoint(ctx context.Context, id string) (Endpoint, error) {
	tx, err := t.conn(ctx)
	if err != nil {
		return Endpoint{}, err
	}
	var row endpointRow
	if err := changed(tx.Where("tenant = ? AND id = ?", t.tenant, id).Find(&row), w.ErrNotFound); err != nil {
		return Endpoint{}, err
	}
	return t.view(row)
}

// Endpoints returns subscriptions oldest first without signing credentials.
func (t TenantAdmin) Endpoints(ctx context.Context) ([]Endpoint, error) {
	tx, err := t.conn(ctx)
	if err != nil {
		return nil, err
	}
	var rows []endpointRow
	if err := tx.Where("tenant = ?", t.tenant).Order("created_ns, id").Find(&rows).Error; err != nil {
		return nil, err
	}
	list := make([]Endpoint, len(rows))
	for i, row := range rows {
		ep, err := t.view(row)
		if err != nil {
			return nil, err
		}
		ep.Secrets = nil
		list[i] = ep
	}
	return list, nil
}

// UpdateEndpoint applies a partial update under the settlement lock.
// Explicitly disabling fails waiting work so ReplayFailed can recover it
// selectively. Use EndpointPaused to continue matching while holding dispatch.
func (t TenantAdmin) UpdateEndpoint(ctx context.Context, id string, update EndpointUpdate) (Endpoint, error) {
	return t.edit(ctx, id, update.Status, func(ep *Endpoint, _ time.Time) error {
		if update.URL != nil {
			if err := w.ValidateURL(*update.URL, false); err != nil {
				return err
			}
			ep.URL = *update.URL
		}
		if update.EventTypes != nil {
			ep.EventTypes = *update.EventTypes
		}
		return nil
	})
}

// RotateSecret replaces a v1 key, shortening but never extending older expiries.
// A zero overlap revokes all prior keys immediately.
func (t TenantAdmin) RotateSecret(ctx context.Context, id string, overlap time.Duration) (string, error) {
	ep, err := t.edit(ctx, id, nil, func(ep *Endpoint, now time.Time) error {
		if ep.Scheme != w.SchemeV1 || overlap < 0 {
			return w.ErrInvalidSubscription
		}
		cutoff := now.Add(overlap)
		next := []w.Secret{w.NewSecret(w.GenerateSecret())}
		for _, key := range ep.Secrets {
			if key.ExpiresAt.IsZero() || key.ExpiresAt.After(cutoff) {
				key.ExpiresAt = cutoff
			}
			if key.ExpiresAt.After(now) {
				next = append(next, key)
			}
		}
		ep.Secrets = next
		return nil
	})
	if err != nil {
		return "", err
	}
	return ep.Secrets[0].Value(), nil
}

func (t TenantAdmin) edit(ctx context.Context, id string, status *EndpointStatus, change func(*Endpoint, time.Time) error) (Endpoint, error) {
	if _, err := t.conn(ctx); err != nil {
		return Endpoint{}, err
	}
	var ep Endpoint
	err := t.store.Transaction(ctx, func(ctx context.Context) error {
		tx := t.store.db.DB(ctx)
		var row endpointRow
		if err := changed(lockRow(tx).Where("tenant = ? AND id = ?", t.tenant, id).Find(&row), w.ErrNotFound); err != nil {
			return err
		}
		var err error
		ep, err = t.view(row)
		if err != nil {
			return err
		}
		now, err := t.store.now(tx)
		if err != nil {
			return err
		}
		before := row.subscription(ep.Endpoint)
		if err := change(&ep, now); err != nil {
			return err
		}
		sub := row.subscription(ep.Endpoint)
		sub.Types = ep.EventTypes
		var config *endpointRow
		if !queue.SameSubscription(before, sub) {
			next, err := t.store.encodeEndpoint(sub)
			if err != nil {
				return err
			}
			config = &next
		}
		if status != nil {
			if !status.valid() {
				return w.ErrInvalidSubscription
			}
			ep.Status = *status
		}
		if err := row.update(tx, config, ep.Status); err != nil {
			return err
		}
		if status != nil && *status == EndpointDisabled {
			// An explicit disable can follow a 410, or a lease may have
			// expired since a previous disable. Never fabricate a receipt.
			return tx.Model(&deliveryRow{}).
				Where("tenant = ? AND endpoint_id = ? AND NOT done AND expiry <= ?", t.tenant, id, now.UnixNano()).
				Updates(map[string]any{"done": true, "failed": true, "updated_ns": now.UnixNano(), "token": "", "expiry": 0}).Error
		}
		return nil
	})
	if err != nil {
		return Endpoint{}, subscriptionError(err)
	}
	return ep, nil
}
