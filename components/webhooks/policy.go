package webhooks

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"net/http"
	"slices"
	"time"

	"github.com/apus-run/gala/components/retry/strategy"
	"github.com/apus-run/gala/pkg/safego"
)

// Schedule indexes explicit intervals by retry number, starting at one.
// NewEngine takes a private copy so later changes cannot race with workers.
type Schedule []time.Duration

func (s Schedule) NextWithRetries(retry int32) (time.Duration, bool) {
	if retry < 1 || int(retry) > len(s) {
		return 0, false
	}
	return s[retry-1], true
}

// DefaultSchedule returns the long Standard Webhooks example schedule.
// Pass MaxDelay of at least 24 hours to use all nine intervals unchanged.
func DefaultSchedule() Schedule {
	return Schedule{5 * time.Second, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour,
		5 * time.Hour, 10 * time.Hour, 14 * time.Hour, 20 * time.Hour, 24 * time.Hour}
}

// Notice describes one committed terminal decision. It contains identifiers
// only. A stale request may have no effect on the current endpoint settings.
type Notice struct {
	Kind       NoticeKind
	Tenant     string
	EndpointID string
	DeliveryID string
	EventID    string
}

type NoticeKind string

const (
	NoticeExhausted        NoticeKind = "delivery_exhausted"
	NoticeEndpointDisabled NoticeKind = "endpoint_disabled"
)

func (e *Engine) notify(ctx context.Context, d *Delivery, action Action) {
	if e.cfg.OnNotice == nil {
		return
	}
	var kind NoticeKind
	switch action {
	case Exhaust:
		kind = NoticeExhausted
	case DisableEndpoint:
		kind = NoticeEndpointDisabled
	default:
		return
	}
	n := Notice{Kind: kind, Tenant: d.Event.Tenant, EventID: d.Event.ID, EndpointID: d.Endpoint.ID, DeliveryID: d.ID}
	if err := safego.Run(func() { e.cfg.OnNotice(ctx, n) }); err != nil {
		e.report(errors.New("webhooks: notice callback panic"))
	}
}

var errNegativeBackoff = errors.New("webhooks: negative retry interval")

// Snapshot and validate built-in schedules before any workers see them.
func snapshotBackoff(b Backoff) (Backoff, error) {
	if s, ok := b.(*Schedule); ok {
		b = *s
	}
	s, ok := b.(Schedule)
	if !ok {
		return b, nil
	}
	if len(s) > 0 && slices.Min(s) < 0 {
		return nil, errNegativeBackoff
	}
	return slices.Clone(s), nil
}

type jitterBackoff struct{ Backoff }

func (b jitterBackoff) NextWithRetries(retry int32) (time.Duration, bool) {
	wait, ok := b.Backoff.NextWithRetries(retry)
	if !ok || wait < 5*time.Nanosecond {
		return wait, ok
	}
	// Positive jitter never shortens the backoff. Saturate before addition.
	extra := min(rand.N(wait/5), math.MaxInt64-wait)
	return wait + extra, true
}

const (
	defaultRetries  = 7
	defaultThrottle = 30 * time.Second
	maxThrottle     = time.Hour
	maxRetryAfter   = 24 * time.Hour
)

// Decide applies the delivery policy to one observed attempt. The attempts
// argument counts prior settlements. A nil backoff disables retries. EngineConfig.MaxDelay
// additionally bounds both delays when the decision is made by an Engine.
// Invalid attempts, cancellations and negative intervals return InvalidAction.
func Decide(b Backoff, attempts int, a Attempt) Outcome {
	switch {
	case !a.valid():
		return Outcome{}
	case a.success():
		return Outcome{Action: Succeed}
	case a.StatusCode == http.StatusGone:
		return Outcome{Action: DisableEndpoint}
	}
	out := Outcome{Action: Exhaust}
	// A long retry schedule belongs to this delivery only. Endpoint-wide
	// congestion survives exhaustion but cannot block other events for days.
	switch a.StatusCode {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusGatewayTimeout:
		out.ThrottleFor = defaultThrottle
		if a.RetryAfter > 0 {
			out.ThrottleFor = min(a.RetryAfter, maxThrottle)
		}
	}
	if b != nil && a.retryable() && attempts >= 0 && attempts < math.MaxInt32 {
		if wait, ok := b.NextWithRetries(int32(attempts + 1)); ok {
			if wait < 0 {
				return Outcome{}
			}
			out.Action = Retry
			out.Delay = max(wait, min(a.RetryAfter, maxRetryAfter))
		}
	}
	return out
}

func (e *Engine) decide(attempts int, a Attempt) Outcome {
	var out Outcome
	err := safego.Run(func() { out = Decide(e.cfg.Backoff, attempts, a) })
	if err != nil {
		err = errors.New("webhooks: backoff panic")
	} else if out.Action == InvalidAction && a.valid() {
		err = errNegativeBackoff
	}
	if err != nil {
		e.report(err)
		// A broken policy must not restart the retry count on every attempt.
		out = Decide(strategy.NewFixedIntervalRetryStrategy(time.Minute, defaultRetries), attempts, a)
	}
	out.Delay = min(out.Delay, e.cfg.MaxDelay)
	out.ThrottleFor = min(out.ThrottleFor, e.cfg.MaxDelay)
	return out
}
