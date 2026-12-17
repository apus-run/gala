package query_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/internal/query"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
	"gorm.io/plugin/dbresolver"
)

func readFixtureName(t *testing.T, pool *sql.DB) string {
	t.Helper()
	var name string
	require.NoError(t, pool.QueryRowContext(t.Context(), "SELECT name FROM tx_items WHERE id = ?", 1).Scan(&name))
	return name
}

func TestFreshSessionFromKeyedQueryRetainsDialectFilters(t *testing.T) {
	hideReplica := func(c clause.Clause, b clause.Builder) {
		where := c.Expression.(clause.Where)
		where.Exprs = append(slices.Clone(where.Exprs), clause.Neq{Column: clause.Column{Name: "name"}, Value: "replica"})
		c.Expression = where
		c.Build(b)
	}
	p := splitProvider(t, &gorm.Config{ClauseBuilders: map[string]clause.ClauseBuilder{"WHERE": hideReplica}})
	keyed := query.WithKey(p.DB(t.Context()).Model(&TxItem{}), clause.Eq{Column: clause.PrimaryColumn, Value: 404})
	fresh := keyed.Session(&gorm.Session{NewDB: true})

	var seen []TxItem
	require.NoError(t, fresh.Clauses(dbresolver.Read).Where("id = ?", 1).Find(&seen).Error)
	require.Empty(t, seen)
	require.NoError(t, fresh.Clauses(dbresolver.Write).Where("id = ?", 1).Find(&seen).Error)
	require.Equal(t, []TxItem{{ID: 1, Name: "primary"}}, seen)
}

func TestWriteBatchUsesModelWriter(t *testing.T) {
	p := splitProvider(t)
	root, _ := db.Unwrap(p)
	defaultWriter, err := root.DB()
	require.NoError(t, err)
	replica, err := root.Clauses(dbresolver.Read).DB()
	require.NoError(t, err)
	dedicated, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "model-writer.db")))
	require.NoError(t, err)
	modelWriter, err := dedicated.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = modelWriter.Close() })
	require.NoError(t, dedicated.AutoMigrate(&TxItem{}))
	require.NoError(t, dedicated.Create(&TxItem{ID: 1, Name: "model writer"}).Error)
	resolver := root.Plugins[new(dbresolver.DBResolver).Name()].(*dbresolver.DBResolver)
	resolver.Register(dbresolver.Config{
		Sources:  []gorm.Dialector{sqlite.Dialector{Conn: modelWriter}},
		Replicas: []gorm.Dialector{sqlite.Dialector{Conn: replica}},
	}, &TxItem{})
	ctx := t.Context()
	update := func(name string) error {
		return query.WriteBatch(ctx, p, p.DB(ctx), &TxItem{}, func(tx *gorm.DB) error {
			return tx.Model(&TxItem{}).Where("id = ?", 1).Update("name", name).Error
		})
	}
	require.NoError(t, update("applied"))
	require.Equal(t, "applied", readFixtureName(t, modelWriter))
	require.Equal(t, "primary", readFixtureName(t, defaultWriter))
	require.Equal(t, "replica", readFixtureName(t, replica))

	denied := errors.New("model writer unavailable")
	require.NoError(t, root.Callback().Raw().Before("gorm:raw").Register("test:refuse_route", func(q *gorm.DB) {
		q.AddError(denied)
	}))
	require.ErrorIs(t, update("skipped"), denied)
	require.Equal(t, "applied", readFixtureName(t, modelWriter))
	require.Equal(t, "primary", readFixtureName(t, defaultWriter))
	require.Equal(t, "replica", readFixtureName(t, replica))
}

func TestWriteGuardsRejectUnmappableModel(t *testing.T) {
	type event struct {
		ID         uint
		Attributes map[string]string
	}
	p := splitProvider(t)
	ctx := t.Context()
	q := p.DB(ctx)
	require.ErrorIs(t, query.ByID(q, &event{}, gorm.ErrPrimaryKeyRequired, 1).Error, schema.ErrUnsupportedDataType)
	err := query.WriteBatch(ctx, p, q, &event{}, func(*gorm.DB) error {
		t.Fatal("batch ran with an invalid model")
		return nil
	})
	require.ErrorIs(t, err, schema.ErrUnsupportedDataType)
	result := q.Model(&event{}).Where("id = ?", 1).Limit(1).Delete(query.LimitWrite(nil))
	require.ErrorIs(t, result.Error, schema.ErrUnsupportedDataType)
}

func TestKeyExistsRequiresPhysicalSelect(t *testing.T) {
	tests := []struct {
		name      string
		configure func(*gorm.DB) *gorm.DB
		wantErr   error
		wantText  string
	}{
		{name: "raw scope", configure: func(q *gorm.DB) *gorm.DB {
			return q.Raw("SELECT 1")
		}, wantText: "using raw SQL"},
		{name: "common table expression", configure: func(q *gorm.DB) *gorm.DB {
			processor := q.Callback().Query()
			processor.Clauses = slices.Concat([]string{"WITH"}, processor.Clauses)
			q.Statement.Clauses["WITH"] = clause.Clause{Name: "WITH", Expression: clause.Expr{SQL: "seed AS (SELECT 1)"}}
			return q
		}, wantErr: gorm.ErrInvalidData},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := splitProvider(t)
			q := p.DB(t.Context()).Model(&TxItem{}).Scopes(tt.configure)
			exists, err := query.KeyExists[TxItem](q)
			require.False(t, exists)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.ErrorContains(t, err, tt.wantText)
			}
		})
	}
}

func TestWriteGuardsRejectReplacedSelect(t *testing.T) {
	p := splitProvider(t)
	root, _ := db.Unwrap(p)
	pool, err := root.DB()
	require.NoError(t, err)
	require.NoError(t, root.Callback().Query().Replace("gorm:query", func(*gorm.DB) {}))
	q := p.DB(t.Context()).Model(&TxItem{}).Where("id = ?", 1).Session(&gorm.Session{})
	exists, err := query.KeyExists[TxItem](q)
	require.False(t, exists)
	require.ErrorContains(t, err, "replaced SELECT")
	err = q.Limit(1).Updates(query.LimitWrite(map[string]any{"name": "changed"})).Error
	require.ErrorContains(t, err, "replaced SELECT")
	require.Equal(t, "primary", readFixtureName(t, pool))
}

func TestLimitedWriteRejectsDifferentReadTable(t *testing.T) {
	p := splitProvider(t)
	root, _ := db.Unwrap(p)
	pool, err := root.DB()
	require.NoError(t, err)
	require.NoError(t, root.Callback().Query().Before("gorm:query").Register("test:read_archive", func(q *gorm.DB) {
		q.Table("archived_items")
	}))
	q := p.DB(t.Context()).Model(&TxItem{}).Where("id = ?", 1).Limit(1)
	err = q.Updates(query.LimitWrite(map[string]any{"name": "changed"})).Error
	require.ErrorContains(t, err, "selected table differs from the write target")
	require.Equal(t, "primary", readFixtureName(t, pool))
}

func TestLimitedWriteRejectsAmbiguousProjections(t *testing.T) {
	p := splitProvider(t)
	for _, tt := range []struct {
		name      string
		selection clause.Select
	}{
		{"distinct names", clause.Select{Distinct: true, Columns: []clause.Column{{Name: "name"}}}},
		{"aggregate expression", clause.Select{Expression: clause.CommaExpression{
			Exprs: []clause.Expression{clause.Expr{SQL: "COUNT(*) AS total"}},
		}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			q := p.DB(t.Context()).Model(&TxItem{}).Where("id = ?", 1).Limit(1).Clauses(tt.selection)
			err := q.Updates(query.LimitWrite(map[string]any{"name": "changed"})).Error
			require.ErrorContains(t, err, "ungrouped physical rows")
			assertRoute(t, t.Context(), p, "primary", db.WithMaster())
		})
	}
}

// TxItem must be exported so GORM maps its fields when embedded in a hook model.
type TxItem struct {
	ID   uint
	Name string
}

// splitProvider opens a provider with an independently seeded replica.
// Reading ID 1 identifies the pool selected by DBResolver.
func splitProvider(t *testing.T, opts ...gorm.Option) db.Provider {
	t.Helper()
	dir := t.TempDir()
	p, err := db.NewDB(sqlite.Open(filepath.Join(dir, "primary.db")+"?_foreign_keys=on"), opts...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	primary, ok := db.Unwrap(p)
	require.True(t, ok)
	replica, err := gorm.Open(sqlite.Open(filepath.Join(dir, "replica.db")))
	require.NoError(t, err)
	pool, err := replica.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })

	for name, conn := range map[string]*gorm.DB{"primary": primary, "replica": replica} {
		require.NoError(t, conn.AutoMigrate(&TxItem{}))
		require.NoError(t, conn.Create(&TxItem{ID: 1, Name: name}).Error)
	}
	require.NoError(t, primary.Use(dbresolver.Register(dbresolver.Config{
		Replicas: []gorm.Dialector{sqlite.Dialector{Conn: pool}},
	})))
	return p
}

// assertRoute reads ID 1 from the selected pool and checks its name.
func assertRoute(t *testing.T, ctx context.Context, p db.Provider, want string, opts ...db.Option) {
	t.Helper()
	var row TxItem
	require.NoError(t, p.DB(ctx, opts...).First(&row, 1).Error)
	require.Equal(t, want, row.Name)
}
