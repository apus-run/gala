// Package queue holds the endpoint transition shared by the two stores.
package queue

import (
	"slices"
	"time"

	"github.com/apus-run/gala/components/webhooks"
)

// Health is the state protected by the endpoint lock or transaction.
type Health struct {
	Disabled      bool
	ThrottleUntil time.Time
	Failures      int
	FirstFailure  time.Time
	Limit         int
	Age           time.Duration
}

// SameSubscription compares configuration values, including reconstructed
// signing keys and expiry instants read from encrypted storage.
func SameSubscription(a, b webhooks.Subscription) bool {
	x, y := a.Endpoint, b.Endpoint
	return a.Tenant == b.Tenant && x.ID == y.ID && x.URL == y.URL && x.Scheme == y.Scheme &&
		a.FailureLimit == b.FailureLimit && a.FailureAge == b.FailureAge && slices.Equal(a.Types, b.Types) &&
		slices.EqualFunc(x.Secrets, y.Secrets, func(a, b webhooks.Secret) bool {
			return a.Value() == b.Value() && a.ExpiresAt.Equal(b.ExpiresAt)
		})
}

// SetEnabled reports a state transition. Only a transition detaches live leases.
func (s *Health) SetEnabled(enabled bool) bool {
	disabled := !enabled
	if s.Disabled == disabled {
		return false
	}
	s.Disabled = disabled
	if enabled {
		s.Failures, s.FirstFailure = 0, time.Time{}
	}
	return true
}

// Record validates the receipt and applies its effect to a copy. A local
// failure or retry must not trip a breaker just because time has elapsed.
func (s Health) Record(a webhooks.Attempt, out webhooks.Outcome, now time.Time) (Health, error) {
	if err := out.Validate(a); err != nil {
		return s, err
	}
	if out.ThrottleFor > 0 && now.Add(out.ThrottleFor).After(s.ThrottleUntil) {
		s.ThrottleUntil = now.Add(out.ThrottleFor)
	}
	switch out.Action {
	case webhooks.Succeed:
		s.Failures, s.FirstFailure = 0, time.Time{}
	case webhooks.Exhaust, webhooks.DisableEndpoint:
		if a.Failure != webhooks.FailureNone && a.Failure != webhooks.FailureNetwork {
			return s, nil
		}
		if s.Failures == 0 {
			s.FirstFailure = now
		}
		s.Failures++
		if out.Action == webhooks.DisableEndpoint || (s.Limit > 0 && s.Failures >= s.Limit && now.Sub(s.FirstFailure) >= s.Age) {
			s.Disabled = true
		}
	}
	return s, nil
}
