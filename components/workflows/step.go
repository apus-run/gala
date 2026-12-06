package workflows

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/apus-run/gala/components/workflows/internal/identifier"
	"github.com/apus-run/gala/components/workflows/store"
)

type RetryPolicy struct {
	MaxAttempts int
	Backoff     func(attempt int) time.Duration
}

type stepOptions struct {
	retry   RetryPolicy
	timeout time.Duration
}

type StepOption func(*stepOptions)

func WithStepRetry(policy RetryPolicy) StepOption {
	return func(o *stepOptions) {
		if policy.MaxAttempts > 0 {
			o.retry.MaxAttempts = policy.MaxAttempts
		}
		if policy.Backoff != nil {
			o.retry.Backoff = policy.Backoff
		}
	}
}

// WithMaxTries sets the attempt limit, including the first execution.
func WithMaxTries(attempts int) StepOption {
	return WithStepRetry(RetryPolicy{MaxAttempts: attempts})
}

// WithBackoff sets the delay after an unsuccessful attempt.
func WithBackoff(backoff func(attempt int) time.Duration) StepOption {
	return WithStepRetry(RetryPolicy{Backoff: backoff})
}

// WithRetry sets the attempt limit and the base of a bounded exponential backoff.
func WithRetry(attempts int, baseDelay time.Duration) StepOption {
	policy := RetryPolicy{MaxAttempts: attempts}
	if baseDelay > 0 {
		limit := time.Duration(math.MaxInt64)
		if baseDelay <= limit/64 {
			limit = max(baseDelay*64, 5*time.Minute)
		}
		policy.Backoff = ExponentialBackoff(baseDelay, limit)
	}
	return WithStepRetry(policy)
}

// ExponentialBackoff doubles base after each attempt up to limit. A nonpositive
// base or limit yields zero delay.
func ExponentialBackoff(base, limit time.Duration) func(attempt int) time.Duration {
	limit = max(0, limit)
	base = max(0, min(base, limit))
	return func(attempt int) time.Duration {
		if attempt <= 1 || base == 0 {
			return base
		}
		shift := attempt - 1
		if shift >= 63 || base > limit>>shift {
			return limit
		}
		return base << shift
	}
}

func WithStepTimeout(timeout time.Duration) StepOption {
	return func(o *stepOptions) { o.timeout = timeout }
}

// Step adapts a business function to a single durable step. The returned handler
// can be registered as a workflow or called from a larger workflow with its Run.
// A nil function yields a nil handler, which Registry.Register rejects.
func Step[In, Out any](id string, fn func(context.Context, In) (Out, error), opts ...StepOption) func(*Run, In) (Out, error) {
	if fn == nil {
		return nil
	}
	opts = slices.Clone(opts)
	return func(run *Run, input In) (Out, error) {
		return run.Step(id, func(ctx context.Context) (Out, error) { return fn(ctx, input) }, opts...)
	}
}

func (r *Run) Step[T any](id string, fn func(context.Context) (T, error), opts ...StepOption) (T, error) {
	return step(r, r.key(store.OperationStep, id), fn, opts)
}

func (r *Run) Do(id string, fn func(context.Context) error, opts ...StepOption) error {
	if fn == nil {
		return r.replayError(fmt.Errorf("%w: step handler is required", store.ErrInvalid))
	}
	_, err := r.Step(id, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, fn(ctx)
	}, opts...)
	return err
}

func (r *Run) Now(id string) (time.Time, error) {
	return step(r, r.key(store.OperationClock, id), func(context.Context) (time.Time, error) {
		return r.now(), nil
	}, nil)
}

func (r *Run) NewID(id string) (string, error) {
	return step(r, r.key(store.OperationID, id), func(context.Context) (string, error) {
		return identifier.NewUUIDv7(), nil
	}, nil)
}

func step[T any](r *Run, key store.OperationKey, fn func(context.Context) (T, error), opts []StepOption) (T, error) {
	var zero T
	if fn == nil {
		return zero, r.replayError(fmt.Errorf("%w: step handler is required", store.ErrInvalid))
	}
	entry, found, err := r.reach(key)
	if err != nil {
		return zero, err
	}
	info := StepInfo{RunID: r.ID(), Definition: r.state.claim.Run.Definition, StepKey: key.String()}
	now := r.now()
	if found {
		switch entry.Status {
		case store.EntryComplete:
			info.Replayed, info.Attempt = true, entry.Attempts
			return replayStep[T](r, info, entry)
		case store.EntryFailed:
			return zero, stepFailure(entry)
		case store.EntryWaiting:
			if now.Before(entry.WakeAt) {
				return zero, r.suspend(entry.WakeAt)
			}
		default:
			return zero, r.replayError(fmt.Errorf("%w: invalid entry state for %s", store.ErrReplay, key))
		}
	} else {
		entry = store.Entry{Key: key, StartedAt: now}
	}

	options := stepOptions{retry: RetryPolicy{MaxAttempts: 3, Backoff: defaultBackoff}}
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	if options.timeout < 0 {
		return zero, r.replayError(fmt.Errorf("%w: step timeout is negative", store.ErrInvalid))
	}
	entry.Attempts++
	info.Attempt = entry.Attempts
	value, err := attemptStep(r, key, info, options.timeout, fn)
	if ctxErr := context.Cause(r.state.ctx); ctxErr != nil {
		return zero, ctxErr
	}
	if err == nil {
		raw, encodeErr := r.state.codec.Marshal(r.ctx, value)
		if encodeErr == nil {
			var result T
			decodeErr := r.state.codec.Unmarshal(r.ctx, raw, &result)
			if decodeErr == nil || isRetryableCodecError(decodeErr) {
				// Preserve the encoded result when only decoding needs another attempt.
				entry.Status, entry.Output, entry.Error = store.EntryComplete, raw, ""
				entry.WakeAt, entry.FinishedAt = time.Time{}, r.now()
				if err := r.record(entry); err != nil {
					return zero, err
				}
				if decodeErr != nil {
					return zero, r.codecError(fmt.Errorf("workflows: read step %s result: %w", key, decodeErr), false)
				}
				return result, nil
			}
			encodeErr = decodeErr
		}
		err = fmt.Errorf("workflows: encode step %s result: %w", key, encodeErr)
		if isRetryableCodecError(encodeErr) {
			return zero, r.codecError(err, false)
		}
	}
	if errors.Is(err, store.ErrLeaseLost) {
		return zero, r.storeError(err)
	}

	entry.Error = err.Error()
	if IsFatal(err) || entry.Attempts >= options.retry.MaxAttempts {
		entry.Status, entry.FinishedAt, entry.WakeAt = store.EntryFailed, r.now(), time.Time{}
		if err := r.record(entry); err != nil {
			return zero, err
		}
		return zero, stepFailure(entry)
	}
	delay, override := AsRetryAfter(err)
	if !override {
		delay = max(0, options.retry.Backoff(entry.Attempts))
	}
	entry.Status, entry.WakeAt, entry.FinishedAt = store.EntryWaiting, r.now().Add(delay), time.Time{}
	if err := r.record(entry); err != nil {
		return zero, err
	}
	return zero, r.suspend(entry.WakeAt)
}

func attemptStep[T any](r *Run, key store.OperationKey, info StepInfo, timeout time.Duration, fn func(context.Context) (T, error)) (any, error) {
	ctx := context.WithValue(r.ctx, attemptKey{}, Attempt{
		RunID: r.ID(), Step: key, Number: info.Attempt, IdempotencyKey: identifier.Hash(string(r.ID()), key.String()),
	})
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	invoke := chainStep(r.state.worker.stepMiddlewares, func(execCtx context.Context, _ StepInfo) (any, error) {
		return recoverResult(func() (any, error) { return fn(execCtx) })
	})
	value, err := recoverResult(func() (any, error) { return invoke(ctx, info) })
	if cause := context.Cause(ctx); cause != nil {
		return nil, errors.Join(cause, err)
	}
	return value, err
}

func replayStep[T any](r *Run, info StepInfo, entry store.Entry) (T, error) {
	var zero T
	invoke := chainStep(r.state.worker.stepMiddlewares, func(ctx context.Context, _ StepInfo) (any, error) {
		return recoverResult(func() (any, error) {
			var decoded T
			if err := r.state.codec.Unmarshal(ctx, entry.Output, &decoded); err != nil {
				return nil, r.codecError(fmt.Errorf("decode step %s: %w", entry.Key, err), true)
			}
			return decoded, nil
		})
	})
	value, err := recoverResult(func() (any, error) { return invoke(r.ctx, info) })
	if err != nil || value == nil {
		return zero, err
	}
	typed, ok := value.(T)
	if !ok {
		return zero, r.replayError(fmt.Errorf("%w: middleware returned a different type for step %s", store.ErrReplay, entry.Key))
	}
	return typed, nil
}

func stepFailure(entry store.Entry) error {
	return &StepFailedError{Key: entry.Key, Attempts: entry.Attempts, Message: entry.Error}
}

var defaultBackoff = ExponentialBackoff(time.Second, 5*time.Minute)

func (r *Run) Sleep(id string, delay time.Duration) error {
	return r.SleepUntil(id, r.now().Add(delay))
}

func (r *Run) SleepUntil(id string, at time.Time) error {
	key := r.key(store.OperationSleep, id)
	entry, found, err := r.reach(key)
	if err != nil {
		return err
	}
	if found {
		switch entry.Status {
		case store.EntryComplete:
			return nil
		case store.EntryWaiting:
		default:
			return r.replayError(fmt.Errorf("%w: invalid sleep state for %s", store.ErrReplay, key))
		}
	}
	now := r.now()
	if !found {
		entry = store.Entry{Key: key, Status: store.EntryWaiting, StartedAt: now, WakeAt: at}
	}
	if now.Before(entry.WakeAt) {
		if !found {
			if err := r.record(entry); err != nil {
				return err
			}
		}
		return r.suspend(entry.WakeAt)
	}
	entry.Status, entry.FinishedAt = store.EntryComplete, now
	return r.record(entry)
}
