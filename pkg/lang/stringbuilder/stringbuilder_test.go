package stringbuilder_test

import (
	"testing"

	"github.com/apus-run/gala/pkg/lang/stringbuilder"
	"github.com/stretchr/testify/require"
)

func TestBuilderWritesAndReuse(t *testing.T) {
	b := stringbuilder.NewStringBuilder()
	b.Grow(64)
	b.WriteLeadingString("SELECT")
	b.WriteLeadingString("id")
	b.WriteRune(',')
	b.WriteString("名称")
	n, err := b.Write([]byte(" FROM 订单"))
	require.NoError(t, err)
	require.Equal(t, len(" FROM 订单"), n)
	statement := b.String()
	require.Equal(t, "SELECT id,名称 FROM 订单", statement)
	b.Reset()
	require.Empty(t, b.String())
	b.WriteStrings(nil, ",")
	b.WriteStrings([]string{"", "a", "", "b", ""}, ",")
	require.Equal(t, "a,b", b.String())
	b.Reset()
	b.WriteStrings([]string{"x", "y"}, " / ")
	require.Equal(t, "x / y", b.String())
	require.Equal(t, "SELECT id,名称 FROM 订单", statement)
}
