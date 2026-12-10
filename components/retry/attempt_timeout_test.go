package retry

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apus-run/gala/components/retry/strategy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRetryContext_BudgetFlowAndRefund(t *testing.T) {
	t.Parallel()

	t.Run("pre-canceled context does not deposit", func(t *testing.T) {
		t.Parallel()
		b := NewBudget(BudgetConfig{Ratio: 1.0, MinPerSecond: 0, TTL: 10 * time.Second})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		called := 0
		err := RetryContext(ctx, strategy.NewFixedIntervalRetryStrategy(time.Millisecond, 3), func(context.Context) error {
			called++
			return nil
		}, WithBudget(b), nil)

		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 0, called)
		assert.False(t, b.Allows(), "pre-canceled call must not inflate budget")
	})

	t.Run("budget exhaustion returns original error without waiting", func(t *testing.T) {
		t.Parallel()
		// Ratio 0.5 with 1 deposit allows floor(0.5) = 0 retries; MinPerSecond = 0.
		b := NewBudget(BudgetConfig{Ratio: 0.5, MinPerSecond: 0, TTL: 10 * time.Second})
		origErr := errors.New("upstream 503")
		attempts := 0

		err := RetryContext(
			context.Background(),
			strategy.NewFixedIntervalRetryStrategy(time.Hour, 3),
			func(context.Context) error {
				attempts++
				return origErr
			},
			WithBudget(b),
		)

		assert.Same(t, origErr, err)
		assert.Equal(t, 1, attempts)
	})

	t.Run("budget allows retry and refunds when canceled during backoff", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			// Ratio 1.0, MinPerSecond 0: 1 deposit allows exactly 1 retry.
			b := NewBudget(BudgetConfig{Ratio: 1.0, MinPerSecond: 0, TTL: 10 * time.Second})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			go func() {
				time.Sleep(50 * time.Millisecond)
				cancel()
			}()

			err := RetryContext(
				ctx,
				strategy.NewFixedIntervalRetryStrategy(time.Second, 3),
				func(context.Context) error {
					return errors.New("transient")
				},
				WithBudget(b),
			)

			require.ErrorIs(t, err, context.Canceled)
			assert.True(t, b.Allows(), "withdrawn retry must be refunded when backoff wait is canceled")
		})
	})

	t.Run("shouldRetry stops immediately and exhaustion wraps last error", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			nonRetryable := errors.New("bad request")
			err := RetryContext(
				t.Context(),
				strategy.NewFixedIntervalRetryStrategy(time.Millisecond, 3),
				func(context.Context) error { return nonRetryable },
				WithShouldRetry(func(err error) bool { return !errors.Is(err, nonRetryable) }),
			)
			assert.Same(t, nonRetryable, err)

			lastErr := errors.New("still failing")
			attempts := 0
			err = RetryContext(
				t.Context(),
				strategy.NewFixedIntervalRetryStrategy(10*time.Millisecond, 2),
				func(context.Context) error {
					attempts++
					return lastErr
				},
			)
			require.ErrorIs(t, err, lastErr)
			assert.Contains(t, err.Error(), "重试耗尽")
			assert.Equal(t, 3, attempts)
		})
	})

	t.Run("parent canceled inside fn stops immediately without retrying", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		attempts := 0
		err := RetryContext(
			ctx,
			strategy.NewFixedIntervalRetryStrategy(time.Millisecond, 3),
			func(context.Context) error {
				attempts++
				cancel()
				return errors.New("downstream error after cancel")
			},
		)
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, attempts)
	})
}

func TestRetryContext_PerAttemptTimeout(t *testing.T) {
	t.Parallel()

	t.Run("timeout sets DeadlineExceeded on attemptCtx and retries", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			b := NewBudget(BudgetConfig{Ratio: 1.0, MinPerSecond: 1, TTL: 10 * time.Second})
			var firstCtxErr error
			attempts := 0

			s := &trackingStrategy{
				intervals: map[int32]time.Duration{1: 20 * time.Millisecond},
			}

			err := RetryContext(
				t.Context(),
				s,
				func(attemptCtx context.Context) error {
					attempts++
					if attempts == 1 {
						// Active attemptCtx has nil Err before timeout.
						assert.NoError(t, attemptCtx.Err())
						<-attemptCtx.Done()
						firstCtxErr = attemptCtx.Err()
						return firstCtxErr
					}
					return nil
				},
				WithBudget(b),
				WithPerAttemptTimeout(50*time.Millisecond),
			)

			require.NoError(t, err)
			assert.Equal(t, 2, attempts)
			assert.ErrorIs(t, firstCtxErr, context.DeadlineExceeded)
			require.Len(t, s.reported, 2)
			assert.ErrorIs(t, s.reported[0], context.DeadlineExceeded)
			assert.NoError(t, s.reported[1])
		})
	})

	t.Run("final attempt or budget exhausted or shouldRetry false does not abort in-flight attempt", func(t *testing.T) {
		t.Parallel()

		t.Run("strategy exhausted", func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				err := RetryContext(
					t.Context(),
					&trackingStrategy{intervals: map[int32]time.Duration{}},
					func(attemptCtx context.Context) error {
						time.Sleep(100 * time.Millisecond)
						assert.NoError(t, attemptCtx.Err(), "final attempt must not be canceled")
						return nil
					},
					WithPerAttemptTimeout(20*time.Millisecond),
				)
				require.NoError(t, err)
			})
		})

		t.Run("budget exhausted", func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := NewBudget(BudgetConfig{Ratio: 0.5, MinPerSecond: 0, TTL: 10 * time.Second})
				err := RetryContext(
					t.Context(),
					strategy.NewFixedIntervalRetryStrategy(time.Millisecond, 3),
					func(attemptCtx context.Context) error {
						time.Sleep(100 * time.Millisecond)
						assert.NoError(t, attemptCtx.Err(), "attempt must not be canceled when budget has no room")
						return nil
					},
					WithBudget(b),
					WithPerAttemptTimeout(20*time.Millisecond),
				)
				require.NoError(t, err)
			})
		})

		t.Run("shouldRetry rejects timeout", func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				err := RetryContext(
					t.Context(),
					strategy.NewFixedIntervalRetryStrategy(time.Millisecond, 3),
					func(attemptCtx context.Context) error {
						time.Sleep(100 * time.Millisecond)
						assert.NoError(t, attemptCtx.Err())
						return nil
					},
					WithShouldRetry(func(err error) bool { return !errors.Is(err, context.DeadlineExceeded) }),
					WithPerAttemptTimeout(20*time.Millisecond),
				)
				require.NoError(t, err)
			})
		})
	})

	t.Run("parent cancel during attempt does not misreport timeout", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			var innerErr error
			attempts := 0

			go func() {
				time.Sleep(10 * time.Millisecond)
				cancel()
			}()

			err := RetryContext(
				ctx,
				strategy.NewFixedIntervalRetryStrategy(time.Millisecond, 3),
				func(attemptCtx context.Context) error {
					attempts++
					<-attemptCtx.Done()
					innerErr = attemptCtx.Err()
					return innerErr
				},
				WithPerAttemptTimeout(100*time.Millisecond),
			)

			require.ErrorIs(t, err, context.Canceled)
			assert.NotErrorIs(t, err, context.DeadlineExceeded)
			assert.ErrorIs(t, innerErr, context.Canceled)
			assert.Equal(t, 1, attempts)
		})
	})

	t.Run("parent cancel after timeout refunds budget", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			b := NewBudget(BudgetConfig{Ratio: 1.0, MinPerSecond: 0, TTL: 10 * time.Second})
			ctx, cancel := context.WithCancel(t.Context())

			err := RetryContext(
				ctx,
				strategy.NewFixedIntervalRetryStrategy(time.Second, 3),
				func(attemptCtx context.Context) error {
					<-attemptCtx.Done()
					// Parent cancels before fn returns after per-attempt timeout fired.
					cancel()
					return attemptCtx.Err()
				},
				WithBudget(b),
				WithPerAttemptTimeout(20*time.Millisecond),
			)

			require.ErrorIs(t, err, context.Canceled)
			assert.True(t, b.Allows(), "budget must be refunded when parent cancels after attempt timeout")
		})
	})

	t.Run("parent cancel during post-timeout backoff refunds budget", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			b := NewBudget(BudgetConfig{Ratio: 1.0, MinPerSecond: 0, TTL: 10 * time.Second})
			ctx, cancel := context.WithCancel(t.Context())

			go func() {
				time.Sleep(50 * time.Millisecond)
				cancel()
			}()

			err := RetryContext(
				ctx,
				strategy.NewFixedIntervalRetryStrategy(time.Second, 3),
				func(attemptCtx context.Context) error {
					<-attemptCtx.Done()
					return attemptCtx.Err()
				},
				WithBudget(b),
				WithPerAttemptTimeout(20*time.Millisecond),
			)

			require.ErrorIs(t, err, context.Canceled)
			assert.True(t, b.Allows())
		})
	})

	t.Run("fn succeeding right after timeout returns nil and refunds budget", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			b := NewBudget(BudgetConfig{Ratio: 1.0, MinPerSecond: 0, TTL: 10 * time.Second})
			err := RetryContext(
				t.Context(),
				strategy.NewFixedIntervalRetryStrategy(time.Second, 3),
				func(attemptCtx context.Context) error {
					<-attemptCtx.Done()
					return nil
				},
				WithBudget(b),
				WithPerAttemptTimeout(20*time.Millisecond),
			)
			require.NoError(t, err)
			assert.True(t, b.Allows())
		})
	})

	t.Run("attemptTimeoutError formatting branches", func(t *testing.T) {
		t.Parallel()
		errNil := attemptTimeoutError(time.Second, nil)
		assert.ErrorIs(t, errNil, context.DeadlineExceeded)

		cause := errors.New("io timeout")
		errWrapped := attemptTimeoutError(time.Second, cause)
		assert.ErrorIs(t, errWrapped, context.DeadlineExceeded)
		assert.ErrorIs(t, errWrapped, cause)

		errAlready := attemptTimeoutError(time.Second, errAttemptTimeout)
		assert.Same(t, errAttemptTimeout, errAlready)
	})

	t.Run("zero backoff succeeds on retry and honors canceled context with refund", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			// Path 1: duration <= 0 with active ctx retries immediately and succeeds.
			attempts := 0
			err := RetryContext(
				t.Context(),
				strategy.NewFixedIntervalRetryStrategy(0, 2),
				func(context.Context) error {
					attempts++
					if attempts == 1 {
						return errors.New("retry once")
					}
					return nil
				},
			)
			require.NoError(t, err)
			assert.Equal(t, 2, attempts)

			// Path 2: duration <= 0 when ctx is canceled right before waitBackoff refunds budget.
			b := NewBudget(BudgetConfig{Ratio: 1.0, MinPerSecond: 0, TTL: 10 * time.Second})
			ctx, cancel := context.WithCancel(t.Context())
			cancelOnNext := &cancelOnNextStrategy{cancel: cancel}
			err = RetryContext(
				ctx,
				cancelOnNext,
				func(context.Context) error {
					return errors.New("fail")
				},
				WithBudget(b),
			)
			require.ErrorIs(t, err, context.Canceled)
			assert.True(t, b.Allows())
		})
	})

	t.Run("timeout without budget retries and succeeds", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			attempts := 0
			err := RetryContext(
				t.Context(),
				strategy.NewFixedIntervalRetryStrategy(10*time.Millisecond, 2),
				func(attemptCtx context.Context) error {
					attempts++
					if attempts == 1 {
						<-attemptCtx.Done()
						return attemptCtx.Err()
					}
					return nil
				},
				WithPerAttemptTimeout(20*time.Millisecond),
			)
			require.NoError(t, err)
			assert.Equal(t, 2, attempts)
		})
	})

	t.Run("panic after timeout waits for timer callback and refunds budget", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			b := NewBudget(BudgetConfig{Ratio: 1.0, MinPerSecond: 0, TTL: 10 * time.Second})
			assert.Panics(t, func() {
				_ = RetryContext(
					t.Context(),
					strategy.NewFixedIntervalRetryStrategy(time.Second, 3),
					func(attemptCtx context.Context) error {
						<-attemptCtx.Done()
						panic("handler crashed after timeout")
					},
					WithBudget(b),
					WithPerAttemptTimeout(20*time.Millisecond),
				)
			})
			assert.True(t, b.Allows(), "budget must be refunded even if fn panics after timeout")
		})
	})
}

type cancelOnNextStrategy struct {
	cancel context.CancelFunc
}

func (s *cancelOnNextStrategy) Next() (time.Duration, bool) { return 0, true }
func (s *cancelOnNextStrategy) NextWithRetries(int32) (time.Duration, bool) {
	s.cancel()
	return 0, true
}
func (s *cancelOnNextStrategy) Report(error) strategy.Strategy { return s }

type stopAfterReportStrategy struct {
	reported bool
}

func (s *stopAfterReportStrategy) Next() (time.Duration, bool) { return time.Millisecond, !s.reported }
func (s *stopAfterReportStrategy) NextWithRetries(int32) (time.Duration, bool) {
	if s.reported {
		return 0, false
	}
	return time.Millisecond, true
}
func (s *stopAfterReportStrategy) Report(err error) strategy.Strategy {
	if err != nil {
		s.reported = true
	}
	return s
}

func TestRetryContext_PerAttemptTimeoutRegressions(t *testing.T) {
	t.Parallel()

	t.Run("derived child context observes DeadlineExceeded on per-attempt timeout", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var childErr error
			attempts := 0
			err := RetryContext(
				t.Context(),
				strategy.NewFixedIntervalRetryStrategy(10*time.Millisecond, 2),
				func(attemptCtx context.Context) error {
					attempts++
					if attempts == 1 {
						child, cancel := context.WithCancel(attemptCtx)
						defer cancel()
						<-child.Done()
						childErr = child.Err()
						return childErr
					}
					return nil
				},
				WithPerAttemptTimeout(20*time.Millisecond),
			)
			require.NoError(t, err)
			assert.ErrorIs(t, childErr, context.DeadlineExceeded)
		})
	})

	t.Run("adaptive strategy updating on Report(timeoutErr) still executes the promised retry and stops afterward", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			b := NewBudget(BudgetConfig{Ratio: 1.0, MinPerSecond: 0, TTL: 10 * time.Second})
			attempts := 0
			err := RetryContext(
				t.Context(),
				&stopAfterReportStrategy{},
				func(attemptCtx context.Context) error {
					attempts++
					if attempts == 1 {
						<-attemptCtx.Done()
						return attemptCtx.Err()
					}
					// Second attempt is not aborted even if it runs past perAttemptTimeout
					// because Report(timeoutErr) exhausted further retries.
					time.Sleep(50 * time.Millisecond)
					assert.NoError(t, attemptCtx.Err())
					return nil
				},
				WithBudget(b),
				WithPerAttemptTimeout(20*time.Millisecond),
			)
			require.NoError(t, err)
			assert.Equal(t, 2, attempts)
		})
	})

	t.Run("non-timeout exit refunds budget if decide withdrew concurrently", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			b := NewBudget(BudgetConfig{Ratio: 1.0, MinPerSecond: 0, TTL: 10 * time.Second})
			b.Deposit()

			parent, cancelParent := context.WithCancel(t.Context())
			decideEntered := make(chan struct{})
			parentCanceled := make(chan struct{})

			err, timedOut, _, withdrew, _ := runAttemptWithTimeout(
				parent,
				10*time.Millisecond,
				func() (time.Duration, bool, int64, bool) {
					close(decideEntered)
					<-parentCanceled
					sec, ok := b.TryWithdraw()
					return 0, ok, sec, ok
				},
				b.Refund,
				func(attemptCtx context.Context) error {
					<-decideEntered
					cancelParent()
					close(parentCanceled)
					<-attemptCtx.Done()
					return attemptCtx.Err()
				},
			)
			require.ErrorIs(t, err, context.Canceled)
			assert.False(t, timedOut)
			assert.False(t, withdrew)
			assert.True(t, b.Allows(), "budget must be refunded on non-timeout exit")
		})
	})

	t.Run("panic inside timer decide cancels attempt and re-panics without hanging", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			assert.Panics(t, func() {
				_, _, _, _, _ = runAttemptWithTimeout(
					t.Context(),
					10*time.Millisecond,
					func() (time.Duration, bool, int64, bool) {
						panic("strategy boom")
					},
					nil,
					func(attemptCtx context.Context) error {
						<-attemptCtx.Done()
						return attemptCtx.Err()
					},
				)
			})
		})
	})

	t.Run("non-retryable business error returned after timeout is not retried and refunds budget", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			b := NewBudget(BudgetConfig{Ratio: 1.0, MinPerSecond: 0, TTL: 10 * time.Second})
			bizErr := errors.New("400 invalid argument")
			attempts := 0

			err := RetryContext(
				t.Context(),
				strategy.NewFixedIntervalRetryStrategy(10*time.Millisecond, 3),
				func(attemptCtx context.Context) error {
					attempts++
					<-attemptCtx.Done()
					return bizErr
				},
				WithBudget(b),
				WithPerAttemptTimeout(20*time.Millisecond),
				WithShouldRetry(func(err error) bool { return !errors.Is(err, bizErr) }),
			)
			assert.Same(t, bizErr, err)
			assert.Equal(t, 1, attempts)
			assert.True(t, b.Allows(), "budget must be refunded when non-retryable business error is returned after timeout")
		})
	})

	t.Run("joined business and timeout error still honors shouldRetry and refunds budget", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			b := NewBudget(BudgetConfig{Ratio: 1.0, MinPerSecond: 0, TTL: 10 * time.Second})
			bizErr := errors.New("400 invalid argument")
			attempts := 0

			err := RetryContext(
				t.Context(),
				strategy.NewFixedIntervalRetryStrategy(10*time.Millisecond, 3),
				func(attemptCtx context.Context) error {
					attempts++
					<-attemptCtx.Done()
					return errors.Join(bizErr, attemptCtx.Err())
				},
				WithBudget(b),
				WithPerAttemptTimeout(20*time.Millisecond),
				WithShouldRetry(func(err error) bool { return !errors.Is(err, bizErr) }),
			)
			require.ErrorIs(t, err, bizErr)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.Equal(t, 1, attempts)
			assert.True(t, b.Allows(), "budget must be refunded when joined non-retryable error is returned after timeout")
		})
	})

	t.Run("long backoff withdraws budget in execution window rather than before sleeping", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			// TTL 1s, MinPerSecond 1, Ratio 0: floor = 1 retry per 1s window.
			// Backoff 3s exceeds TTL; withdrawing after backoff must consume
			// the execution window's quota so b.Allows() is false right when the retry runs.
			b := NewBudget(BudgetConfig{Ratio: 0, MinPerSecond: 1, TTL: time.Second})
			attempts := 0
			var allowsAtRetry bool

			err := RetryContext(
				t.Context(),
				strategy.NewFixedIntervalRetryStrategy(3*time.Second, 2),
				func(context.Context) error {
					attempts++
					if attempts == 1 {
						return errors.New("transient")
					}
					allowsAtRetry = b.Allows()
					return nil
				},
				WithBudget(b),
			)
			require.NoError(t, err)
			assert.Equal(t, 2, attempts)
			assert.False(t, allowsAtRetry, "budget must be consumed in the execution window after long backoff")
		})
	})

	t.Run("per-attempt timeout keeps reserved budget slot so canceled attempt always retries", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			// Ratio 1.0, MinPerSecond 0: 1 deposit allows exactly 1 retry.
			// Once decide() withdraws that slot and cancels the in-flight attempt,
			// no concurrent caller may steal it and prevent the retry from executing.
			b := NewBudget(BudgetConfig{Ratio: 1.0, MinPerSecond: 0, TTL: 10 * time.Second})
			attempts := 0

			err := RetryContext(
				t.Context(),
				strategy.NewFixedIntervalRetryStrategy(50*time.Millisecond, 2),
				func(attemptCtx context.Context) error {
					attempts++
					if attempts == 1 {
						<-attemptCtx.Done()
						// Budget is already reserved by this caller; another caller cannot steal it.
						assert.False(t, b.Allows())
						return attemptCtx.Err()
					}
					return nil
				},
				WithBudget(b),
				WithPerAttemptTimeout(20*time.Millisecond),
			)
			require.NoError(t, err)
			assert.Equal(t, 2, attempts)
		})
	})
}
