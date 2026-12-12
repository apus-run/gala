package jsonexpr

import (
	"strconv"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// SQLite's json_extract converts JSON null to SQL NULL and booleans to
// integers. Inspect the type on the original document before extracting.
func (p Path) read(dialect string) (value, kind clause.Expr) {
	switch dialect {
	case "postgres":
		value = gorm.Expr("?::jsonb", p.column)
		// Keep object key "0" distinct from array index 0. The jsonb -> 0
		// operator also matches a scalar, while json -> 0 only matches arrays.
		for _, step := range p.steps {
			if step == 0 {
				value = gorm.Expr("(?::json -> ?::int)::jsonb", value, step)
			} else if _, index := step.(int); index {
				value = gorm.Expr("(? -> ?::int)", value, step)
			} else {
				value = gorm.Expr("(? -> ?::text)", value, step)
			}
		}
		return value, gorm.Expr("jsonb_typeof(?)", value)
	case "mysql":
		value = gorm.Expr("JSON_EXTRACT(?, ?)", p.column, p.argument(dialect))
		// MySQL implicitly wraps a non-array when selecting its [0] element.
		for i, step := range p.steps {
			if step == 0 {
				parent := p
				parent.steps = p.steps[:i]
				value = gorm.Expr("CASE WHEN JSON_TYPE(JSON_EXTRACT(?, ?)) = 'ARRAY' THEN ? END",
					p.column, parent.argument(dialect), value)
			}
		}
		return value, gorm.Expr("LOWER(JSON_TYPE(?))", value)
	default:
		path := p.argument(dialect)
		return gorm.Expr("json_extract(?, ?)", p.column, path), gorm.Expr("json_type(?, ?)", p.column, path)
	}
}

func (p Path) arrayLength(dialect string) clause.Expr {
	value, kind := p.read(dialect)
	var size clause.Expr
	switch dialect {
	case "postgres":
		size = gorm.Expr("jsonb_array_length(?)", value)
	case "mysql":
		size = gorm.Expr("JSON_LENGTH(?)", value)
	default:
		size = gorm.Expr("json_array_length(?, ?)", p.column, p.argument(dialect))
	}
	return gorm.Expr("CASE WHEN ? = 'array' THEN ? END", kind, size)
}

func (e expression) sql(dialect, table string) clause.Expr {
	switch e.op {
	case set, remove:
		return e.update(dialect)
	case length:
		return e.arrayLength(dialect)
	}
	value, kind := e.read(dialect)
	if e.op == exists {
		return gorm.Expr("(? IS NOT NULL)", kind)
	}
	if e.op == equal {
		switch dialect {
		case "postgres":
			return gorm.Expr("(? = ?::jsonb)", value, e.value)
		case "mysql":
			return gorm.Expr("(? = CAST(? AS JSON))", value, e.value)
		default:
			return e.sqliteEqual(kind, value)
		}
	}

	var member clause.Expr
	switch dialect {
	case "postgres":
		member = gorm.Expr("(? @> jsonb_build_array(?::jsonb))", value, e.value)
	case "mysql":
		member = gorm.Expr("CAST(? AS JSON) MEMBER OF (?)", e.value, value)
	default:
		// An inner alias matching the outer table can shadow the document
		// even in the arguments to json_each (e.g. element.value).
		if qualifier, _, ok := strings.Cut(e.column.Name, "."); ok {
			table = qualifier
		}
		alias := "element"
		if strings.EqualFold(table, alias) {
			alias = "item"
		}
		match := e.sqliteEqual(gorm.Expr("type"), gorm.Expr("atom"))
		member = gorm.Expr("EXISTS (SELECT 1 FROM json_each(?, ?) AS "+alias+" WHERE ?)", e.column, e.argument(dialect), match)
	}
	return gorm.Expr("(? = 'array' AND ?)", kind, member)
}

func (e expression) sqliteEqual(kind, value clause.Expr) clause.Expr {
	encoded := e.value
	switch encoded[0] {
	case 'n', 't', 'f':
		return gorm.Expr("(? = json_type(?))", kind, encoded)
	case '"':
		return gorm.Expr("(? = 'text' AND ? = json_extract(?, '$'))", kind, value, encoded)
	default:
		// SQLite promotes integers outside int64 to REAL. For large integer
		// IDs, compare the original JSON token before any float conversion.
		if !strings.ContainsAny(encoded, ".eE") {
			n, err := strconv.ParseInt(encoded, 10, 64)
			if err != nil || n >= 1<<53 || n <= -(1<<53) {
				if e.op == contains {
					return gorm.Expr("((json -> fullkey) = ?)", encoded)
				}
				return gorm.Expr("((? -> ?) = ?)", e.column, e.argument("sqlite"), encoded)
			}
		}
		return gorm.Expr("(? IN ('integer', 'real') AND ? = json_extract(?, '$'))", kind, value, encoded)
	}
}

func (e expression) update(dialect string) clause.Expr {
	// SQLite can create missing parents, and MySQL and PostgreSQL can append
	// out-of-range elements. Apply a common guard in the same UPDATE.
	parent := e.Path
	last := len(e.steps) - 1
	parent.steps = e.steps[:last]
	var guard clause.Expr
	if index, ok := e.steps[last].(int); ok {
		guard = gorm.Expr("? > ?", parent.arrayLength(dialect), index)
	} else {
		_, kind := parent.read(dialect)
		guard = gorm.Expr("? = 'object'", kind)
	}

	path := e.argument(dialect)
	var change clause.Expr
	switch dialect {
	case "postgres":
		if e.op == remove {
			change = gorm.Expr("(?::jsonb #- ?)", e.column, path)
		} else {
			change = gorm.Expr("jsonb_set(?::jsonb, ?, ?::jsonb)", e.column, path, e.value)
		}
		return gorm.Expr("CASE WHEN ? THEN ? ELSE ?::jsonb END", guard, change, e.column)
	case "mysql":
		if e.op == remove {
			change = gorm.Expr("JSON_REMOVE(?, ?)", e.column, path)
		} else {
			change = gorm.Expr("JSON_SET(?, ?, CAST(? AS JSON))", e.column, path, e.value)
		}
	default:
		if e.op == remove {
			change = gorm.Expr("json_remove(?, ?)", e.column, path)
		} else {
			change = gorm.Expr("json_set(?, ?, json(?))", e.column, path, e.value)
		}
	}
	return gorm.Expr("CASE WHEN ? THEN ? ELSE ? END", guard, change, e.column)
}
