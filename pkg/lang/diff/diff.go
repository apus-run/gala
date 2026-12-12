// Package diff produces human readable diffs of strings and objects,
// mainly for debugging tests.
// 包 diff 生成人类可读的字符串与对象差异，主要用于调试测试。
package diff

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/davecgh/go-spew/spew"

	"github.com/apus-run/gala/pkg/lang/field"
)

// StringDiff diffs a and b and returns a human readable diff.
// StringDiff 比较 a 与 b，返回人类可读的差异。
func StringDiff(a, b string) string {
	ba := []byte(a)
	bb := []byte(b)
	out := []byte{}
	i := 0
	for ; i < len(ba) && i < len(bb); i++ {
		if ba[i] != bb[i] {
			break
		}
		out = append(out, ba[i])
	}
	out = append(out, []byte("\n\nA: ")...)
	out = append(out, ba[i:]...)
	out = append(out, []byte("\n\nB: ")...)
	out = append(out, bb[i:]...)
	out = append(out, []byte("\n\n")...)
	return string(out)
}

// ObjectDiff writes the two objects out as JSON and prints out the identical
// part of the objects followed by the remaining part of 'a' and finally the
// remaining part of 'b'. For debugging tests.
// ObjectDiff 将两个对象序列化为 JSON，先输出相同的部分，再依次输出 a 与 b
// 剩余的部分。用于调试测试。
func ObjectDiff(a, b any) string {
	ab, err := json.Marshal(a, json.Deterministic(true))
	if err != nil {
		panic(fmt.Sprintf("a: %v", err))
	}
	bb, err := json.Marshal(b, json.Deterministic(true))
	if err != nil {
		panic(fmt.Sprintf("b: %v", err))
	}
	return StringDiff(string(ab), string(bb))
}

// ObjectGoPrintDiff is like ObjectDiff, but uses go-spew to print the
// objects, which shows absolutely everything by recursing into every single
// pointer (go's %#v formatters OTOH stop at a certain point). This is needed
// when you can't figure out why reflect.DeepEqual is returning false and
// nothing is showing you differences. This will.
// ObjectGoPrintDiff 类似 ObjectDiff，但用 go-spew 打印对象——它会递归每个指针、
// 展示全部内容（Go 的 %#v 格式化会中途截断）。当你不明白 reflect.DeepEqual
// 为什么返回 false、又看不到差异时，用它。
func ObjectGoPrintDiff(a, b any) string {
	if summary := cycleSummary(a, b); summary != "" {
		return summary
	}
	s := spew.ConfigState{DisableMethods: true}
	return StringDiff(
		s.Sprintf("%#v", a),
		s.Sprintf("%#v", b),
	)
}

// ObjectReflectDiff returns a diff computed through reflection, without
// serializing to JSON. Cyclic inputs are compared without expanding their paths.
// ObjectReflectDiff 通过反射计算差异，不序列化为 JSON。
func ObjectReflectDiff(a, b any) string {
	if summary := cycleSummary(a, b); summary != "" {
		return summary
	}
	vA, vB := reflect.ValueOf(a), reflect.ValueOf(b)
	if reflect.TypeOf(a) != reflect.TypeOf(b) {
		return fmt.Sprintf("type A %T and type B %T do not match", a, b)
	}
	if a == nil {
		return "<no diffs>"
	}
	diffs := objectReflectDiff(field.NewPath("object"), vA, vB)
	if len(diffs) == 0 {
		return "<no diffs>"
	}
	out := []string{""}
	for _, d := range diffs {
		elidedA, elidedB := limit(d.a, d.b, 80)
		out = append(out,
			fmt.Sprintf("%s:", d.path),
			fmt.Sprintf("  a: %s", elidedA),
			fmt.Sprintf("  b: %s", elidedB),
		)
	}
	return strings.Join(out, "\n")
}

// limit:
// 1. stringifies aObj and bObj
// 2. elides identical prefixes if either is too long
// 3. elides remaining content from the end if either is too long
// limit 做三件事：
//  1. 将 aObj 与 bObj 转为字符串
//  2. 任一过长时省略相同的前缀
//  3. 仍过长时从末尾截断省略
func limit(aObj, bObj any, max int) (string, string) {
	elidedPrefix := ""
	elidedASuffix := ""
	elidedBSuffix := ""
	a, b := fmt.Sprintf("%#v", aObj), fmt.Sprintf("%#v", bObj)

	if aObj != nil && bObj != nil {
		if aType, bType := fmt.Sprintf("%T", aObj), fmt.Sprintf("%T", bObj); aType != bType {
			a = fmt.Sprintf("%s (%s)", a, aType)
			b = fmt.Sprintf("%s (%s)", b, bType)
		}
	}

	for {
		switch {
		case len(a) > max && len(a) > 4 && len(b) > 4 && a[:4] == b[:4]:
			// a is too long, b has data, and the first several characters are the same
			// a 过长、b 有内容且前几个字符相同
			elidedPrefix = "..."
			a = a[2:]
			b = b[2:]

		case len(b) > max && len(b) > 4 && len(a) > 4 && a[:4] == b[:4]:
			// b is too long, a has data, and the first several characters are the same
			// b 过长、a 有内容且前几个字符相同
			elidedPrefix = "..."
			a = a[2:]
			b = b[2:]

		case len(a) > max:
			a = a[:max]
			elidedASuffix = "..."

		case len(b) > max:
			b = b[:max]
			elidedBSuffix = "..."

		default:
			// both are short enough
			// 两者都足够短
			return elidedPrefix + a + elidedASuffix, elidedPrefix + b + elidedBSuffix
		}
	}
}

// A recursive formatter can overflow its stack on a cyclic map or slice.
func cycleSummary(a, b any) string {
	path := make(map[reference]bool)
	if !hasCycle(reflect.ValueOf(a), path) && !hasCycle(reflect.ValueOf(b), path) {
		return ""
	}
	if reflect.DeepEqual(a, b) {
		return "<no diffs>"
	}
	return "<cyclic values differ>"
}

// Track only the active path. Shared, acyclic children are ordinary values.
type reference struct {
	typ    reflect.Type
	ptr    uintptr
	length int
}

func hasCycle(v reflect.Value, path map[reference]bool) bool {
	switch v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice:
		if v.IsNil() {
			return false
		}
		ref := reference{typ: v.Type(), ptr: v.Pointer()}
		if v.Kind() == reflect.Slice {
			ref.length = v.Len()
		}
		if path[ref] {
			return true
		}
		path[ref] = true
		defer delete(path, ref)
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		return hasCycle(v.Elem(), path)
	case reflect.Struct:
		for _, field := range v.Fields() {
			if hasCycle(field, path) {
				return true
			}
		}
	case reflect.Map:
		it := v.MapRange()
		for it.Next() {
			if hasCycle(it.Key(), path) || hasCycle(it.Value(), path) {
				return true
			}
		}
	case reflect.Array, reflect.Slice:
		for i := range v.Len() {
			if hasCycle(v.Index(i), path) {
				return true
			}
		}
	}
	return false
}

type diff struct {
	path *field.Path
	a, b any
}

type orderedDiffs []diff

// Len implements sort.Interface | 实现 sort.Interface.
func (d orderedDiffs) Len() int { return len(d) }

// Swap implements sort.Interface | 实现 sort.Interface.
func (d orderedDiffs) Swap(i, j int) { d[i], d[j] = d[j], d[i] }

// Less implements sort.Interface, ordering diffs by field path | 实现 sort.Interface，按字段路径排序.
func (d orderedDiffs) Less(i, j int) bool {
	a, b := d[i].path.String(), d[j].path.String()
	return a < b
}

func objectReflectDiff(path *field.Path, a, b reflect.Value) []diff {
	// Interface fields may hold entirely different concrete types.
	if a.Type() != b.Type() {
		return []diff{{path: path, a: a.Interface(), b: b.Interface()}}
	}
	switch a.Kind() {
	case reflect.Struct:
		var changes []diff
		for i := range a.Type().NumField() {
			if !a.Type().Field(i).IsExported() {
				if reflect.DeepEqual(a.Interface(), b.Interface()) {
					continue
				}
				return []diff{{path: path, a: fmt.Sprintf("%#v", a), b: fmt.Sprintf("%#v", b)}}
			}
			if sub := objectReflectDiff(path.Child(a.Type().Field(i).Name), a.Field(i), b.Field(i)); len(sub) > 0 {
				changes = append(changes, sub...)
			}
		}
		return changes
	case reflect.Ptr, reflect.Interface:
		if a.IsNil() || b.IsNil() {
			switch {
			case a.IsNil() && b.IsNil():
				return nil
			case a.IsNil():
				return []diff{{path: path, a: nil, b: b.Interface()}}
			default:
				return []diff{{path: path, a: a.Interface(), b: nil}}
			}
		}
		return objectReflectDiff(path, a.Elem(), b.Elem())
	case reflect.Chan:
		if !reflect.DeepEqual(a.Interface(), b.Interface()) {
			return []diff{{path: path, a: a.Interface(), b: b.Interface()}}
		}
		return nil
	case reflect.Slice:
		lA, lB := a.Len(), b.Len()
		l := min(lB, lA)
		if lA == lB && lA == 0 {
			if a.IsNil() != b.IsNil() {
				return []diff{{path: path, a: a.Interface(), b: b.Interface()}}
			}
			return nil
		}
		var diffs []diff
		for i := range l {
			if !reflect.DeepEqual(a.Index(i), b.Index(i)) {
				diffs = append(diffs, objectReflectDiff(path.Index(i), a.Index(i), b.Index(i))...)
			}
		}
		for i := l; i < lA; i++ {
			diffs = append(diffs, diff{path: path.Index(i), a: a.Index(i), b: nil})
		}
		for i := l; i < lB; i++ {
			diffs = append(diffs, diff{path: path.Index(i), a: nil, b: b.Index(i)})
		}
		return diffs
	case reflect.Map:
		if reflect.DeepEqual(a.Interface(), b.Interface()) {
			return nil
		}
		// A non-reflexive key (e.g. NaN) cannot be looked up again.
		// Use the iterator's value and compare only matching keys.
		var missing []diff
		left := a.MapRange()
		for left.Next() {
			k, v := left.Key(), left.Value()
			other := b.MapIndex(k)
			if !other.IsValid() {
				missing = append(missing, diff{path: path.Key(fmt.Sprint(k.Interface())), a: v.Interface()})
			} else if !reflect.DeepEqual(v.Interface(), other.Interface()) {
				missing = append(missing, objectReflectDiff(path.Key(fmt.Sprint(k.Interface())), v, other)...)
			}
		}
		right := b.MapRange()
		for right.Next() {
			k := right.Key()
			if !a.MapIndex(k).IsValid() {
				missing = append(missing, diff{path: path.Key(fmt.Sprint(k.Interface())), b: right.Value().Interface()})
			}
		}
		if len(missing) == 0 {
			missing = append(missing, diff{path: path, a: a.Interface(), b: b.Interface()})
		}
		sort.Sort(orderedDiffs(missing))
		return missing
	default:
		if reflect.DeepEqual(a.Interface(), b.Interface()) {
			return nil
		}
		return []diff{{path: path, a: a.Interface(), b: b.Interface()}}
	}
}

// ObjectGoPrintSideBySide prints a and b as textual dumps side by side,
// enabling easy visual scanning for mismatches.
// ObjectGoPrintSideBySide 将 a 与 b 的文本转储并排输出，便于目视扫描不匹配处。
func ObjectGoPrintSideBySide(a, b any) string {
	if summary := cycleSummary(a, b); summary != "" {
		return summary
	}
	s := spew.ConfigState{
		Indent: " ",
		// Extra deep spew.
		// 额外深度的 spew 转储。
		DisableMethods: true,
	}
	sA := s.Sdump(a)
	sB := s.Sdump(b)

	linesA := strings.Split(sA, "\n")
	linesB := strings.Split(sB, "\n")
	width := 0
	for _, s := range linesA {
		l := len(s)
		if l > width {
			width = l
		}
	}
	for _, s := range linesB {
		l := len(s)
		if l > width {
			width = l
		}
	}
	buf := &bytes.Buffer{}
	w := tabwriter.NewWriter(buf, width, 0, 1, ' ', 0)
	max := len(linesA)
	if len(linesB) > max {
		max = len(linesB)
	}
	for i := range max {
		var a, b string
		if i < len(linesA) {
			a = linesA[i]
		}
		if i < len(linesB) {
			b = linesB[i]
		}
		fmt.Fprintf(w, "%s\t%s\n", a, b)
	}
	w.Flush()
	return buf.String()
}
