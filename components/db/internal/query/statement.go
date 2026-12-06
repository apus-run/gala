package query

import (
	"slices"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Window holds the Limit and Offset explicitly requested by a repository chain.
// A nil field inherits the value supplied by the Provider's GORM scopes.
type Window struct {
	Limit, Offset *int
}

const windowKey = "gala:repository_window"

// Bind keeps the window with this execution until nested scopes have run.
func (w Window) Bind(query *gorm.DB) *gorm.DB {
	if w.Limit == nil && w.Offset == nil {
		return query
	}
	return query.Set(windowKey, w)
}

// Apply replaces the specified fields, including an explicit zero. GORM's
// default LIMIT merger treats zero as an omitted field.
func (w Window) Apply(stmt *gorm.Statement) {
	c := stmt.Clauses["LIMIT"]
	window, _ := c.Expression.(clause.Limit)
	if w.Limit != nil {
		window.Limit = w.Limit
	}
	if w.Offset != nil {
		window.Offset = *w.Offset
	}
	c.Name, c.Expression = "", window
	stmt.Clauses["LIMIT"] = c
}

// AfterScopes prepares a terminal statement after GORM has drained nested scopes
// and before model callbacks run. Pass it as the destination to a terminal method.
type AfterScopes func(*gorm.Statement)

func (prepare AfterScopes) ModifyStatement(stmt *gorm.Statement) {
	if w, ok := stmt.Settings.LoadAndDelete(windowKey); ok {
		w.(Window).Apply(stmt)
	}
	c := stmt.Clauses["WHERE"]
	if where, ok := c.Expression.(clause.Where); ok {
		c.Expression = privateWhere(where)
		stmt.Clauses["WHERE"] = c
	}
	prepare(stmt)
}

// SetSelectBuilder installs a statement-local builder from an AfterScopes
// modifier. It sees the SELECT after query callbacks, model filters and joins.
// Call stmt.Build(clauses...) to emit the dialect's SELECT with its bindings.
func SetSelectBuilder(stmt *gorm.Statement, build func(clauses []string)) {
	const name = "gala:build_select"
	clauses := stmt.BuildClauses
	stmt.BuildClauses = []string{name}
	stmt.Clauses[name] = clause.Clause{Builder: func(_ clause.Clause, _ clause.Builder) {
		stmt.BuildClauses = clauses
		build(clauses)
	}}
}

// GORM reorders leading ORs in WHERE or in a sole AND. Statement clones share
// the expression slices, including those supplied by a reusable transaction.
func privateWhere(where clause.Where) clause.Where {
	if len(where.Exprs) == 1 {
		if and, ok := where.Exprs[0].(clause.AndConditions); ok && len(and.Exprs) > 1 {
			and.Exprs = slices.Clone(and.Exprs)
			where.Exprs = []clause.Expression{and}
		}
	} else if len(where.Exprs) > 1 {
		where.Exprs = slices.Clone(where.Exprs)
	}
	return where
}
