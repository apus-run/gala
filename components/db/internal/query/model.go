// Package query prepares GORM result projections, keyed writes and writer
// routing for Gala repositories and stores.
package query

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
	"gorm.io/plugin/dbresolver"

	"github.com/apus-run/gala/components/db"
)

// WithKey adds the key when GORM builds WHERE, after all scopes and model filters.
func WithKey(session *gorm.DB, key ...clause.Expression) *gorm.DB {
	q := session.Session(&gorm.Session{Initialized: true})
	addKey(q, key...)
	return q
}

func addKey(q *gorm.DB, key ...clause.Expression) {
	q.Statement.AddClause(clause.Where{})
	where := q.Statement.Clauses["WHERE"]
	previous, dialect := where.Builder, q.ClauseBuilders["WHERE"]
	where.Builder = func(c clause.Clause, b clause.Builder) {
		exprs := key
		if filters := c.Expression.(clause.Where); len(filters.Exprs) > 0 {
			filters = privateWhere(filters)
			group := gorm.Expr("(?)", clause.Clause{Expression: filters})
			exprs = append([]clause.Expression{group}, key...)
		}
		c.Expression = clause.Where{Exprs: exprs}
		c.Builder = previous
		// GORM's soft-delete guard inspects the statement after SQL generation.
		b.(*gorm.Statement).Clauses["WHERE"] = c
		if dialect != nil {
			dialect(c, b)
		} else {
			c.Build(b)
		}
	}
	q.Statement.Clauses["WHERE"] = where
	if dialect != nil {
		// A custom dialect printer normally runs before a statement's own builder.
		config := *q.Config
		config.ClauseBuilders = maps.Clone(q.ClauseBuilders)
		q.Config = &config
		config.ClauseBuilders["WHERE"] = func(c clause.Clause, b clause.Builder) {
			if c.Builder != nil {
				c.Build(b)
				return
			}
			dialect(c, b)
		}
	}
}

// KeyExists rechecks a zero-row update on the writer. A scoped aggregate can
// return one result for an empty table, so choose a physical row after scopes.
func KeyExists[T any](query *gorm.DB) (bool, error) {
	var matches []T
	var present int64
	built := false
	result := query.Find(AfterScopes(func(stmt *gorm.Statement) {
		stmt.Dest, stmt.Preloads = &matches, nil
		if stmt.SQL.Len() != 0 {
			stmt.AddError(errors.New("db: cannot recheck a model key using raw SQL"))
			return
		}
		SetSelectBuilder(stmt, func(clauses []string) {
			if len(clauses) == 0 || clauses[0] != "SELECT" {
				stmt.AddError(gorm.ErrInvalidData)
				return
			}
			delete(stmt.Clauses, "ORDER BY")
			limitOne(stmt)
			// HAVING and empty grouping sets can produce a group with zero
			// physical rows. Keep its predicates and check the group's size.
			if stmt.Clauses["GROUP BY"].Expression != nil {
				stmt.SQL.WriteString("SELECT COUNT(*) ")
			} else {
				stmt.SQL.WriteString("SELECT 1 ")
			}
			stmt.Build(clauses[1:]...)
			stmt.Dest = &present
			stmt.ReflectValue = reflect.ValueOf(&present).Elem()
			built = true
		})
	}))
	if !built && result.Error == nil {
		return false, errors.New("db: cannot recheck a model key using a replaced SELECT")
	}
	return present > 0, result.Error
}

// LimitWrite supplies the destination for a model update or delete. Joins and
// pagination select the complete target keys inside the write statement.
func LimitWrite(dest any) AfterScopes {
	return func(stmt *gorm.Statement) {
		stmt.Dest = dest
		limitWrite(stmt)
	}
}

func limitWrite(stmt *gorm.Statement) {
	tx := stmt.DB
	limit, _ := stmt.Clauses["LIMIT"].Expression.(clause.Limit)
	windowed := limit.Offset > 0 || (limit.Limit != nil && *limit.Limit >= 0)
	from, _ := stmt.Clauses["FROM"].Expression.(clause.From)
	joined := len(stmt.Joins) > 0 || len(from.Joins) > 0
	model := reflect.ValueOf(stmt.Model)
	value := reflect.Indirect(model)
	populated := model != reflect.ValueOf(stmt.Dest) &&
		(value.Kind() == reflect.Struct || value.Kind() == reflect.Slice) && !value.IsZero()
	if !windowed && !joined && !populated {
		return
	}
	if stmt.SQL.Len() != 0 {
		tx.AddError(errors.New("db: cannot determine write keys from raw SQL"))
		return
	}
	if !tx.AllowGlobalUpdate && stmt.Clauses["WHERE"].Expression == nil {
		tx.AddError(gorm.ErrMissingWhereClause)
		return
	}
	if err := stmt.Parse(stmt.Model); err != nil {
		tx.AddError(err)
		return
	}
	fields := stmt.Schema.PrimaryFields
	if len(fields) == 0 {
		tx.AddError(gorm.ErrPrimaryKeyRequired)
		return
	}
	keys := make([]clause.Column, len(fields))
	for i, field := range fields {
		keys[i] = clause.Column{Table: clause.CurrentTable, Name: field.DBName}
	}
	targets := tx.Session(&gorm.Session{Initialized: true, Logger: logger.Discard}).Clauses(dbresolver.Write)
	var selection clause.Expression
	matches := reflect.New(reflect.SliceOf(stmt.Schema.ModelType)).Interface()
	targets = targets.Find(AfterScopes(func(rows *gorm.Statement) {
		rows.Dest, rows.Preloads = matches, nil
		SetSelectBuilder(rows, func(clauses []string) {
			// Query callbacks must see the same live execution as Find. Only
			// suppress I/O once the final filters, joins and projection are known.
			dryRun := rows.DB.DryRun
			rows.DB.DryRun = true
			if rows.Table != stmt.Table || !reflect.DeepEqual(rows.TableExpr, stmt.TableExpr) {
				rows.AddError(errors.New("db: selected table differs from the write target"))
				return
			}
			if !hasPhysicalRows(rows) {
				rows.AddError(errors.New("db: joined or limited writes require ungrouped physical rows with column or arithmetic projections"))
				return
			}
			LimitForOffset(rows)
			var err error
			selection, err = projectWriteKeys(rows, keys, clauses, dryRun)
			rows.AddError(err)
		})
	}))
	if targets.Error != nil {
		tx.AddError(targets.Error)
		return
	}
	if selection == nil {
		tx.AddError(errors.New("db: cannot determine write keys from a raw or replaced SELECT"))
		return
	}
	// Find reads a slice and ignores primary-key values on a scope's Model.
	// A nonzero model passed to GORM's write callbacks would add a second,
	// unrelated key constraint. Preserve Store's actual update object and hooks.
	if populated {
		stmt.Model = reflect.New(stmt.Schema.ModelType).Interface()
	}
	delete(stmt.Clauses, "LIMIT")
	delete(stmt.Clauses, "ORDER BY")
	// Joined aliases are visible only inside the key SELECT. Normal model
	// write callbacks can still add their own predicates to the outer DML.
	delete(stmt.Clauses, "WHERE")
	delete(stmt.Clauses, "FROM")
	stmt.Joins = nil
	// The derived table lets MySQL read limited keys from the table being updated.
	addKey(tx, gorm.Expr("? IN (?)", keys, selection))
}

// Recognize columns, wildcards, arithmetic and AS aliases as row projections.
// SQL functions can be user-defined aggregates. Appending a physical key to an
// aggregate changes which rows the SELECT returns.
const (
	projectionName = "(?:[a-z_][a-z_0-9$]*|\"(?:[^\"]|\"\")+\"|`(?:[^`]|``)+`|\\[[^\\]]+\\])"
	projectionTerm = `(?:` + projectionName + `\s*\.\s*)*(?:` + projectionName + `|\*|[0-9]+(?:\.[0-9]+)?|\?|\$[0-9]+)`
	projectionItem = `[+-]?\s*` + projectionTerm + `(?:\s*[-+*/%]\s*[+-]?\s*` + projectionTerm + `)*(?:\s+AS\s+` + projectionName + `)?`
)

var rowProjection = regexp.MustCompile(`(?i)^\s*` + projectionItem + `(?:\s*,\s*` + projectionItem + `)*\s*$`)
var distinctProjection = regexp.MustCompile(`(?i)^\s*DISTINCT(?:ROW)?\b`)

func hasPhysicalRows(stmt *gorm.Statement) bool {
	c := stmt.Clauses["SELECT"]
	if stmt.Distinct || stmt.Clauses["GROUP BY"].Expression != nil || stmt.DB.ClauseBuilders["SELECT"] != nil ||
		c.Name != "SELECT" || c.Builder != nil || c.BeforeExpression != nil || c.AfterNameExpression != nil || c.AfterExpression != nil {
		return false
	}
	switch projection := c.Expression.(type) {
	case clause.Select:
		if projection.Distinct {
			return false
		}
		if !slices.ContainsFunc(projection.Columns, func(c clause.Column) bool { return c.Raw }) {
			return true
		}
	case clause.Expr, clause.NamedExpr:
	default:
		return false
	}
	// Bind subexpressions as GORM would, including parameterized Selects.
	compiled := &gorm.Statement{DB: stmt.DB, Table: stmt.Table, Context: stmt.Context, Schema: stmt.Schema}
	c.Expression.Build(compiled)
	sql := compiled.SQL.String()
	return !strings.Contains(sql, "--") && !strings.Contains(sql, "/*") &&
		!distinctProjection.MatchString(sql) && rowProjection.MatchString(sql)
}

// projectWriteKeys keeps the original ordering expressions and their ordinal
// positions. Only the physical keys cross the derived-table boundary.
func projectWriteKeys(stmt *gorm.Statement, keys []clause.Column, clauses []string, dryRun bool) (clause.Expression, error) {
	query := stmt.DB
	projection, order := stmt.Clauses["SELECT"], stmt.Clauses["ORDER BY"]
	columns, plain := projection.Expression.(clause.Select)
	implicit := plain && len(columns.Columns) == 0 && len(stmt.Selects) == 0
	from, _ := stmt.Clauses["FROM"].Expression.(clause.From)
	limit, _ := stmt.Clauses["LIMIT"].Expression.(clause.Limit)
	windowed := limit.Offset > 0 || (limit.Limit != nil && *limit.Limit >= 0)
	by, ok := order.Expression.(clause.OrderBy)
	byName := ok && by.Expression == nil && !slices.ContainsFunc(by.Columns, func(c clause.OrderByColumn) bool {
		return c.Column.Raw
	})
	if !windowed || order.Expression == nil || (implicit && byName && len(from.Joins) == 0) {
		if !windowed {
			// DISTINCT materializes MySQL's self-referencing write subquery.
			delete(stmt.Clauses, "ORDER BY")
		}
		stmt.AddClause(clause.Select{Distinct: !windowed, Columns: keys})
		stmt.Build(clauses...)
		return gorm.Expr("SELECT * FROM (?) AS target_keys", query), nil
	}

	stmt.Build(clauses...)
	width, err := ResultColumns(query, dryRun)
	if err != nil {
		return nil, err
	}
	// Keep the appended keys out of the caller's ORDER BY name resolution.
	used := strings.ToLower(stmt.SQL.String())
	prefix := "__gala_key_"
	for i := 1; strings.Contains(used, prefix); i++ {
		prefix = "__gala_key" + strconv.Itoa(i) + "_"
	}
	hidden := slices.Clone(keys)
	output := clause.Select{Columns: make([]clause.Column, len(keys))}
	for i := range hidden {
		hidden[i].Alias = prefix + strconv.Itoa(i)
		output.Columns[i] = clause.Column{Name: hidden[i].Alias}
		if width > 0 {
			output.Columns[i].Name = ResultColumnName(width + i)
		}
	}
	extra := clause.Clause{Expression: clause.Select{Columns: hidden}}
	projection.AfterExpression = gorm.Expr(", ?", extra)
	stmt.Clauses["SELECT"] = projection
	stmt.SQL.Reset()
	stmt.Vars = nil
	stmt.Build(clauses...)
	if width == 0 { // An opaque projection in DryRun has no result metadata.
		return gorm.Expr("? FROM (?) AS target_keys", output, query), nil
	}
	// The empty header exposes the physical keys by position even if a wildcard
	// produces a column with the same name. MySQL allows the ordered SELECT
	// directly in a UNION and rejects duplicate names in an intermediate table.
	source := "SELECT * FROM (?) AS ordered_rows"
	if query.Dialector.Name() == "mysql" {
		source = "(?)"
	}
	return gorm.Expr("? FROM ("+ColumnHeader(width+len(keys))+" UNION ALL "+source+") AS target_keys", output, query), nil
}

// WriteTransaction selects the writer before Begin. A multi-step operation
// needs its own savepoint when its caller catches an error and commits the outer TX.
func WriteTransaction(ctx context.Context, p db.Provider, session *gorm.DB, model *gorm.Statement, fn func(*gorm.DB) error) error {
	route := session.Session(&gorm.Session{})
	_, inTransaction := session.Statement.ConnPool.(gorm.TxCommitter)
	if !inTransaction && session.Plugins[new(dbresolver.DBResolver).Name()] != nil {
		// Begin does not execute scopes. Let them choose Table/Use in the
		// caller's real mode, then suppress the empty raw operation itself.
		route = session.Session(&gorm.Session{Initialized: true})
		dest := route.Statement.Dest
		route.Statement.Dest = AfterScopes(func(stmt *gorm.Statement) {
			stmt.Dest = dest
			stmt.DB.DryRun = true
		})
		route = route.Callback().Raw().Execute(route)
		if route.Error != nil {
			return route.Error
		}
		route.DryRun = session.DryRun
		// DBResolver gives an explicit Use or registered Table precedence.
		// An unregistered table uses the same model fallback as a normal Find.
		if route.Statement.Schema == nil {
			route.Statement.Schema = model.Schema
		}
		if route.Statement.Table == "" && route.Statement.TableExpr == nil {
			route.Statement.Table, route.Statement.TableExpr = model.Table, model.TableExpr
		}
	}
	route.DisableNestedTransaction = false
	return p.TX(ctx, func(txCtx context.Context) error {
		return fn(p.DB(txCtx))
	}, db.WithTransaction(route), db.WithMaster())
}
