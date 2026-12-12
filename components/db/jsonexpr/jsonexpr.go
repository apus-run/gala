// Package jsonexpr builds JSON predicates and atomic column updates for
// SQLite, MySQL and PostgreSQL. Expressions are immutable and reusable.
// 包 jsonexpr 提供可复用的 JSON 查询条件和原子列更新表达式。
package jsonexpr

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/apus-run/gala/pkg/sqljson"
)

// Path identifies a JSON column or a value within it.
// Path 表示 JSON 列或其中的一个值。
type Path struct {
	column clause.Column
	steps  []any
	err    error
}

var columnName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*(\.[a-zA-Z_][a-zA-Z0-9_]*)?$`)

// At starts at a column and follows string keys and zero-based int indexes.
// For example, At("data", "items", 0, "sku"). A dot in a key is literal.
// Errors surface when the statement is built.
// At 接收列名、字符串键和从零开始的 int 下标，键中的点按原文处理。
func At(column string, steps ...any) Path {
	p := Path{column: clause.Column{Name: column}, steps: make([]any, len(steps))}
	for i, step := range steps {
		switch v := step.(type) {
		case string:
			if v == "" || !utf8.ValidString(v) || strings.ContainsAny(v, "\"\\") || strings.IndexFunc(v, unicode.IsControl) >= 0 {
				p.err = fmt.Errorf("jsonexpr: invalid key at step %d", i)
				return p
			}
		case int:
			if v < 0 || v > 1<<31-1 {
				p.err = fmt.Errorf("jsonexpr: invalid index at step %d", i)
				return p
			}
		default:
			p.err = fmt.Errorf("jsonexpr: expected string or int at step %d, got %T", i, v)
			return p
		}
		p.steps[i] = step
	}
	return p
}

type operation uint8

const (
	exists operation = iota
	equal
	contains
	length
	set
	remove
)

type expression struct {
	Path
	op    operation
	value string
}

// Exists matches a present value, including JSON null.
// Exists 判断路径是否存在，JSON null 也算存在。
func (p Path) Exists() clause.Expression { return expression{Path: p, op: exists} }

// Equal compares a JSON scalar. A nil argument matches JSON null.
// Equal 比较 JSON 标量，nil 匹配 JSON null。
func (p Path) Equal(value any) clause.Expression { return p.withValue(equal, value) }

// Contains tests direct membership of a scalar in a JSON array.
// Contains 判断数组是否直接包含指定标量。
func (p Path) Contains(value any) clause.Expression { return p.withValue(contains, value) }

// Length returns the array length or SQL NULL for other values.
// Use gorm.Expr("? >= ?", path.Length(), n) to compare it.
// Length 返回数组长度，其他值返回 SQL NULL。
func (p Path) Length() clause.Expression { return expression{Path: p, op: length} }

// Set adds or replaces an object member or replaces an existing array element.
// The parent must exist. A nil value writes JSON null.
// Set 在已有对象中增改键，或替换已有数组元素。nil 写入 JSON null。
func (p Path) Set(value any) clause.Expression { return p.withValue(set, value) }

// Remove deletes an object member or array element. Missing paths are ignored.
// Remove 删除对象键或数组元素，路径不存在时保留原值。
func (p Path) Remove() clause.Expression { return expression{Path: p, op: remove} }

func (p Path) withValue(op operation, value any) expression {
	// Snapshot the argument now, including mutable maps and slices.
	encoded, err := sqljson.New(value).Value()
	if err != nil {
		p.err = fmt.Errorf("jsonexpr: encode value: %w", err)
		return expression{Path: p, op: op}
	}
	// New always creates a valid column, whose driver value is JSON text.
	data := encoded.(string)
	if op != set && (data[0] == '{' || data[0] == '[') {
		p.err = errors.New("jsonexpr: comparison requires a JSON scalar")
	}
	return expression{Path: p, op: op, value: data}
}

func (e expression) Build(b clause.Builder) {
	stmt, ok := b.(*gorm.Statement)
	switch {
	case e.err != nil:
		b.AddError(e.err)
	case !columnName.MatchString(e.column.Name):
		b.AddError(errors.New("jsonexpr: invalid column name"))
	case (e.op == set || e.op == remove) && len(e.steps) == 0:
		b.AddError(errors.New("jsonexpr: update requires a key or index"))
	case !ok:
		b.AddError(gorm.ErrUnsupportedDriver)
	default:
		dialect := stmt.Dialector.Name()
		if dialect != "sqlite" && dialect != "mysql" && dialect != "postgres" {
			b.AddError(gorm.ErrUnsupportedDriver)
			return
		}
		// json_each has its own value, key, type and id columns. Bind an
		// unqualified name to the outer table in this correlated subquery.
		if dialect == "sqlite" && e.op == contains && stmt.Table != "" && !strings.Contains(e.column.Name, ".") {
			e.column.Table = clause.CurrentTable
		}
		e.sql(dialect, stmt.Table).Build(b)
	}
}

// Both the path and the value are parameters. Only the column is an identifier.
func (p Path) argument(dialect string) any {
	if dialect == "postgres" {
		parts := make([]string, len(p.steps))
		for i, step := range p.steps {
			parts[i] = fmt.Sprint(step)
		}
		return clause.Expr{SQL: "ARRAY[?]::text[]", Vars: []any{parts}, WithoutParentheses: true}
	}
	var path strings.Builder
	path.WriteByte('$')
	for _, step := range p.steps {
		switch v := step.(type) {
		case string:
			path.WriteString(`."`)
			path.WriteString(v)
			path.WriteByte('"')
		case int:
			path.WriteByte('[')
			path.WriteString(strconv.Itoa(v))
			path.WriteByte(']')
		}
	}
	return path.String()
}
