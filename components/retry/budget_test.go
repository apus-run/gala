package retry

import (
	"math"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewBudget_DefaultsAndInvalidConfig(t *testing.T) {
	t.Parallel()

	t.Run("zero config falls back to defaults", func(t *testing.T) {
		t.Parallel()
		b := NewBudget(BudgetConfig{})
		assert.Equal(t, defaultBudgetRatio, b.ratio)
		assert.Equal(t, float64(defaultBudgetMinPerSecond*10), b.floor)
		assert.Len(t, b.slots, 10)
		assert.True(t, b.Allows())
	})

	t.Run("negative and NaN ratio treated as zero, both zero falls back to defaults", func(t *testing.T) {
		t.Parallel()
		b := NewBudget(BudgetConfig{Ratio: math.NaN(), MinPerSecond: -5, TTL: 300 * time.Millisecond})
		assert.Equal(t, defaultBudgetRatio, b.ratio)
		assert.Equal(t, float64(defaultBudgetMinPerSecond), b.floor)
		assert.Len(t, b.slots, 1)
	})

	t.Run("negative ratio with positive MinPerSecond keeps ratio zero", func(t *testing.T) {
		t.Parallel()
		b := NewBudget(BudgetConfig{Ratio: -0.5, MinPerSecond: 2, TTL: 1500 * time.Millisecond})
		assert.Equal(t, 0.0, b.ratio)
		assert.Equal(t, 4.0, b.floor) // ceil(1.5s) = 2s, 2*2 = 4
		assert.Len(t, b.slots, 2)
	})
}

func TestBudget_RatioFloorWindowAndRefund(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	b := newBudget(BudgetConfig{
		Ratio:        0.2,
		MinPerSecond: 1,
		TTL:          2 * time.Second,
	}, func() time.Time { return now })

	// Floor allows 1 * 2 = 2 retries with zero deposits.
	assert.True(t, b.Allows())
	sec1, ok := b.TryWithdraw()
	require.True(t, ok)
	sec2, ok := b.TryWithdraw()
	require.True(t, ok)
	assert.Equal(t, int64(0), sec1)
	assert.Equal(t, int64(0), sec2)
	assert.False(t, b.Allows())
	_, ok = b.TryWithdraw()
	assert.False(t, ok)

	// Refund restores 1 retry.
	b.Refund(sec2)
	assert.True(t, b.Allows())
	// Refunding negative second is a no-op.
	b.Refund(-1)

	// 5 deposits add 0.2 * 5 = 1 more retry (total capacity = 2 floor + 1 ratio = 3; 1 already used -> 2 left).
	for range 5 {
		b.Deposit()
	}
	_, ok = b.TryWithdraw()
	require.True(t, ok)
	sec3, ok := b.TryWithdraw()
	require.True(t, ok)
	_, ok = b.TryWithdraw()
	assert.False(t, ok)

	// Advance past TTL (2s): old slots expire and refunding old slot is a no-op.
	now = now.Add(3 * time.Second)
	b.Refund(sec3)
	assert.True(t, b.Allows())
	// Floor is fresh again: 2 retries allowed.
	_, ok = b.TryWithdraw()
	require.True(t, ok)
	_, ok = b.TryWithdraw()
	require.True(t, ok)
	_, ok = b.TryWithdraw()
	assert.False(t, ok)

	// Defensive check: clock moving before start clamps to slot 0 without panic.
	now = time.Unix(1_699_999_990, 0)
	b.Deposit()
}

func TestBudget_ConcurrentRace(t *testing.T) {
	t.Parallel()

	b := NewBudget(BudgetConfig{
		Ratio:        0.5,
		MinPerSecond: 5,
		TTL:          2 * time.Second,
	})

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				b.Deposit()
				_ = b.Allows()
				if sec, ok := b.TryWithdraw(); ok {
					b.Refund(sec)
				}
			}
		}()
	}
	wg.Wait()
}
