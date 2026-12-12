package ptr_test

import (
	"testing"

	"github.com/apus-run/gala/pkg/lang/ptr"
	"github.com/stretchr/testify/require"
)

func TestPointerDefaults(t *testing.T) {
	var absent *int
	zero := ptr.Of(0)
	require.Equal(t, 7, ptr.FromOrDefault(absent, 7))
	require.Zero(t, ptr.FromOrDefault(zero, 7))
	require.Zero(t, ptr.Indirect(absent))
	require.Equal(t, 3, ptr.Indirect(ptr.Of(3)))
	require.Equal(t, 7, ptr.IndirectOr(absent, 7))
	require.Zero(t, ptr.IndirectOr(zero, 7))
	require.True(t, ptr.IsNotNil(zero))
	require.False(t, ptr.IsNotNil(absent))
	require.True(t, ptr.IsNull(absent))
	require.False(t, ptr.IsNull(zero))
	require.True(t, ptr.IsNull[any](nil))
	require.Panics(t, func() { ptr.AllPtrFieldsNil(nil) })
}
func TestConvIntPtr(t *testing.T) {
	type code int16
	v := code(-42)
	n := ptr.ConvIntPtr[code, int64](&v)
	require.Equal(t, int64(-42), *n)
	*n = 1
	require.Equal(t, code(-42), v)
	require.Nil(t, ptr.ConvIntPtr[code, int64](nil))
}
