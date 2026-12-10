package retry

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apus-run/gala/components/fileserver"
	"github.com/apus-run/gala/components/retry/strategy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type trackingStrategy struct {
	intervals             map[int32]time.Duration
	replacement           strategy.Strategy
	nextCalled            int
	nextWithRetriesCalled []int32
	reported              []error
}

func (s *trackingStrategy) Next() (time.Duration, bool) {
	s.nextCalled++
	return time.Nanosecond, true
}

func (s *trackingStrategy) NextWithRetries(retries int32) (time.Duration, bool) {
	s.nextWithRetriesCalled = append(s.nextWithRetriesCalled, retries)
	if s.intervals != nil {
		interval, ok := s.intervals[retries]
		return interval, ok
	}
	return time.Nanosecond, true
}

func (s *trackingStrategy) Report(err error) strategy.Strategy {
	s.reported = append(s.reported, err)
	if s.replacement != nil {
		return s.replacement
	}
	return s
}

func TestNewRetry(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{
			name: "fixed config missing",
			cfg: Config{
				Type: "fixed",
			},
			wantErr: "retry: fixed 重试配置不能为空",
		},
		{
			name: "exponential config missing",
			cfg: Config{
				Type: "exponential",
			},
			wantErr: "retry: exponential 重试配置不能为空",
		},
		{
			name: "unknown retry type",
			cfg: Config{
				Type: "unknown",
			},
			wantErr: "retry: 未知重试类型: unknown",
		},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := NewRetry(tt.cfg)
			require.Error(t, err)
			assert.Nil(t, got)
			assert.Equal(t, tt.wantErr, err.Error())
		})
	}

	t.Run("fixed and exponential valid configs", func(t *testing.T) {
		t.Parallel()
		s1, err := NewRetry(Config{
			Type:          "fixed",
			FixedInterval: &FixedIntervalConfig{Interval: time.Millisecond, MaxRetries: 2},
		})
		require.NoError(t, err)
		require.NotNil(t, s1)

		s2, err := NewRetry(Config{
			Type:               "exponential",
			ExponentialBackoff: &ExponentialBackoffConfig{InitialInterval: time.Millisecond, MaxInterval: time.Second, MaxRetries: 2},
		})
		require.NoError(t, err)
		require.NotNil(t, s2)
	})
}

func TestRetry_ReportsResultsAndUsesExplicitRetryCount(t *testing.T) {
	t.Parallel()

	s := &trackingStrategy{}
	attempts := 0

	err := Retry(context.Background(), s, func() error {
		attempts++
		if attempts == 1 {
			return errors.New("boom")
		}
		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, 2, attempts)
	assert.Equal(t, []int32{1}, s.nextWithRetriesCalled)
	assert.Equal(t, 0, s.nextCalled)
	require.Len(t, s.reported, 2)
	assert.EqualError(t, s.reported[0], "boom")
	assert.NoError(t, s.reported[1])
}

func TestRetry_StopsBeforeFirstAttemptWhenContextCanceled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	called := 0
	err := Retry(ctx, &trackingStrategy{}, func() error {
		called++
		return nil
	})

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 0, called)
}

func TestRetry_AdaptiveStrategyCanStopFurtherRetries(t *testing.T) {
	t.Parallel()

	base := &trackingStrategy{}
	adaptive := strategy.NewAdaptiveTimeoutRetryStrategy(base, 1, 3)
	attempts := 0

	err := Retry(context.Background(), adaptive, func() error {
		attempts++
		return errors.New("still failing")
	})

	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "重试耗尽"))
	assert.Equal(t, 2, attempts)
	assert.Equal(t, []int32{1}, base.nextWithRetriesCalled)
}

func TestRetry_UsesReportedStrategyForBackoffAndExhaustion(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		replacement := &trackingStrategy{intervals: map[int32]time.Duration{
			1: 2 * time.Second,
			2: 5 * time.Second,
		}}
		initial := &trackingStrategy{intervals: map[int32]time.Duration{}, replacement: replacement}
		lastErr := errors.New("last attempt")
		failures := []error{errors.New("first attempt"), errors.New("second attempt"), lastErr}

		var attemptTimes []time.Duration
		start := time.Now()
		err := Retry(t.Context(), initial, func() error {
			i := len(attemptTimes)
			if i >= len(failures) {
				t.Fatalf("unexpected attempt %d", i+1)
			}
			attemptTimes = append(attemptTimes, time.Since(start))
			return failures[i]
		})

		assert.Equal(t, failures[:1], initial.reported)
		assert.Empty(t, initial.nextWithRetriesCalled)
		assert.Zero(t, initial.nextCalled)
		assert.Equal(t, failures[1:], replacement.reported)
		assert.Equal(t, []int32{1, 2, 3}, replacement.nextWithRetriesCalled)
		assert.Equal(t, []time.Duration{0, 2 * time.Second, 7 * time.Second}, attemptTimes)
		require.ErrorIs(t, err, lastErr)
		assert.NotEqual(t, lastErr, err, "exhaustion should wrap the last failure")
	})
}

func TestRetryWhen_FileserverRetryable(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		results []error
	}{
		{"throttled then successful", []error{fileserver.ErrThrottled, nil}},
		{"indeterminate", []error{fileserver.ErrIndeterminate}},
		{"indeterminate with unexpected EOF", []error{errors.Join(fileserver.ErrIndeterminate, io.ErrUnexpectedEOF)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &trackingStrategy{}
			calls := 0
			var checked []error
			shouldRetry := func(err error) bool {
				checked = append(checked, err)
				return fileserver.Retryable(err)
			}
			got := RetryWhen(t.Context(), s, shouldRetry, func() error {
				if calls == len(tc.results) {
					t.Fatalf("unexpected attempt %d", calls+1)
				}
				result := tc.results[calls]
				calls++
				return result
			})

			if want := tc.results[len(tc.results)-1]; got != want {
				t.Errorf("RetryWhen returned %T (%v), want original %T (%v)", got, got, want, want)
			}
			assert.Equal(t, len(tc.results), calls)
			assert.Equal(t, tc.results, s.reported)
			assert.Len(t, s.nextWithRetriesCalled, len(tc.results)-1)
			assert.Zero(t, s.nextCalled)
			require.Len(t, checked, 1, "shouldRetry calls")
			assert.Same(t, tc.results[0], checked[0], "error passed to shouldRetry")
		})
	}
}
