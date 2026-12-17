package strategy_test

import (
	"math"
	"testing"
	"time"

	"github.com/apus-run/gala/components/retry/strategy"
)

func TestExponentialIndependentRetryCounts(t *testing.T) {
	s := strategy.NewExponentialBackoffRetryStrategy(time.Second, 4*time.Second, 4)
	for _, tt := range []struct {
		retry int32
		wait  time.Duration
		ok    bool
	}{
		{4, 4 * time.Second, true}, // A reached its cap
		{1, time.Second, true},     // B starts independently
		{5, 0, false},
		{2, 2 * time.Second, true},
	} {
		if got, ok := s.NextWithRetries(tt.retry); got != tt.wait || ok != tt.ok {
			t.Fatalf("retry %d = (%s, %v), want (%s, %v)", tt.retry, got, ok, tt.wait, tt.ok)
		}
	}
	if got, ok := s.Next(); got != time.Second || !ok {
		t.Fatalf("first Next after independent lookups = (%s, %v)", got, ok)
	}
}

func TestExponentialSaturatesBeforeMultiplication(t *testing.T) {
	const initial = 1<<61 + time.Nanosecond
	s := strategy.NewExponentialBackoffRetryStrategy(initial, math.MaxInt64, 0)
	for _, n := range []int32{4, math.MaxInt32} {
		if got, ok := s.NextWithRetries(n); got != math.MaxInt64 || !ok {
			t.Fatalf("retry %d = (%s, %v), want maximum interval", n, got, ok)
		}
	}
	if got, ok := s.NextWithRetries(2); got != 2*initial || !ok {
		t.Fatalf("retry 2 = (%s, %v)", got, ok)
	}
}
