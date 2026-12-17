package webhooks

import (
	"context"
	"net/http"
	"time"
)

// Sender signs and sends one POST. Treat d as read-only, honor ctx and
// never follow redirects. Report deadline expiry according to the stage
// that timed out: signing errors must not affect endpoint health.
// Sender 每次只发送一次签名 POST。签名和网络超时分开归因，禁止跟随跳转。
type Sender interface {
	Send(ctx context.Context, d *Delivery) Attempt
}

func (a Attempt) success() bool {
	return a.StatusCode >= 200 && a.StatusCode < 300
}

func (a Attempt) retryable() bool {
	return a.Failure == FailureNetwork || a.StatusCode == http.StatusTooManyRequests ||
		a.StatusCode >= 500 && a.StatusCode < 600
}

func (a Attempt) valid() bool {
	if a.Duration < 0 || a.RetryAfter < 0 {
		return false
	}
	switch a.Failure {
	case FailureNone:
		return a.StatusCode >= 100 && a.StatusCode < 600
	case FailureNetwork, FailureSigning, FailurePolicy, FailureInternal:
		return a.StatusCode == 0 && a.RetryAfter == 0
	default:
		return false
	}
}

// Validate checks a settlement before the store mutates any state. Cancellation
// uses Release. Only an HTTP or network failure can penalize an endpoint.
func (out Outcome) Validate(a Attempt) error {
	if !a.valid() || out.Delay < 0 || out.ThrottleFor < 0 || out.Action != Retry && out.Delay != 0 {
		return ErrInvalidOutcome
	}
	var ok bool
	switch {
	case a.success():
		ok = out.Action == Succeed && out.ThrottleFor == 0
	case a.StatusCode == 0 && a.Failure != FailureNetwork:
		ok = out.Action == Exhaust && out.ThrottleFor == 0
	default:
		ok = out.Action == Exhaust || out.Action == DisableEndpoint || out.Action == Retry && a.retryable()
	}
	if !ok {
		return ErrInvalidOutcome
	}
	return nil
}

// Backoff yields the wait before a retry. A shared implementation must be
// concurrent-safe and depend only on the retry number and configuration.
// Isolate stateful strategies per delivery.
//
// NextWithRetries takes the proposed retry number, starting at 1 for the
// first retry, and reports false when no retry remains. An accepted delay
// must be nonnegative. Zero requests an immediate retry.
//
// Backoff 给出重试间隔。共享策略须并发安全且只依赖配置和次数，有状态策略须按投递隔离。
// NextWithRetries 的参数是即将进行的重试序号，第一次为 1。没有剩余重试时返回 false。
type Backoff interface {
	NextWithRetries(retry int32) (wait time.Duration, ok bool)
}
