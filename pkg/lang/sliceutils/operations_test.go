package sliceutils_test

import (
	"math"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/apus-run/gala/pkg/lang/sliceutils"
)

func TestNilAndEmptySlices(t *testing.T) {
	require.Equal(t, []int{}, sliceutils.Of[int]())
	require.Equal(t, []int{0, 2}, sliceutils.Of(0, 2))
	for _, input := range [][]int{nil, {}} {
		require.Equal(t, input, sliceutils.Unique(input))
		require.Equal(t, []int{}, sliceutils.Filter(input, func(int) bool { return true }))
		require.False(t, sliceutils.Contains(input, 0))
	}
	require.Nil(t, sliceutils.GroupBy([]int(nil), strconv.Itoa))
	require.Equal(t, map[string][]int{}, sliceutils.GroupBy([]int{}, strconv.Itoa))
	require.Nil(t, sliceutils.Transform(nil, strconv.Itoa))
	require.Equal(t, []string{}, sliceutils.Transform([]int{}, strconv.Itoa))
}

func TestPartitionAndFilterPreserveOrder(t *testing.T) {
	type amounts []int
	input := amounts{0, 9, -2, 4, 9, -3, 2}
	positive := func(n int) bool { return n > 0 }
	accepted, rejected := sliceutils.Partition(input, positive)
	require.Equal(t, amounts{9, 4, 9, 2}, accepted)
	require.Equal(t, amounts{0, -2, -3}, rejected)
	require.Equal(t, accepted, sliceutils.Filter(input, positive))
	require.Equal(t, rejected, sliceutils.Reject(input, positive))
	require.True(t, sliceutils.Contains(accepted, 4))
	require.False(t, sliceutils.Contains(rejected, 4))
	accepted[0], rejected[0] = 1, 2
	require.Equal(t, amounts{0, 9, -2, 4, 9, -3, 2}, input)
}

func TestFilterMapConversion(t *testing.T) {
	raw := []string{"0", "bad", "42", "-3", "42"}
	require.Equal(t, []int{0, 42, -3, 42}, sliceutils.TryFilterMap(raw, strconv.Atoi))
	got := sliceutils.FilterMap(raw, func(s string) (int, bool) {
		n, err := strconv.Atoi(s)
		return n, err == nil && n >= 0
	})
	require.Equal(t, []int{0, 42, 42}, got)
	require.Equal(t, []string{"0", "42", "42"}, sliceutils.Transform(got, strconv.Itoa))
}

func TestTransformWithErrorCheck(t *testing.T) {
	for _, tc := range []struct {
		input []string
		want  []int
	}{
		{nil, nil},
		{[]string{}, []int{}},
		{[]string{"7", "0", "-9"}, []int{7, 0, -9}},
	} {
		got, err := sliceutils.TransformWithErrorCheck(tc.input, strconv.Atoi)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}

	var seen []string
	got, err := sliceutils.TransformWithErrorCheck([]string{"7", "bad", "9"}, func(s string) (int, error) {
		seen = append(seen, s)
		return strconv.Atoi(s)
	})
	require.ErrorIs(t, err, strconv.ErrSyntax)
	require.Nil(t, got)
	require.Equal(t, []string{"7", "bad"}, seen)
}

func TestGroupAndCountNonAdjacentEvents(t *testing.T) {
	type event struct {
		tenant string
		id     int
	}
	type events []event
	input := events{{"a", 8}, {"b", 5}, {"a", 2}, {"a", 8}, {"a", 4}}
	key := func(e event) string { return e.tenant }
	grouped := sliceutils.GroupBy(input, key)
	require.Equal(t, map[string]events{
		"a": {{"a", 8}, {"a", 2}, {"a", 8}, {"a", 4}},
		"b": {{"b", 5}},
	}, grouped)
	require.Equal(t, map[string]int{"a": 4, "b": 1}, sliceutils.CountValuesBy(input, key))
	require.Equal(t, 4, sliceutils.CountBy(input, func(e event) bool { return e.tenant == "a" }))
	require.Equal(t, 2, sliceutils.Count(input, event{"a", 8}))
	require.Equal(t, map[event]int{{"a", 8}: 2, {"a", 2}: 1, {"a", 4}: 1, {"b", 5}: 1}, sliceutils.CountValues(input))
}

func TestCloneByCopiesNestedSlices(t *testing.T) {
	type batches [][]int
	clone := slices.Clone[[]int]
	require.Nil(t, sliceutils.CloneBy(batches(nil), clone))
	require.Equal(t, batches{}, sliceutils.CloneBy(batches{}, clone))
	input := batches{{1, 2}, nil, {}}
	got := sliceutils.CloneBy(input, clone)
	require.Equal(t, input, got)
	got[0][0] = 42
	got[1] = []int{3}
	require.Equal(t, batches{{1, 2}, nil, {}}, input)
}

func TestConcatDoesNotReuseInput(t *testing.T) {
	type ids []int
	left := make(ids, 2, 4)
	left[0], left[1] = 3, 1
	right := ids{1, 2}
	joined := sliceutils.Concat(left, nil, ids{}, right)
	require.Equal(t, ids{3, 1, 1, 2}, joined)
	joined[0], joined[2] = 10, 20
	require.Equal(t, ids{3, 1}, left)
	require.Equal(t, ids{1, 2}, right)
	require.Empty(t, sliceutils.Concat[ids]())
}

func TestConcatRejectsLengthOverflow(t *testing.T) {
	// Zero-sized elements let the combined length overflow without a large allocation.
	full := make([]struct{}, math.MaxInt)
	require.Panics(t, func() {
		sliceutils.Concat(full, []struct{}{{}})
	})
}

func TestDiffSortedMultisets(t *testing.T) {
	less := func(a, b int) bool { return a < b }
	for _, tc := range []struct {
		name               string
		a, b, onlyA, onlyB []int
	}{
		{"empty", nil, nil, nil, nil},
		{"identical", []int{0, 1}, []int{0, 1}, nil, nil},
		{"duplicates", []int{1, 2, 2, 5}, []int{0, 2, 3, 5, 5}, []int{1, 2}, []int{0, 3, 5}},
		{"left tail", []int{1, 2, 3}, []int{1}, []int{2, 3}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := sliceutils.Diff(tc.a, tc.b, less)
			require.Equal(t, tc.onlyA, a)
			require.Equal(t, tc.onlyB, b)
		})
	}
}

func TestNaturalSortInPlace(t *testing.T) {
	type priority int
	queue := []priority{3, -1, 2, 3, 0}
	sliceutils.NaturalSort(queue)
	require.Equal(t, []priority{-1, 0, 2, 3, 3}, queue)
	labels := []string{"beta", "alpha", "Alpha"}
	sliceutils.NaturalSort(labels)
	require.Equal(t, []string{"Alpha", "alpha", "beta"}, labels)
}
