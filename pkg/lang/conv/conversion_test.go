package conv_test

import (
	"math"
	"strconv"
	"testing"

	"github.com/apus-run/gala/pkg/lang/conv"
	"github.com/stretchr/testify/require"
)

func TestIntegerBoundaries(t *testing.T) {
	for _, n := range []int64{math.MinInt64, -1, 0, math.MaxInt64} {
		s := conv.Int64ToStr(n)
		require.Equal(t, strconv.FormatInt(n, 10), s)
		actual, err := conv.StrToInt64(s)
		require.NoError(t, err)
		require.Equal(t, n, actual)
		require.Equal(t, n, conv.StrToInt64D(s, 42))
	}
	for _, s := range []string{"", "9223372036854775808", "1.2"} {
		_, err := conv.StrToInt64(s)
		require.Error(t, err)
		require.EqualValues(t, 42, conv.StrToInt64D(s, 42))
	}
	_, err := conv.ToE[int]([]int{1, 2})
	require.Error(t, err)
	_, err = conv.ToE[string]([]int{1, 2})
	require.Error(t, err)
}

func TestBoolFlagsAndDebugJSON(t *testing.T) {
	require.Nil(t, conv.BoolToIntPointer(nil))
	for want, b := range []bool{false, true} {
		require.Equal(t, want, conv.BoolToInt(b))
		n := conv.BoolToIntPointer(&b)
		require.NotNil(t, n)
		require.Equal(t, want, *n)
	}
	require.JSONEq(t, `{"count":0}`, conv.DebugJsonToStr(map[string]int{"count": 0}))
	require.Empty(t, conv.DebugJsonToStr(make(chan int)))
}

func TestUnsupportedMapConversion(t *testing.T) {
	input := map[string]int{"count": 5}
	_, err := conv.ToE[int](input)
	require.Error(t, err)
	_, err = conv.ToE[string](input)
	require.Error(t, err)
}
