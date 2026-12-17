// Package memory implements a process-local webhook queue. Events and attempt
// history live until the store is discarded. Restarting discards all state.
package memory

import (
	"bytes"
	"cmp"
	"container/list"
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/apus-run/gala/components/webhooks"
	"github.com/apus-run/gala/components/webhooks/internal/queue"
)

var (
	_ webhooks.Publisher       = (*Store)(nil)
	_ webhooks.Store           = (*Store)(nil)
	_ webhooks.PublishNotifier = (*Store)(nil)
)

// Store owns a queue. Construct with New and share the pointer.
type Store struct {
	mu        sync.Mutex
	config    webhooks.StoreConfig
	endpoints map[string]*endpoint
	events    map[webhooks.EventKey]*published
	rows      map[string]*row
	ready     list.List // endpoints with unfinished work, in round-robin order
	notify    func([]string)
}

type published struct {
	event webhooks.Event
	ids   []string
}

type endpoint struct {
	sub    webhooks.Subscription
	queue  list.List
	ready  *list.Element
	leases map[*row]struct{}
	health queue.Health
}

type row struct {
	id      string
	source  *published
	ep      *endpoint
	pending *list.Element
	due     time.Time
	token   string
	until   time.Time
	stale   bool // still owned, but targets an earlier endpoint configuration
	history []webhooks.AttemptRecord
}

func (ep *endpoint) detach() {
	for r := range ep.leases {
		r.stale = true
	}
}

// New creates an empty concurrent store.
func New(config webhooks.StoreConfig) *Store {
	if config.Now == nil {
		config.Now = time.Now
	}
	return &Store{
		config:    config,
		endpoints: make(map[string]*endpoint),
		events:    make(map[webhooks.EventKey]*published),
		rows:      make(map[string]*row),
	}
}

// DeliveryIDs returns all fan-out IDs for a published event, including completed work.
func (s *Store) DeliveryIDs(ctx context.Context, key webhooks.EventKey) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	source := s.events[key]
	if source == nil {
		return nil, webhooks.ErrNotFound
	}
	return slices.Clone(source.ids), nil
}

// PutEndpoint registers an endpoint or updates its routing and keys. Updates
// preserve health state and cannot transfer an endpoint across tenants.
func (s *Store) PutEndpoint(ctx context.Context, sub webhooks.Subscription) error {
	if err := sub.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	ep := s.endpoints[sub.Endpoint.ID]
	if ep == nil {
		ep = &endpoint{leases: make(map[*row]struct{})}
		s.endpoints[sub.Endpoint.ID] = ep
	} else if ep.sub.Tenant != sub.Tenant {
		return webhooks.ErrNotFound
	}
	if queue.SameSubscription(ep.sub, sub) {
		return nil
	}
	sub.Endpoint.Secrets = slices.Clone(sub.Endpoint.Secrets)
	sub.Types = slices.Clone(sub.Types)
	ep.detach()
	ep.sub = sub
	ep.health.Limit, ep.health.Age = sub.FailureLimit, sub.FailureAge
	return nil
}

// SetEnabled resumes or suspends claims. Re-enabling clears breaker state.
func (s *Store) SetEnabled(ctx context.Context, tenant, id string, enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	ep := s.endpoints[id]
	if ep == nil || ep.sub.Tenant != tenant {
		return webhooks.ErrNotFound
	}
	if ep.health.SetEnabled(enabled) {
		ep.detach()
	}
	return nil
}

// History reads committed attempts for a delivery owned by tenant.
func (s *Store) History(ctx context.Context, tenant, id string) ([]webhooks.AttemptRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r := s.rows[id]
	if r == nil || r.source.event.Tenant != tenant {
		return nil, webhooks.ErrNotFound
	}
	return slices.Clone(r.history), nil
}

// OnPublish replaces the post-commit callback. It runs outside the lock.
func (s *Store) OnPublish(fn func([]string)) {
	s.mu.Lock()
	s.notify = fn
	s.mu.Unlock()
}

type (
	txKey struct{ store *Store }
	batch struct {
		mu     sync.Mutex
		closed bool
		events []webhooks.Event
	}
)

// Transaction stages publications from fn and commits the whole batch at once.
// It does not enlist external business writes. Nested batches are rejected.
func (s *Store) Transaction(ctx context.Context, fn func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key := txKey{s}
	if ctx.Value(key) != nil {
		return errors.New("webhooks/provider/memory: nested transaction")
	}
	b := new(batch)
	defer func() { b.mu.Lock(); b.closed = true; b.events = nil; b.mu.Unlock() }()
	if err := fn(context.WithValue(ctx, key, b)); err != nil {
		return err
	}
	b.mu.Lock()
	b.closed = true
	events := b.events
	b.mu.Unlock()
	return s.commit(ctx, events)
}

// Publish snapshots the event. Duplicate keys with different content abort
// the transaction at commit, including concurrent conflicts.
func (s *Store) Publish(ctx context.Context, e webhooks.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.Validate(); err != nil {
		return err
	}
	e.Payload = bytes.Clone(e.Payload)
	if b, ok := ctx.Value(txKey{s}).(*batch); ok {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.closed {
			return errors.New("webhooks/provider/memory: transaction closed")
		}
		b.events = append(b.events, e)
		return nil
	}
	return s.commit(ctx, []webhooks.Event{e})
}

func (s *Store) commit(ctx context.Context, events []webhooks.Event) error {
	s.mu.Lock()
	ids, err := s.insert(ctx, events)
	notify := s.notify
	s.mu.Unlock()
	if err == nil && len(ids) > 0 && notify != nil {
		notify(ids)
	}
	return err
}

func (s *Store) insert(ctx context.Context, events []webhooks.Event) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Preflight all keys before touching the visible queue.
	fresh := make(map[webhooks.EventKey]*published, len(events))
	for _, e := range events {
		if prev := cmp.Or(s.events[e.Key()], fresh[e.Key()]); prev != nil {
			if !prev.event.Equal(e) {
				return nil, webhooks.ErrEventConflict
			}
			continue
		}
		fresh[e.Key()] = &published{event: e}
	}
	var ids []string
	for _, e := range events {
		src := fresh[e.Key()]
		if src == nil {
			continue
		}
		delete(fresh, e.Key())
		s.events[e.Key()] = src
		for _, ep := range s.endpoints {
			if ep.health.Disabled || ep.sub.Tenant != e.Tenant ||
				len(ep.sub.Types) > 0 && !slices.Contains(ep.sub.Types, e.Type) {
				continue
			}
			r := &row{id: rand.Text(), source: src, ep: ep}
			r.pending = ep.queue.PushBack(r)
			if ep.ready == nil {
				ep.ready = s.ready.PushBack(ep)
			}
			s.rows[r.id] = r
			src.ids = append(src.ids, r.id)
			ids = append(ids, r.id)
		}
	}
	return ids, nil
}
