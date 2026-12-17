package memory

import (
	"bytes"
	"context"
	"crypto/rand"
	"slices"
	"time"

	"github.com/apus-run/gala/components/webhooks"
)

// ClaimDue rotates between endpoints. A hint looks up just the requested
// rows and checks their position against the full endpoint queue.
func (s *Store) ClaimDue(ctx context.Context, req webhooks.ClaimRequest) ([]*webhooks.Delivery, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := s.config.Now()
	var acquired []*webhooks.Delivery
	capacity := s.config.Capacity()
	take := func(r *row) {
		ep := r.ep
		if ep.health.Disabled || ep.health.ThrottleUntil.After(now) || len(ep.leases) >= capacity ||
			r.due.After(now) || r.until.After(now) || (s.config.Ordered && r.pending != ep.queue.Front()) {
			return
		}
		r.token = rand.Text()
		r.stale = false
		r.until = now.Add(req.Lease)
		ep.leases[r] = struct{}{}
		d := &webhooks.Delivery{
			ID: r.id, Attempts: len(r.history), Lease: r.token, LeaseUntil: r.until,
			Event: r.source.event, Endpoint: ep.sub.Endpoint,
		}
		d.Event.Payload = bytes.Clone(d.Event.Payload)
		d.Endpoint.Secrets = slices.Clone(d.Endpoint.Secrets)
		acquired = append(acquired, d)
	}
	if req.DeliveryIDs != nil {
		// All grants in the batch use the same instant. Expire each set
		// once, before adding this batch's leases to it.
		checked := make(map[*endpoint]bool)
		for _, id := range req.DeliveryIDs {
			if len(acquired) == req.Limit {
				break
			}
			if r := s.rows[id]; r != nil && r.pending != nil {
				if !checked[r.ep] {
					r.ep.expire(now)
					checked[r.ep] = true
				}
				take(r)
			}
		}
		return acquired, nil
	}
	for remaining := s.ready.Len(); remaining > 0 && len(acquired) < req.Limit; remaining-- {
		front := s.ready.Front()
		s.ready.MoveToBack(front)
		ep := front.Value.(*endpoint)
		if ep.health.Disabled || ep.health.ThrottleUntil.After(now) {
			continue
		}
		ep.expire(now)
		for el := ep.queue.Front(); el != nil && len(ep.leases) < capacity && len(acquired) < req.Limit; el = el.Next() {
			take(el.Value.(*row))
			if s.config.Ordered {
				break
			}
		}
	}
	return acquired, nil
}

func (ep *endpoint) expire(now time.Time) {
	for r := range ep.leases {
		if !r.until.After(now) {
			delete(ep.leases, r)
		}
	}
}

// Complete commits one attempt and its endpoint changes under the lease.
func (s *Store) Complete(ctx context.Context, d *webhooks.Delivery, a webhooks.Attempt, out webhooks.Outcome) error {
	return s.settle(ctx, d, func(r *row, now time.Time) error {
		next, err := r.ep.health.Record(a, out, now)
		if err != nil {
			return err
		}
		r.history = append(r.history, webhooks.AttemptRecord{At: now, Attempt: a, Outcome: out})
		if out.Action == webhooks.Retry {
			r.due = now.Add(out.Delay)
		} else {
			r.ep.queue.Remove(r.pending)
			if r.ep.queue.Len() == 0 {
				s.ready.Remove(r.ep.ready)
				r.ep.ready = nil
			}
			r.pending = nil
		}
		if !r.stale {
			r.ep.health = next
		}
		return nil
	})
}

// Release reschedules work without recording an attempt.
func (s *Store) Release(ctx context.Context, d *webhooks.Delivery, delay time.Duration) error {
	return s.settle(ctx, d, func(r *row, now time.Time) error {
		if delay < 0 {
			return webhooks.ErrInvalidOutcome
		}
		r.due = now.Add(delay)
		return nil
	})
}

func (s *Store) settle(ctx context.Context, d *webhooks.Delivery, apply func(*row, time.Time) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if d == nil || d.Lease == "" {
		return webhooks.ErrLeaseLost
	}
	r := s.rows[d.ID]
	now := s.config.Now()
	if r == nil || r.token != d.Lease || !r.until.After(now) {
		return webhooks.ErrLeaseLost
	}
	if err := apply(r, now); err != nil {
		return err
	}
	delete(r.ep.leases, r)
	r.token, r.until = "", time.Time{}
	return nil
}
