package safego

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPoolZeroValue(t *testing.T) {
	var p Pool
	var order []int
	for i := range 4 {
		p.Add(func() error {
			order = append(order, i)
			return nil
		})
	}
	require.NoError(t, p.Exec(t.Context()))
	require.Equal(t, []int{0, 1, 2, 3}, order)
}

func TestNewPool(t *testing.T) {
	tests := []struct {
		name    string
		size    int
		wantErr bool
	}{
		{
			name:    "valid pool size",
			size:    10,
			wantErr: false,
		},
		{
			name:    "invalid pool size",
			size:    -1,
			wantErr: true,
		},
		{
			name:    "zero pool size",
			size:    0,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pool, err := NewPool(tt.size)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, pool)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, pool)
			}
		})
	}
}

func TestPool_Exec(t *testing.T) {
	t.Run("successful execution", func(t *testing.T) {
		ctx := context.Background()
		var result int

		pool, err := NewPool(2)
		assert.NoError(t, err)

		pool.Add(func() error {
			result = 1
			return nil
		})

		err = pool.Exec(ctx)
		assert.NoError(t, err)
		assert.Equal(t, 1, result)
	})

	t.Run("error execution", func(t *testing.T) {
		ctx := context.Background()
		expectedErr := errors.New("test error")

		pool, err := NewPool(2)
		assert.NoError(t, err)

		pool.Add(func() error {
			return expectedErr
		})

		err = pool.Exec(ctx)
		assert.Error(t, err)
		assert.Equal(t, expectedErr, err)
	})

	t.Run("context cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		pool, err := NewPool(2)
		assert.NoError(t, err)

		pool.Add(func() error {
			t.Error("canceled pool started a task")
			return nil
		})

		err = pool.Exec(ctx)
		assert.Error(t, err)
		assert.Equal(t, context.Canceled, err)
	})
}

func TestPool_ExecAll(t *testing.T) {
	t.Run("continue on error", func(t *testing.T) {
		ctx := context.Background()
		var (
			results []int
			mutex   = sync.Mutex{}
		)

		pool, err := NewPool(2)
		assert.NoError(t, err)

		pool.Add(func() error {
			mutex.Lock()
			results = append(results, 1)
			mutex.Unlock()
			return errors.New("first error")
		})

		pool.Add(func() error {
			mutex.Lock()
			results = append(results, 2)
			mutex.Unlock()
			return nil
		})

		err = pool.ExecAll(ctx)
		assert.Error(t, err)
		assert.ElementsMatch(t, []int{1, 2}, results)
	})
}

func TestPoolBoundedExecution(t *testing.T) {
	for _, size := range []int{1, 4, 8} {
		p, err := NewPool(size)
		require.NoError(t, err)
		started := make(chan struct{}, 5)
		release := make(chan struct{})
		var active, total atomic.Int32
		for range 5 {
			p.Add(func() error {
				total.Add(1)
				if active.Add(1) > int32(size) {
					t.Error("concurrency limit exceeded")
				}
				started <- struct{}{}
				<-release
				active.Add(-1)
				return nil
			})
		}
		done := make(chan error, 1)
		go func() { done <- p.Exec(t.Context()) }()
		for range min(size, 5) {
			<-started
		}
		close(release)
		require.NoError(t, <-done)
		require.Zero(t, active.Load())
		require.EqualValues(t, 5, total.Load())
	}
}

func TestPoolFailureAndReuse(t *testing.T) {
	p, err := NewPool(1)
	require.NoError(t, err)
	first := errors.New("first")
	p.Add(func() error { panic(first) })
	p.Add(func() error { t.Error("started after failure"); return nil })
	require.ErrorIs(t, p.Exec(t.Context()), first)

	p.Add(func() error { return first })
	p.Add(func() error { return fmt.Errorf("second: %w", context.Canceled) })
	require.ErrorIs(t, p.ExecAll(t.Context()), first)
	require.NoError(t, p.Exec(t.Context()))
}

func TestPoolConcurrentBatches(t *testing.T) {
	p, err := NewPool(2)
	require.NoError(t, err)
	started := make(chan struct{})
	release := make(chan struct{})
	p.Add(func() error {
		close(started)
		<-release
		return nil
	})
	done := make(chan error, 1)
	go func() { done <- p.Exec(t.Context()) }()
	<-started
	next := errors.New("next batch")
	p.Add(func() error { return next })
	assert.ErrorContains(t, p.ExecAll(t.Context()), "already running")
	close(release)
	require.NoError(t, <-done)
	require.ErrorIs(t, p.Exec(t.Context()), next)
}
