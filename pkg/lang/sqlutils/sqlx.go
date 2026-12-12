// Package sqlutil provides helpers for binding SQL driver values.
// 包 sqlutil 提供 SQL 驱动值的绑定工具。
package sqlutil

import "database/sql/driver"

// DriverValue wraps any type T as a driver.Valuer, mainly for using custom
// types in sqlx. For example:
// DriverValue 把任意类型 T 包装为 driver.Valuer，主要用于在 sqlx 中使用自定义类型。例如：
//
//	type myCustomType struct {
//	   Field1 string
//	   Field2 int
//	}
//
// sqlutil.DriverValue(myCustomType)
func DriverValue[T any](v T) driver.Valuer {
	return value[T]{val: v}
}

// value 是一个通用的 driver.Valuer 实现，它将任意类型 T 包装为 driver.Value。
// value is a generic driver.Valuer implementation wrapping any type T.
type value[T any] struct {
	val T
}

// Value returns a driver.Value | Value 返回一个 driver.Value.
func (i value[T]) Value() (driver.Value, error) {
	return i.val, nil
}
