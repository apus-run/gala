package atomic_test

import (
	"sync"
	"testing"

	"github.com/apus-run/gala/pkg/lang/atomic"
	"github.com/stretchr/testify/require"
)

func TestValueContext(t *testing.T) {
	var v atomic.Value[int]
	require.Zero(t, v.Get())
	v.Set(12)
	require.Panics(t, func() { v.Context(func(int, func(int)) { panic("abort") }) })
	require.Equal(t, 12, v.Get())
	v.Context(func(n int, set func(int)) { set(n + 1) })
	require.Equal(t, 13, v.Get())
}

func TestConcurrentUpdates(t *testing.T) {
	const workers, increments = 8, 100
	v := atomic.NewValue(5)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range increments {
				v.Context(func(current int, set func(int)) { set(current + 1) })
				if v.Get() < 5 {
					t.Error("counter below initial value")
				}
			}
		})
	}
	wg.Wait()
	require.Equal(t, 5+workers*increments, v.Get())
}
