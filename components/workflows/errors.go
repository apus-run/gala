package workflows

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/apus-run/gala/components/workflows/store"
)

var (
	ErrLeaseLost        = store.ErrLeaseLost
	ErrReplay           = store.ErrReplay
	ErrNotFound         = errors.New("workflows: run not found")
	ErrNotReady         = errors.New("workflows: result is pending")
	ErrRunFailed        = errors.New("workflows: run failed")
	ErrRunCancelled     = errors.New("workflows: run cancelled")
	ErrPurged           = errors.New("workflows: run data was purged")
	ErrDefinition       = errors.New("workflows: definition does not match")
	ErrCodecUnavailable = errors.New("workflows: codec is unavailable")
	// ErrCodecIO marks a recoverable payload I/O failure.
	ErrCodecIO     = errors.New("workflows: codec I/O failed")
	ErrWaitTimeout = errors.New("workflows: wait timed out")
	errSuspended   = errors.New("workflows: execution suspended")
)

func isRetryableCodecError(err error) bool {
	return !IsFatal(err) && (errors.Is(err, ErrCodecIO) || errors.Is(err, ErrCodecUnavailable) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled))
}

type ContinuedError struct {
	RunID     RunID
	NextRunID RunID
}

func (e *ContinuedError) Error() string {
	return fmt.Sprintf("workflows: run %s continued as %s", e.RunID, e.NextRunID)
}

type RunError struct {
	RunID   RunID
	Status  Status
	Message string
}

func (e *RunError) Error() string {
	return fmt.Sprintf("workflows: run %s %s: %s", e.RunID, e.Status, e.Message)
}

func (e *RunError) Unwrap() error {
	if e.Status == StatusCancelled {
		return ErrRunCancelled
	}
	return ErrRunFailed
}

type StepFailedError struct {
	Key      store.OperationKey
	Attempts int
	Message  string
}

func (e *StepFailedError) Error() string {
	return fmt.Sprintf("workflows: step %s failed after %d attempt(s): %s", e.Key, e.Attempts, e.Message)
}

type fatalError struct{ error }

func (e *fatalError) Unwrap() error { return e.error }

func Fatal(err error) error {
	if err == nil {
		return nil
	}
	return &fatalError{err}
}

func IsFatal(err error) bool {
	_, ok := errors.AsType[*fatalError](err)
	return ok
}

type retryError struct {
	error
	delay time.Duration
}

func (e *retryError) Unwrap() error { return e.error }

func RetryAfter(err error, delay time.Duration) error {
	if err == nil {
		return nil
	}
	return &retryError{error: err, delay: max(0, delay)}
}

// AsRetryAfter reports the delay requested by RetryAfter in an error chain.
func AsRetryAfter(err error) (time.Duration, bool) {
	if retry, ok := errors.AsType[*retryError](err); ok {
		return retry.delay, true
	}
	return 0, false
}

func IsSuspended(err error) bool {
	switch err := err.(type) {
	case *fatalError:
		return false
	case interface{ Unwrap() []error }:
		causes := err.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !IsSuspended(cause) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return IsSuspended(err.Unwrap())
	default:
		return err == errSuspended
	}
}
