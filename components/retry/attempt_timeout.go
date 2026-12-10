package retry

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/apus-run/gala/components/retry/strategy"
)

// errAttemptTimeout marks an attempt canceled by [WithPerAttemptTimeout].
// It wraps context.DeadlineExceeded so standard timeout checks succeed.
var errAttemptTimeout = fmt.Errorf("retry: attempt exceeded per-attempt timeout: %w", context.DeadlineExceeded)

// Option configures [RetryContext] | Option 配置 [RetryContext] 的行为。
type Option func(*retryOptions)

type retryOptions struct {
	shouldRetry       func(error) bool
	budget            *Budget
	perAttemptTimeout time.Duration
}

// WithShouldRetry controls whether an error returned by an attempt should be
// retried. A nil predicate retries all errors.
// WithShouldRetry 指定某次失败错误是否允许重试，nil 表示所有错误均尝试重试。
func WithShouldRetry(fn func(error) bool) Option {
	return func(o *retryOptions) {
		o.shouldRetry = fn
	}
}

// WithBudget attaches a shared [Budget] to cap retry volume across callers.
// WithBudget 绑定共享的 [Budget] 以限制并发调用的重试配额。
func WithBudget(b *Budget) Option {
	return func(o *retryOptions) {
		o.budget = b
	}
}

// WithPerAttemptTimeout sets the maximum duration an individual attempt may run
// before being canceled to start a retry. If no further retry is permitted (the
// strategy is exhausted, shouldRetry rejects the timeout, or the budget has no
// room), the in-flight attempt is allowed to finish rather than being aborted.
// WithPerAttemptTimeout 设置单次尝试触发重试前的超时阈值；若已无剩余重试机会
// （策略耗尽、shouldRetry 拒绝或配额不足），则不强行掐断在途请求。
func WithPerAttemptTimeout(d time.Duration) Option {
	return func(o *retryOptions) {
		o.perAttemptTimeout = d
	}
}

// attemptContext exposes context.DeadlineExceeded from Err when canceled by
// errAttemptTimeout, so caller-defined circuit breakers and metrics classify
// the failure as an upstream timeout rather than a caller cancellation.
type attemptContext struct {
	// Context is context.WithoutCancel(cancelCtx) so Values are preserved while
	// hiding the inner cancelCtxKey from stdlib parentCancelCtx; derived child
	// contexts then observe attemptContext.Err() (context.DeadlineExceeded).
	context.Context
	cancelCtx context.Context
}

func (c attemptContext) Deadline() (time.Time, bool) {
	return c.cancelCtx.Deadline()
}

func (c attemptContext) Done() <-chan struct{} {
	return c.cancelCtx.Done()
}

func (c attemptContext) Err() error {
	err := c.cancelCtx.Err()
	if err != nil && errors.Is(context.Cause(c.cancelCtx), errAttemptTimeout) {
		return context.DeadlineExceeded
	}
	return err
}

func attemptTimeoutError(timeout time.Duration, err error) error {
	switch {
	case err == nil:
		return fmt.Errorf("%w (%v)", errAttemptTimeout, timeout)
	case !errors.Is(err, errAttemptTimeout):
		return fmt.Errorf("%w (%v): %w", errAttemptTimeout, timeout, err)
	default:
		return err
	}
}

// RetryContext repeats fn with a context per attempt until it succeeds, the
// strategy is exhausted, the retry budget is depleted, or ctx is done.
// RetryContext 为每次尝试传入上下文并按策略重试，直到成功、策略耗尽、配额不足或 ctx 结束。
func RetryContext(ctx context.Context, s strategy.Strategy, fn func(context.Context) error, opts ...Option) error {
	var o retryOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	// Check parent cancellation before depositing so already-canceled calls
	// never inflate the retry budget.
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	if o.budget != nil {
		o.budget.Deposit()
	}

	var (
		timer   *time.Timer
		retries int32
	)
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	waitBackoff := func(duration time.Duration) error {
		if duration <= 0 {
			return ctx.Err()
		}

		if timer == nil {
			timer = time.NewTimer(duration)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(duration)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return ctx.Err()
		}
	}

	for {
		var (
			err          error
			timedOut     bool
			timeoutWait  time.Duration
			withdrew     bool
			withdrawnSec int64
		)

		if o.perAttemptTimeout > 0 {
			var refundFn func(int64)
			if o.budget != nil {
				refundFn = o.budget.Refund
			}
			err, timedOut, timeoutWait, withdrew, withdrawnSec = runAttemptWithTimeout(
				ctx, o.perAttemptTimeout,
				func() (time.Duration, bool, int64, bool) {
					if ctx.Err() != nil {
						return 0, false, 0, false
					}
					if o.shouldRetry != nil && !o.shouldRetry(errAttemptTimeout) {
						return 0, false, 0, false
					}
					wait, ok := s.NextWithRetries(retries + 1)
					if !ok {
						return 0, false, 0, false
					}
					if o.budget != nil {
						sec, allowed := o.budget.TryWithdraw()
						if !allowed {
							return 0, false, 0, false
						}
						return wait, true, sec, true
					}
					return wait, false, 0, true
				},
				refundFn,
				fn,
			)
		} else {
			err = fn(ctx)
		}

		if timedOut {
			// Parent cancellation always takes precedence over per-attempt timeout.
			if ctx.Err() != nil {
				if withdrew && o.budget != nil {
					o.budget.Refund(withdrawnSec)
				}
				return ctx.Err()
			}
			if err == nil {
				if withdrew && o.budget != nil {
					o.budget.Refund(withdrawnSec)
				}
				if nextStrategy := s.Report(nil); nextStrategy != nil {
					s = nextStrategy
				}
				return nil
			}
			// If fn returned a non-bare error right as the per-attempt timeout fired
			// (including joined/wrapped errors like errors.Join(bizErr, context.DeadlineExceeded)),
			// honor shouldRetry instead of bypassing it.
			if err != context.DeadlineExceeded && err != context.Canceled &&
				o.shouldRetry != nil && !o.shouldRetry(err) {
				if withdrew && o.budget != nil {
					o.budget.Refund(withdrawnSec)
				}
				if nextStrategy := s.Report(err); nextStrategy != nil {
					s = nextStrategy
				}
				return err
			}
			timeoutErr := attemptTimeoutError(o.perAttemptTimeout, err)
			if nextStrategy := s.Report(timeoutErr); nextStrategy != nil {
				s = nextStrategy
			}
			retries++
			if waitErr := waitBackoff(timeoutWait); waitErr != nil {
				if withdrew && o.budget != nil {
					o.budget.Refund(withdrawnSec)
				}
				return waitErr
			}
			continue
		}

		if nextStrategy := s.Report(err); nextStrategy != nil {
			s = nextStrategy
		}
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if o.shouldRetry != nil && !o.shouldRetry(err) {
			return err
		}

		retries++
		duration, ok := s.NextWithRetries(retries)
		if !ok {
			return fmt.Errorf("retry: 重试耗尽, 原因: %w", err)
		}

		if o.budget != nil && !o.budget.Allows() {
			return err
		}

		if waitErr := waitBackoff(duration); waitErr != nil {
			return waitErr
		}

		if o.budget != nil {
			if _, allowed := o.budget.TryWithdraw(); !allowed {
				return err
			}
		}
	}
}

func runAttemptWithTimeout(
	ctx context.Context,
	timeout time.Duration,
	decide func() (wait time.Duration, withdrew bool, withdrawnSec int64, retry bool),
	refund func(int64),
	fn func(context.Context) error,
) (err error, timedOut bool, wait time.Duration, withdrew bool, withdrawnSec int64) {
	cancelCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	decided := make(chan struct{})
	var decidePanic any
	timer := time.AfterFunc(timeout, func() {
		defer func() {
			if r := recover(); r != nil {
				decidePanic = r
				cancel(nil)
			}
			close(decided)
		}()
		var retry bool
		wait, withdrew, withdrawnSec, retry = decide()
		if retry {
			cancel(errAttemptTimeout)
		}
	})

	stopped := false
	syncTimer := func() {
		if stopped {
			return
		}
		stopped = true
		if !timer.Stop() {
			<-decided
		}
	}

	returned := false
	defer func() {
		syncTimer()
		if !returned && withdrew && refund != nil {
			refund(withdrawnSec)
		}
	}()

	err = fn(attemptContext{
		Context:   context.WithoutCancel(cancelCtx),
		cancelCtx: cancelCtx,
	})
	returned = true
	syncTimer()

	if decidePanic != nil {
		if withdrew && refund != nil {
			refund(withdrawnSec)
		}
		panic(decidePanic)
	}
	if errors.Is(context.Cause(cancelCtx), errAttemptTimeout) {
		return err, true, wait, withdrew, withdrawnSec
	}
	if withdrew && refund != nil {
		refund(withdrawnSec)
	}

	return err, false, 0, false, 0
}
