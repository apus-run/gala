package query

import (
	"math"
	"reflect"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// SelectRows applies dialect-specific pagination to the final read window.
func SelectRows(dest any) AfterScopes {
	return func(stmt *gorm.Statement) {
		stmt.Dest = dest
		LimitForOffset(stmt)
	}
}

// LimitForOffset supplies the LIMIT MySQL requires for an offset-only SELECT.
// Apply it after scopes so a later Limit(0) can still select an empty result.
func LimitForOffset(stmt *gorm.Statement) {
	window, _ := stmt.Clauses["LIMIT"].Expression.(clause.Limit)
	if window.Offset > 0 && (window.Limit == nil || *window.Limit < 0) && stmt.Dialector.Name() == "mysql" {
		limit := math.MaxInt
		stmt.AddClause(clause.Limit{Limit: &limit})
	}
}

// First reads the first matching row using the final ordering. Model rows use
// a primary-key tie-breaker. Grouped and computed results use their own order.
func First(query *gorm.DB, dest any) error {
	return query.Find(AfterScopes(func(stmt *gorm.Statement) {
		stmt.Dest = dest
		stmt.RaiseErrorOnNotFound = true
		if CanOrderByPrimaryKey(stmt) {
			stmt.AddClause(clause.OrderBy{Columns: []clause.OrderByColumn{{Column: clause.PrimaryColumn}}})
		}
		limitOne(stmt)
	})).Error
}

// CanOrderByPrimaryKey reports whether the model's primary key can order the selected rows.
func CanOrderByPrimaryKey(stmt *gorm.Statement) bool {
	if stmt.Clauses["GROUP BY"].Expression != nil || stmt.Clauses["SELECT"].Expression != nil {
		return false
	}
	if len(stmt.Selects) == 0 {
		return !stmt.Distinct || len(stmt.Omits) == 0
	}
	if stmt.Distinct {
		return false
	}
	model := stmt.Model
	if model == nil {
		model = stmt.Dest
	}
	if stmt.Parse(model) != nil {
		return false
	}
	for _, name := range stmt.Selects {
		name = strings.TrimPrefix(name, stmt.Table+".")
		if name != "*" && stmt.Schema.LookUpField(name) == nil {
			return false
		}
	}
	return true
}

func limitOne(stmt *gorm.Statement) {
	window, _ := stmt.Clauses["LIMIT"].Expression.(clause.Limit)
	if window.Limit == nil || *window.Limit != 0 {
		one := 1
		stmt.AddClause(clause.Limit{Limit: &one})
	}
}

// Pluck selects one quoted column after all scopes have supplied their
// projection, DISTINCT flag and window. GORM also accepts a model field name.
func Pluck(query *gorm.DB, field string, dest any) error {
	return pluck(query, field, dest, false)
}

// PluckFirst limits the single-column query to its first row and reports an empty result.
func PluckFirst(query *gorm.DB, field string, dest any) error {
	return pluck(query, field, dest, true)
}

func pluck(query *gorm.DB, field string, dest any, firstOnly bool) error {
	return query.Pluck(field, AfterScopes(func(stmt *gorm.Statement) {
		stmt.Dest = dest
		stmt.Preloads = nil
		if firstOnly {
			limitOne(stmt)
			stmt.RaiseErrorOnNotFound = true
		} else {
			LimitForOffset(stmt)
		}
		if stmt.Schema != nil {
			if f := stmt.Schema.LookUpField(field); f != nil {
				field = f.DBName
			}
		}
		// An explicit SELECT prevents association joins from adding model columns
		// to the scalar destination.
		stmt.AddClause(clause.Select{Expression: pluckedColumn{stmt, field}})
	})).Error
}

type pluckedColumn struct {
	stmt *gorm.Statement
	name string
}

func (c pluckedColumn) Build(b clause.Builder) {
	if c.stmt.Distinct {
		b.WriteString("DISTINCT ")
	}
	b.WriteQuoted(clause.Column{Name: c.name})
}

// Count counts the final SELECT's rows. For a page total, discard the window
// after all GORM scopes have run.
func Count[T any](query *gorm.DB, allPages bool) (int64, error) {
	return resultRows[T](query, "COUNT(*)", func(stmt *gorm.Statement) {
		if allPages {
			delete(stmt.Clauses, "LIMIT")
		}
	})
}

// Exists checks the final result window, including an explicit zero limit.
// Optional statement modifiers run after GORM scopes and before building the probe.
func Exists[T any](query *gorm.DB, prepare ...AfterScopes) (bool, error) {
	one, err := resultRows[T](query, "1", limitOne, prepare...)
	return one != 0, err
}

func resultRows[T any](query *gorm.DB, projection string, window func(*gorm.Statement), prepare ...AfterScopes) (int64, error) {
	var matches []T
	var result int64
	res := query.Find(AfterScopes(func(stmt *gorm.Statement) {
		// Run the same live query callbacks, model filters and resolver as Find.
		// GORM calls the clause builder only after it has prepared the actual SELECT.
		stmt.Dest = &matches
		stmt.Preloads = nil
		if stmt.Error != nil {
			return
		}
		for _, apply := range prepare {
			apply(stmt)
			if stmt.Error != nil {
				return
			}
		}
		if stmt.SQL.Len() != 0 {
			// Raw sessions already contain their SELECT and skip clause building.
			if stmt.Model == nil {
				stmt.Model = &matches
			}
			wrapResult(stmt, projection, &result, true)
			if projection == "1" {
				stmt.SQL.WriteString(" LIMIT 1")
			}
			return
		}
		explicitSelect := stmt.Clauses["SELECT"].Expression != nil
		SetSelectBuilder(stmt, func(clauses []string) {
			delete(stmt.Clauses, "ORDER BY")
			if !explicitSelect && len(stmt.Selects) == 0 {
				selectGroupKeys(stmt)
			}
			window(stmt)
			LimitForOffset(stmt)
			stmt.Build(clauses...)
			wrapResult(stmt, projection, &result, false)
		})
	}))
	return result, res.Error
}

// Project structured grouping keys on strict GROUP BY dialects. A raw GROUP BY
// may refer to positions in the original SELECT.
func selectGroupKeys(stmt *gorm.Statement) {
	group, ok := stmt.Clauses["GROUP BY"].Expression.(clause.GroupBy)
	if !ok || len(group.Columns) == 0 {
		return
	}
	if _, plain := selectColumns(stmt.DB); !plain {
		return
	}
	for _, column := range group.Columns {
		if column.Raw {
			return
		}
	}
	stmt.AddClause(clause.Select{Columns: group.Columns})
}

func wrapResult(stmt *gorm.Statement, projection string, dest *int64, raw bool) {
	if stmt.Error != nil {
		return
	}
	inner := stmt.SQL.String()
	if raw {
		inner = strings.TrimRight(strings.TrimSpace(inner), ";")
	}
	if stmt.Dialector.Name() == "mysql" && (raw || !singleTableStar(stmt.DB)) {
		columns := ResultColumns
		if raw {
			columns = probeResultColumns
		}
		width, err := columns(stmt.DB, stmt.DB.DryRun)
		if err != nil {
			stmt.AddError(err)
			return
		}
		if width > 1 {
			inner = ColumnHeader(width) + " UNION ALL (" + inner + ")"
		}
	}
	stmt.SQL.Reset()
	stmt.SQL.WriteString("SELECT " + projection + " FROM (")
	stmt.SQL.WriteString(inner)
	stmt.SQL.WriteString(") AS result_rows")
	stmt.Preloads = nil
	stmt.Dest = dest
	stmt.ReflectValue = reflect.ValueOf(dest).Elem()
}
