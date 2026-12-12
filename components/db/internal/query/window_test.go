package query_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/apus-run/gala/components/db/internal/query"
)

func TestWindowOverridesNestedScopes(t *testing.T) {
	p := batchProvider(t)
	g := p.DB(t.Context())
	rows := []dialectRow{{ID: 1, Name: "pending"}, {ID: 2, Name: "pending"}, {ID: 3, Name: "paid"}, {ID: 4, Name: "void"}}
	require.NoError(t, g.Create(&rows).Error)
	for _, tc := range []struct {
		name   string
		window query.Window
		want   []dialectRow
	}{
		{"inherit", query.Window{}, rows[1:3]},
		{"zero limit", query.Window{Limit: new(0)}, []dialectRow{}},
		{"zero offset", query.Window{Offset: new(0)}, rows[:2]},
		{"replace both", query.Window{Limit: new(1), Offset: new(2)}, rows[2:3]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := g.Model(&dialectRow{}).Order("id").Scopes(func(tx *gorm.DB) *gorm.DB {
				return tx.Scopes(func(inner *gorm.DB) *gorm.DB { return inner.Limit(2).Offset(1) })
			})
			var got []dialectRow
			require.NoError(t, tc.window.Bind(q).Find(query.SelectRows(&got)).Error)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestScalarProjectionUsesFinalWindow(t *testing.T) {
	g, pool := openMySQLQueryDB(t)
	seedDialectRows(t, pool)
	var names []string
	q := g.Model(&dialectRow{}).Select("id").Order("name").Distinct()
	require.NoError(t, query.Pluck(q, "Name", &names))
	require.Equal(t, []string{"alpha", "middle", "zulu"}, names)
	require.Len(t, pool.queries, 1)
	require.Contains(t, pool.queries[0], "DISTINCT `name`")
	var first string
	q = g.Model(&dialectRow{}).Order("id").Offset(1)
	require.NoError(t, query.PluckFirst(q, "Name", &first))
	require.Equal(t, "zulu", first)
	q = g.Model(&dialectRow{}).Limit(0)
	require.ErrorIs(t, query.PluckFirst(q, "Name", &first), gorm.ErrRecordNotFound)
	// A table without a Go model has no schema to map field names.
	names = nil
	require.NoError(t, query.Pluck(g.Table("dialect_rows").Where("id = ?", 1), "name", &names))
	require.Equal(t, []string{"middle"}, names)
}

func TestCountAndExistsRespectErrorsAndGrouping(t *testing.T) {
	p := batchProvider(t)
	g := p.DB(t.Context())
	require.NoError(t, g.Create(&[]dialectRow{{Name: "a1"}, {Name: "a2"}, {Name: "b"}}).Error)
	n, err := query.Count[dialectRow](g.Model(&dialectRow{}).Group("substr(name,1,1)"), false)
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	denied := errors.New("scope denied")
	ok, err := query.Exists[dialectRow](g.Model(&dialectRow{}), func(s *gorm.Statement) { s.AddError(denied) }, func(*gorm.Statement) { t.Fatal("continued after rejection") })
	require.ErrorIs(t, err, denied)
	require.False(t, ok)
	// Failure while rendering a predicate must not be converted into a zero count.
	q := g.Model(&dialectRow{}).Where(rejectPredicate{denied})
	n, err = query.Count[dialectRow](q, true)
	require.ErrorIs(t, err, denied)
	require.Zero(t, n)
}

type rejectPredicate struct{ err error }

func (p rejectPredicate) Build(b clause.Builder) { b.AddError(p.err) }

func TestReadDoesNotReorderCallerPredicates(t *testing.T) {
	p := batchProvider(t)
	g := p.DB(t.Context())
	require.NoError(t, g.Create(&[]dialectRow{{Name: "a"}, {Name: "b"}, {Name: "c"}}).Error)
	for _, wrapped := range []bool{false, true} {
		terms := []clause.Expression{clause.Or(clause.Eq{Column: "name", Value: "b"}), clause.Eq{Column: "name", Value: "a"}}
		filter := clause.Where{Exprs: terms}
		if wrapped {
			filter = clause.Where{Exprs: []clause.Expression{clause.AndConditions{Exprs: terms}}}
		}
		var rows []dialectRow
		require.NoError(t, g.Model(&dialectRow{}).Clauses(filter).Order("id").Find(query.SelectRows(&rows)).Error)
		require.Equal(t, []dialectRow{{ID: 1, Name: "a"}, {ID: 2, Name: "b"}}, rows)
		require.IsType(t, clause.OrConditions{}, terms[0])
	}
}
