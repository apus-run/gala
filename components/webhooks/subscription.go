package webhooks

import (
	"errors"
	"net/url"
	"strings"
	"time"
)

// ErrInvalidSubscription reports invalid routing or endpoint configuration.
var ErrInvalidSubscription = errors.New("webhooks: invalid subscription")

// Subscription configures a tenant's endpoint. Empty Types accepts all events.
// A nonpositive FailureLimit disables automatic shutdown.
type Subscription struct {
	Tenant       string
	Endpoint     Endpoint
	Types        []string
	FailureLimit int
	FailureAge   time.Duration
}

// Validate checks registration data. Network policy and signing credentials
// are independently checked at send time, including on every retry.
func (s Subscription) Validate() error {
	ep := s.Endpoint
	if strings.TrimSpace(s.Tenant) == "" || strings.TrimSpace(ep.ID) == "" || strings.Contains(ep.ID, ".") ||
		s.FailureAge < 0 || ValidateURL(ep.URL, true) != nil || (ep.Scheme != SchemeV1 && ep.Scheme != SchemeV2a) {
		return ErrInvalidSubscription
	}
	return nil
}

// ValidateURL checks registration syntax only. The sender independently
// enforces its outbound policy at each attempt, including during dialing.
func ValidateURL(raw string, allowHTTP bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" ||
		u.Scheme != "https" && !(allowHTTP && u.Scheme == "http") {
		return ErrInvalidSubscription
	}
	return nil
}

// StoreConfig sets scheduling policy for all workers sharing a queue.
// Now overrides the store clock (PostgreSQL uses the database clock by default).
// Ordered enforces FIFO per endpoint even during backoff.
type StoreConfig struct {
	Now         func() time.Time
	Ordered     bool
	MaxInFlight int
}

// Capacity is the live lease limit per endpoint, defaulting to one.
func (c StoreConfig) Capacity() int {
	if c.Ordered || c.MaxInFlight <= 0 {
		return 1
	}
	return c.MaxInFlight
}

// AttemptRecord is an immutable entry in a delivery's attempt history.
type AttemptRecord struct {
	At      time.Time
	Attempt Attempt
	Outcome Outcome
}
