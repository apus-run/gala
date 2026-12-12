package stringutils_test

import (
	"strings"
	"testing"

	"github.com/apus-run/gala/pkg/lang/stringutils"
	"github.com/stretchr/testify/require"
)

func TestEmptyAndFallback(t *testing.T) {
	for _, tc := range []struct {
		input            []string
		allEmpty, allSet bool
		first, last      string
	}{
		{nil, true, true, "", ""},
		{[]string{"", ""}, true, false, "", ""},
		{[]string{"", "prod", "", "dev", ""}, false, false, "prod", "dev"},
		{[]string{" ", "a"}, false, true, " ", "a"},
	} {
		require.Equal(t, tc.allEmpty, stringutils.AllEmpty(tc.input...))
		require.Equal(t, tc.allSet, stringutils.AllNotEmpty(tc.input...))
		require.Equal(t, !tc.allSet, stringutils.AtLeastOneEmpty(tc.input...))
		require.Equal(t, tc.first, stringutils.FirstNonEmpty(tc.input...))
		require.Equal(t, tc.last, stringutils.LastNonEmpty(tc.input...))
	}
}

func TestFormattedStrings(t *testing.T) {
	var b strings.Builder
	stringutils.WriteStrings(&b, "订单", "/", "")
	stringutils.WriteStringf(&b, "%04d", 42)
	require.Equal(t, "订单/0042", b.String())
	require.Equal(t, "-2147483648,0,2147483647", stringutils.JoinInt32(",", -2147483648, 0, 2147483647))
	require.Empty(t, stringutils.JoinInt32(","))
	require.Equal(t, "orders/", stringutils.EnsureSuffix("orders", "/"))
	require.Equal(t, "orders/", stringutils.EnsureSuffix("orders/", "/"))
	require.True(t, stringutils.MatchesAny("prod", "test", "prod"))
	require.False(t, stringutils.MatchesAny("prod", "Prod"))
	require.Equal(t, "UUID", stringutils.UpperCaseAcronyms("uUid"))
	require.Equal(t, "userId", stringutils.UpperCaseAcronyms("userId"))
	line := strings.Repeat("x", 78)
	require.Equal(t, line+"\n      end", stringutils.Wrap(line+" end "))
}

func TestTruncationAndInvalidUTF8(t *testing.T) {
	require.Equal(t, "abc", stringutils.Truncate("abcd", 3, stringutils.WordOriented{}))
	require.Empty(t, stringutils.Truncate("   word", 5, stringutils.WordOriented{}))
	require.Equal(t, "A\xff", stringutils.LongestCommonPrefixUTF8("A\xffx", "A\xffy"))
	require.Equal(t, "A", stringutils.LongestCommonPrefixUTF8("A\xff", "A\xfe"))
	require.Equal(t, "中�", stringutils.LongestCommonPrefixUTF8("中�x", "中�y"))
}
