package query_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/internal/dbtest"
	"github.com/apus-run/gala/components/db/internal/query"
)

func TestByIDPreservesDialectAndGroupsExistingFilters(t *testing.T) {
	called := false
	dialect := func(c clause.Clause, b clause.Builder) {
		called = true
		where := c.Expression.(clause.Where)
		where.Exprs = append(where.Exprs, clause.Neq{Column: "name", Value: "blocked"})
		c.Expression = where
		c.Build(b)
	}
	p := dbtest.SplitProvider(t, &gorm.Config{ClauseBuilders: map[string]clause.ClauseBuilder{"WHERE": dialect}})
	g := p.DB(t.Context(), db.WithMaster())
	require.NoError(t, g.Create(&[]dbtest.TxItem{
		{ID: 2, Name: "open"}, {ID: 3, Name: "blocked"}, {ID: 4, Name: "outside"},
	}).Error)
	// The key list excludes 1, the dialect excludes 3, and the original filter excludes 4.
	q := g.Model(&dbtest.TxItem{}).Where("id = ?", 1).Or("id IN ?", []int{2, 3})
	q = query.ByID(q, &dbtest.TxItem{}, gorm.ErrInvalidData, 2, 3, 4)
	var rows []dbtest.TxItem
	require.NoError(t, q.Find(&rows).Error)
	require.True(t, called)
	require.Equal(t, []dbtest.TxItem{{ID: 2, Name: "open"}}, rows)
}

func TestLimitedWritesRejectUnsafeTargets(t *testing.T) {
	g := batchProvider(t).DB(t.Context())
	require.NoError(t, g.Create(&dialectRow{ID: 1, Name: "kept"}).Error)
	type noKey struct{ Name string }
	missingKey := g.Table("dialect_rows").Model(&noKey{}).Where("name = ?", "kept").Limit(1)
	require.ErrorIs(t, missingKey.Delete(query.LimitWrite(nil)).Error, gorm.ErrPrimaryKeyRequired)
	all := g.Model(&dialectRow{}).Limit(1)
	require.ErrorIs(t, all.Delete(query.LimitWrite(nil)).Error, gorm.ErrMissingWhereClause)
	raw := g.Model(&dialectRow{}).Raw("SELECT * FROM dialect_rows").Limit(1)
	require.ErrorContains(t, raw.Delete(query.LimitWrite(nil)).Error, "raw SQL")
	for _, q := range []*gorm.DB{
		g.Model(&dialectRow{}).Distinct("name"),
		g.Model(&dialectRow{}).Group("name"),
		g.Model(&dialectRow{}).Select("COUNT(*) AS total"),
	} {
		err := q.Where("id > ?", 0).Limit(1).Delete(query.LimitWrite(nil)).Error
		require.ErrorContains(t, err, "ungrouped physical rows")
	}
	var got []dialectRow
	require.NoError(t, g.Find(&got).Error)
	require.Equal(t, []dialectRow{{ID: 1, Name: "kept"}}, got)
}

func TestWriteUsesSelectedPhysicalKeys(t *testing.T) {
	for _, tc := range []struct {
		name      string
		target    func(*gorm.DB) *gorm.DB
		remaining []int
	}{
		{"populated model", func(g *gorm.DB) *gorm.DB {
			return g.Model(&dialectRow{ID: 1}).Where("id > ?", 1).Order("id DESC")
		}, []int{1}},
		{"ordered window", func(g *gorm.DB) *gorm.DB {
			return g.Model(&dialectRow{}).Where("id > ?", 1).Order(clause.OrderByColumn{Column: clause.Column{Name: "id"}, Desc: true}).Offset(1).Limit(1)
		}, []int{1, 3}},
		{"colliding projection alias", func(g *gorm.DB) *gorm.DB {
			return g.Model(&dialectRow{}).Select("id + ? AS __gala_key_0", 10).Where("id > ?", 1).Order("__gala_key_0 DESC").Limit(1)
		}, []int{1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := batchProvider(t).DB(t.Context())
			require.NoError(t, g.Create(&[]dialectRow{{ID: 1}, {ID: 2}, {ID: 3}}).Error)
			result := tc.target(g).Delete(query.LimitWrite(nil))
			require.NoError(t, result.Error)
			var remaining []int
			require.NoError(t, g.Model(&dialectRow{}).Order("id").Pluck("id", &remaining).Error)
			require.Equal(t, tc.remaining, remaining)
		})
	}
}

func TestWriteProjectionMetadata(t *testing.T) {
	g, pool := openMySQLQueryDB(t)
	selection := func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&dialectRow{}).Select("id + ? AS priority", 7).Where("id > ?", 2).Order("priority").Limit(1)
	}
	dry := selection(g.Session(&gorm.Session{DryRun: true})).Delete(query.LimitWrite(nil))
	require.NoError(t, dry.Error)
	require.Empty(t, pool.queries)
	require.Contains(t, dry.Statement.SQL.String(), "__gala_key_0")
	require.Equal(t, []any{7, 2, 1}, dry.Statement.Vars)
	pool.err = errors.New("metadata unavailable")
	result := selection(g).Delete(query.LimitWrite(nil))
	require.ErrorIs(t, result.Error, pool.err)
	require.Len(t, pool.queries, 1)
	require.Contains(t, pool.queries[0], "LIMIT 0")
	require.Equal(t, []any{7, 2, 1}, pool.bindings[0])
}
