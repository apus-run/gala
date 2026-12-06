package query

import (
	"errors"
	"slices"
	"strconv"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ResultColumns returns the width of a compiled SELECT before assigning names
// to its output columns by position.
// For an opaque projection, a caller's dry run skips the metadata query.
func ResultColumns(compiled *gorm.DB, dryRun bool) (int, error) {
	projection, plain := selectColumns(compiled)
	if n := len(projection.Columns); plain && n > 0 && !slices.ContainsFunc(projection.Columns, func(c clause.Column) bool {
		return c.Raw && strings.ContainsAny(c.Name, "*,")
	}) {
		return n, nil
	}
	return probeResultColumns(compiled, dryRun)
}

func probeResultColumns(compiled *gorm.DB, dryRun bool) (int, error) {
	if dryRun {
		return 0, nil
	}
	inner := strings.TrimRight(strings.TrimSpace(compiled.Statement.SQL.String()), ";")
	probe := "SELECT * FROM (" + inner + ") AS result_columns LIMIT 0"
	if compiled.Dialector.Name() == "mysql" {
		// MySQL allows duplicate column names in a parenthesized SELECT.
		probe = "(" + inner + ") LIMIT 0"
	}
	header := compiled.Session(&gorm.Session{Initialized: true})
	header.DryRun = false
	header.Statement.SQL.Reset()
	// Keep the original bindings. Let Row callbacks resolve the model and
	// route before emitting the parenthesized SQL, which starts with '('.
	const name = "gala:column_metadata"
	header.Statement.BuildClauses = []string{name}
	header.Statement.Clauses[name] = clause.Clause{Expression: clause.Expr{SQL: probe}}
	rows, err := header.Rows()
	if rows == nil {
		if err == nil {
			err = gorm.ErrInvalidData
		}
		return 0, err
	}
	var names []string
	if err == nil {
		names, err = rows.Columns()
	}
	return len(names), errors.Join(err, rows.Close())
}

func selectColumns(query *gorm.DB) (clause.Select, bool) {
	c := query.Statement.Clauses["SELECT"]
	projection, ok := c.Expression.(clause.Select)
	return projection, ok && c.Builder == nil && query.ClauseBuilders["SELECT"] == nil &&
		c.BeforeExpression == nil && c.AfterNameExpression == nil && c.AfterExpression == nil
}

// A single table's SELECT * already has unique names, even when the model
// maps only some of its columns. Ordinary MySQL counts need no metadata query.
func singleTableStar(query *gorm.DB) bool {
	stmt := query.Statement
	projection, plain := selectColumns(query)
	source, ok := stmt.Clauses["FROM"].Expression.(clause.From)
	return plain && len(projection.Columns) == 0 && stmt.TableExpr == nil &&
		ok && len(source.Tables) == 0 && len(source.Joins) == 0 && len(stmt.Joins) == 0
}

// ColumnHeader returns an empty SELECT of the given width for the first branch
// of UNION ALL. Its names identify the second branch's columns by position.
func ColumnHeader(width int) string {
	columns := make([]string, width)
	for i := range columns {
		columns[i] = "NULL AS " + ResultColumnName(i)
	}
	return "SELECT " + strings.Join(columns, ",") + " WHERE 1 = 0"
}

// ResultColumnName identifies a zero-based column returned by ColumnHeader.
func ResultColumnName(i int) string {
	return "c" + strconv.Itoa(i)
}
