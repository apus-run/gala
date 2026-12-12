package value_test

import (
	"errors"
	"testing"

	"github.com/apus-run/gala/pkg/lang/value"
	"github.com/stretchr/testify/require"
)

func TestNumericAndStringOperations(t *testing.T) {
	type cents int64
	values := []cents{0, -5, 3, 8}
	require.Equal(t, cents(-5), value.Min(cents(2), values...))
	require.Equal(t, cents(8), value.Max(cents(2), values...))
	lo, hi := value.MinMax(cents(2), values...)
	require.Equal(t, cents(-5), lo)
	require.Equal(t, cents(8), hi)
	for _, tc := range []struct {
		in, out int
		within  bool
	}{{-3, 0, false}, {0, 0, true}, {2, 2, true}, {5, 5, true}, {6, 5, false}} {
		require.Equal(t, tc.out, value.Clamp(tc.in, 0, 5))
		require.Equal(t, tc.within, value.Between(tc.in, 0, 5))
	}
	require.True(t, value.Less(1, 2))
	require.False(t, value.Less(2, 2))
	require.True(t, value.LessEqual(2, 2))
	require.True(t, value.Greater("z", "a"))
	require.False(t, value.Greater("a", "a"))
	require.True(t, value.GreaterEqual("a", "a"))
	require.Equal(t, cents(3), value.Add(lo, hi))
	require.Equal(t, "order-42", value.Add("order-", "42"))
	require.Equal(t, complex(3, 2), value.Add(1+3i, 2-1i))
}

func TestNilZeroAndAssertions(t *testing.T) {
	for _, v := range []any{nil, (*int)(nil), []byte(nil), map[int]int(nil), (func())(nil), (chan int)(nil)} {
		require.True(t, value.IsNil(v))
		require.False(t, value.IsNotNil(v))
	}
	for _, v := range []any{0, "", []int{}, new(int)} {
		require.True(t, value.IsNotNil(v))
	}
	require.True(t, value.IsZero([2]int{}))
	require.True(t, value.IsNotZero(new(int)))
	require.True(t, value.Equal("x", "x"))
	require.Equal(t, "first", value.Or("", "first", "second"))
	require.Zero(t, value.Or(0, 0))
	var boxed any = int64(42)
	require.Equal(t, int64(42), value.TypeAssert[int64](boxed))
	require.Panics(t, func() { value.TypeAssert[int](boxed) })
	n, ok := value.TryAssert[int](boxed)
	require.False(t, ok)
	require.Zero(t, n)
	n64, ok := value.TryAssert[int64](boxed)
	require.True(t, ok)
	require.Equal(t, int64(42), n64)
}

func TestAnyValueDocuments(t *testing.T) {
	type order struct {
		ID uint64 `json:"id"`
	}
	for _, src := range []any{`{"id":9223372036854775809}`, []byte(`{"id":9223372036854775809}`)} {
		var dst order
		require.NoError(t, (value.AnyValue{Value: src}).JSONScan(&dst))
		require.Equal(t, uint64(9223372036854775809), dst.ID)
	}
	var dst order
	require.Error(t, (value.AnyValue{Value: `{"id":`}).JSONScan(&dst))
	require.Error(t, (value.AnyValue{Value: 42}).JSONScan(&dst))
	require.Error(t, (value.AnyValue{Value: `{"id":1,"id":2}`}).JSONScan(&dst))
	require.NoError(t, (value.AnyValue{Value: `{"ID":7}`}).JSONScan(&dst))
	require.EqualValues(t, 7, dst.ID)
	cause := errors.New("read failed")
	failed := value.AnyValue{Error: cause}
	require.ErrorIs(t, failed.JSONScan(&dst), cause)
	_, err := failed.AsString()
	require.ErrorIs(t, err, cause)
	s, err := (value.AnyValue{Value: float32(1.25)}).AsString()
	require.NoError(t, err)
	require.Equal(t, "1.2500000000", s)
	_, err = (value.AnyValue{}).AsString()
	require.Error(t, err)
}
