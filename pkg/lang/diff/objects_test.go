package diff_test

import (
	"math"
	"strings"
	"testing"

	"github.com/apus-run/gala/pkg/lang/diff"
	"github.com/stretchr/testify/require"
)

func TestObjectDiffFormats(t *testing.T) {
	a, b := map[string]int{"z": 3, "a": 1}, map[string]int{"z": 3, "a": 2}
	require.Equal(t, diff.StringDiff(`{"a":1,"z":3}`, `{"a":2,"z":3}`), diff.ObjectDiff(a, b))
	require.Panics(t, func() { diff.ObjectDiff(make(chan int), b) })
	require.Panics(t, func() { diff.ObjectDiff(a, make(chan int)) })
	text := diff.ObjectGoPrintDiff(123, 456)
	require.Contains(t, text, "A: 123")
	require.Contains(t, text, "B: 456")
	for _, swap := range []bool{false, true} {
		var left, right any = "short", []string{"much-longer", "last-line"}
		if swap {
			left, right = right, left
		}
		text := diff.ObjectGoPrintSideBySide(left, right)
		require.Contains(t, text, "short")
		require.Contains(t, text, "much-longer")
		require.Contains(t, text, "last-line")
		require.Greater(t, strings.Count(text, "\n"), 2)
	}
}

func TestReflectDiffKinds(t *testing.T) {
	type revision struct{ hidden int }
	require.Equal(t, "<no diffs>", diff.ObjectReflectDiff(revision{1}, revision{1}))
	require.Contains(t, diff.ObjectReflectDiff(revision{1}, revision{2}), "hidden")
	require.Contains(t, diff.ObjectReflectDiff(1, "1"), "do not match")
	var absent *int
	require.Equal(t, "<no diffs>", diff.ObjectReflectDiff(absent, absent))
	require.Contains(t, diff.ObjectReflectDiff(absent, new(1)), "a: <nil>")
	require.Contains(t, diff.ObjectReflectDiff(new(1), absent), "b: <nil>")
	require.Equal(t, "<no diffs>", diff.ObjectReflectDiff(new(3), new(3)))
	ch := make(chan int)
	require.Equal(t, "<no diffs>", diff.ObjectReflectDiff(ch, ch))
	require.Contains(t, diff.ObjectReflectDiff(ch, make(chan int)), "object:")
	require.Equal(t, "<no diffs>", diff.ObjectReflectDiff(nil, nil))
	require.Contains(t, diff.ObjectReflectDiff(nil, absent), "do not match")
}

func TestReflectDiffChangedTypesAndKeys(t *testing.T) {
	a, b := map[int]string{1: "same", 2: "old", 3: "remove"}, map[int]string{1: "same", 2: "new", 4: "add"}
	text := diff.ObjectReflectDiff(a, b)
	require.NotContains(t, text, "object[1]")
	for _, key := range []string{"object[2]", "object[3]", "object[4]"} {
		require.Contains(t, text, key)
	}
	type item struct{ Value any }
	text = diff.ObjectReflectDiff(item{[]int{1}}, item{42})
	require.Contains(t, text, "object.Value")
	require.Contains(t, text, "42")
}

func TestReflectDiffNonReflexiveKeys(t *testing.T) {
	nan := math.NaN()
	text := diff.ObjectReflectDiff(map[float64]int{nan: 123}, map[float64]int{nan: 456})
	require.Equal(t, 2, strings.Count(text, "object[NaN]"))
	require.Contains(t, text, "a: 123")
	require.Contains(t, text, "b: 456")
}

func TestReflectDiffCycles(t *testing.T) {
	type node struct {
		Next *node
		ID   int
	}
	a, b := &node{ID: 1}, &node{ID: 1}
	a.Next, b.Next = a, b
	require.Equal(t, "<no diffs>", diff.ObjectReflectDiff(a, b))
	b.ID++
	require.Contains(t, diff.ObjectReflectDiff(a, b), "cyclic")
	m := map[string]any{}
	m["self"] = m
	require.Contains(t, diff.ObjectReflectDiff(map[string]any{}, m), "cyclic")
	s := make([]any, 1)
	s[0] = s
	require.Equal(t, "<no diffs>", diff.ObjectReflectDiff(s, s))
	require.Equal(t, "<no diffs>", diff.ObjectGoPrintDiff(m, m))
	require.Contains(t, diff.ObjectGoPrintSideBySide(s, nil), "cyclic")
	shared := &node{ID: 1}
	text := diff.ObjectReflectDiff([]*node{shared, shared}, []*node{shared, {ID: 2}})
	require.NotContains(t, text, "cyclic")
	require.Contains(t, text, "object[1].ID:")
	require.Contains(t, text, "b: 2")

	type keyNode struct{ Self any }
	kn := &keyNode{}
	km := map[*keyNode]int{kn: 1}
	kn.Self = km
	require.Equal(t, "<no diffs>", diff.ObjectReflectDiff(km, km))
	require.Contains(t, diff.ObjectGoPrintDiff(km, map[*keyNode]int{}), "cyclic")
}

func TestReflectDiffSortsRemovedAndAddedKeys(t *testing.T) {
	// Each side contributes exactly one key, in reverse path order.
	got := diff.ObjectReflectDiff(map[string]int{"z": 1}, map[string]int{"a": 2})
	require.Equal(t, "\nobject[a]:\n  a: <nil>\n  b: 2\nobject[z]:\n  a: 1\n  b: <nil>", got)
}
