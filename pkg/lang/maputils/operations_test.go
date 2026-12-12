package maputils_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/apus-run/gala/pkg/lang/maputils"
)

func TestValueTypesAndKeyConversion(t *testing.T) {
	type quota int
	limits := map[string]quota{"api": 0, "jobs": 8}
	boxed := maputils.ToAnyValue(limits)
	require.Equal(t, map[string]any{"api": quota(0), "jobs": quota(8)}, boxed)
	require.Equal(t, limits, maputils.TypeAssert[quota](boxed))
	require.Panics(t, func() { maputils.TypeAssert[int](boxed) })

	upper := maputils.TransformKey(limits, strings.ToUpper)
	require.Equal(t, map[string]quota{"API": 0, "JOBS": 8}, upper)
	boxed["api"] = quota(99)
	upper["JOBS"] = 77
	require.Equal(t, map[string]quota{"api": 0, "jobs": 8}, limits)

	var missing map[string]quota
	require.Nil(t, maputils.ToAnyValue(missing))
	require.Nil(t, maputils.TransformKey(missing, strings.ToUpper))
	require.Equal(t, map[string]any{}, maputils.ToAnyValue(map[string]quota{}))
	require.Equal(t, map[string]quota{}, maputils.TransformKey(map[string]quota{}, strings.ToUpper))
}

func TestConcatAndMergeOwnership(t *testing.T) {
	require.Equal(t, map[string]int{}, maputils.Concat[string, int]())
	require.Equal(t, map[string]int{}, maputils.Concat[string, int](nil))

	type config map[string]int
	defaults := config{"retries": 3, "timeout": 30}
	cloned := maputils.Concat(defaults)
	require.Equal(t, map[string]int(defaults), cloned)
	delete(cloned, "timeout")
	require.Equal(t, 30, defaults["timeout"])

	override := config{"retries": 0}
	merged := maputils.Merge(defaults, nil, override)
	require.Equal(t, config{"retries": 0, "timeout": 30}, merged)
	merged["retries"] = 5
	require.Equal(t, 3, defaults["retries"])
	require.Equal(t, 0, override["retries"])
}

func TestMapConversionPolicies(t *testing.T) {
	parse := func(id int, raw string) (string, int, error) {
		n, err := strconv.Atoi(raw)
		return "sku-" + strconv.Itoa(id), n, err
	}
	valid := map[int]string{1: "0", 2: "12"}
	want := map[string]int{"sku-1": 0, "sku-2": 12}
	got, err := maputils.TryMap(valid, parse).Get()
	require.NoError(t, err)
	require.Equal(t, want, got)

	mixed := map[int]string{1: "0", 2: "12", 3: "invalid"}
	got, err = maputils.TryMap(mixed, parse).Get()
	require.ErrorIs(t, err, strconv.ErrSyntax)
	require.Nil(t, got)
	require.Equal(t, want, maputils.TryFilterMap(mixed, parse))
	positive := maputils.FilterMap(mixed, func(id int, raw string) (string, int, bool) {
		key, n, err := parse(id, raw)
		return key, n, err == nil && n > 0
	})
	require.Equal(t, map[string]int{"sku-2": 12}, positive)
}

func TestInvertSharedValues(t *testing.T) {
	teams := map[int]string{12: "ops", 5: "sales", 3: "ops"}
	primary := maputils.InvertBy(teams, func(team string, a, b int) int {
		require.Equal(t, "ops", team)
		return min(a, b)
	})
	require.Equal(t, map[string]int{"ops": 3, "sales": 5}, primary)
	grouped := maputils.InvertGroup(teams)
	require.Len(t, grouped, 2)
	require.ElementsMatch(t, []int{3, 12}, grouped["ops"])
	require.Equal(t, []int{5}, grouped["sales"])
}

func TestIntersectByFoldsInInputOrder(t *testing.T) {
	type routes map[string]string
	levels := []routes{
		{"all": "a", "first": "b", "partial": "c"},
		{"all": "d", "partial": "e"},
		{"all": "f", "first": "g"},
	}
	got := maputils.IntersectBy(levels, func(key, old, next string) string {
		return old + "/" + next
	})
	require.Equal(t, routes{"all": "a/d/f"}, got)
	require.Equal(t, "a", levels[0]["all"])
}

func TestLoadOrStoreDefaults(t *testing.T) {
	cache := map[string]int{"existing": 0}
	v, loaded := maputils.LoadOrStore(cache, "existing", 10)
	require.True(t, loaded)
	require.Zero(t, v)
	v, loaded = maputils.LoadOrStore(cache, "new", 7)
	require.False(t, loaded)
	require.Equal(t, 7, v)

	calls := 0
	compute := func() int { calls++; return 0 }
	for _, hit := range []bool{false, true} {
		v, loaded = maputils.LoadOrStoreLazy(cache, "lazy", compute)
		require.Equal(t, hit, loaded)
		require.Zero(t, v)
	}
	require.Equal(t, map[string]int{"existing": 0, "new": 7, "lazy": 0}, cache)
	require.Panics(t, func() { maputils.LoadOrStore(nil, "key", 1) })
	require.Panics(t, func() { maputils.LoadOrStoreLazy(nil, "key", compute) })
	require.Equal(t, 1, calls)
}
