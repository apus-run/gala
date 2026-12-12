package query_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"

	"github.com/apus-run/gala/components/db/internal/query"
)

type dialectRow struct {
	ID   int
	Name string
}

// Execute and record queries on SQLite. Scripted responses stand in for
// MySQL-specific syntax, including metadata with duplicate column names.
type mysqlPool struct {
	*sql.DB
	queries   []string
	bindings  [][]any
	responses []string
	err       error
}

func (p *mysqlPool) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	p.queries = append(p.queries, query)
	p.bindings = append(p.bindings, args)
	if p.err != nil {
		return nil, p.err
	}
	if len(p.responses) == 0 {
		return p.DB.QueryContext(ctx, query, args...)
	}
	response := p.responses[0]
	p.responses = p.responses[1:]
	if response == "" {
		return nil, nil
	}
	return p.DB.QueryContext(ctx, response)
}

func openMySQLQueryDB(t *testing.T) (*gorm.DB, *mysqlPool) {
	t.Helper()
	sqlDB, err := sql.Open(sqlite.DriverName, ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	pool := &mysqlPool{DB: sqlDB}
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: pool, SkipInitializeWithVersion: true}), &gorm.Config{
		DisableAutomaticPing:   true,
		SkipDefaultTransaction: true,
		Logger:                 logger.Discard,
	})
	require.NoError(t, err)
	return db, pool
}

func seedDialectRows(t *testing.T, pool *mysqlPool) {
	t.Helper()
	_, err := pool.Exec("CREATE TABLE dialect_rows (id INTEGER PRIMARY KEY, name TEXT)")
	require.NoError(t, err)
	_, err = pool.Exec("INSERT INTO dialect_rows (id, name) VALUES (9, 'alpha'), (1, 'middle'), (8, 'alpha'), (4, 'zulu')")
	require.NoError(t, err)
}

func TestMySQLRawExistsMetadata(t *testing.T) {
	db, pool := openMySQLQueryDB(t)
	pool.responses = []string{"SELECT 7 AS id, 8 AS id LIMIT 0", "SELECT 1"}
	const selection = "SELECT ? AS id, ? AS id"
	found, err := query.Exists[dialectRow](db.Raw(selection, 7, 8))
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, pool.queries, 2)
	require.Regexp(t, `(?i)\blimit\s+0\b`, pool.queries[0])
	require.Equal(t, [][]any{{7, 8}, {7, 8}}, pool.bindings)
	require.Zero(t, pool.Stats().InUse, "the metadata cursor must release its connection")
}

func TestMySQLSingleTableCountSkipsMetadata(t *testing.T) {
	db, pool := openMySQLQueryDB(t)
	seedDialectRows(t, pool)
	count, err := query.Count[dialectRow](db.Model(&dialectRow{}).Where("id > ?", 7), false)
	require.NoError(t, err)
	require.EqualValues(t, 2, count)
	require.Len(t, pool.queries, 1)
	require.Equal(t, [][]any{{7}}, pool.bindings)
}

func TestMySQLCountMetadataErrors(t *testing.T) {
	db, pool := openMySQLQueryDB(t)
	pool.err = errors.New("metadata unavailable")
	_, err := query.Count[dialectRow](db.Raw("SELECT 1"), false)
	require.ErrorIs(t, err, pool.err)
	require.Len(t, pool.queries, 1)
	require.Regexp(t, `(?i)\blimit\s+0\b`, pool.queries[0])

	pool.err = nil
	pool.responses = []string{""}
	_, err = query.Count[dialectRow](db.Raw("SELECT 1"), false)
	require.ErrorIs(t, err, gorm.ErrInvalidData)
	require.Len(t, pool.queries, 2)

	bad := db.Raw("SELECT 2")
	cause := errors.New("original query error")
	bad.AddError(cause)
	_, err = query.Count[dialectRow](bad, false)
	require.ErrorIs(t, err, cause)
	require.Len(t, pool.queries, 2)
}

func TestMySQLCountWindowsAndGroupKeys(t *testing.T) {
	db, pool := openMySQLQueryDB(t)
	seedDialectRows(t, pool)
	q := db.Model(&dialectRow{}).Select("id").Where("id > ?", 3).Order("name").Offset(2)
	count, err := query.Count[dialectRow](q, false)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)

	q = db.Model(&dialectRow{}).Group("name").Limit(2).Offset(1)
	count, err = query.Count[dialectRow](q, true)
	require.NoError(t, err)
	require.EqualValues(t, 3, count)

	// Only the metadata probe needs a scripted response. The count executes
	// the custom projection and its HAVING predicate against the fixture.
	pool.responses = []string{"SELECT 1 LIMIT 0"}
	q = db.Model(&dialectRow{}).Group("name").Having("first_id > ?", 3)
	q.ClauseBuilders["SELECT"] = func(_ clause.Clause, b clause.Builder) { b.WriteString("SELECT MIN(id) AS first_id") }
	count, err = query.Count[dialectRow](q, false)
	require.NoError(t, err)
	require.EqualValues(t, 2, count)
}

func TestMySQLDryRunLimitedDelete(t *testing.T) {
	db, pool := openMySQLQueryDB(t)
	q := db.Session(&gorm.Session{DryRun: true}).Model(&dialectRow{}).
		Select("id", "name").Where("id > ?", 3).Order("2").Limit(1).Delete(query.LimitWrite(nil))
	require.NoError(t, q.Error)
	require.Equal(t, []any{3, 1}, q.Statement.Vars)
	require.Empty(t, pool.queries)
}

func TestFirstOrderByPrimaryKeyForProjection(t *testing.T) {
	db, pool := openMySQLQueryDB(t)
	seedDialectRows(t, pool)
	const orderBy = `(?i)\border\s+by\b`
	for _, tc := range []struct {
		name  string
		query func(*gorm.DB) *gorm.DB
		order bool
	}{
		{"field and wildcard", func(q *gorm.DB) *gorm.DB { return q.Select("*", "dialect_rows.name") }, true},
		{"computed field", func(q *gorm.DB) *gorm.DB { return q.Select("UPPER(name) AS name") }, false},
		{"distinct fields", func(q *gorm.DB) *gorm.DB { return q.Distinct("name") }, false},
		{"grouped field", func(q *gorm.DB) *gorm.DB { return q.Select("name").Group("name") }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool.queries = nil
			q := tc.query(db.Table("dialect_rows"))
			var row dialectRow
			require.NoError(t, query.First(q, &row))
			require.Len(t, pool.queries, 1)
			if tc.order {
				require.Regexp(t, orderBy, pool.queries[0])
				require.Equal(t, dialectRow{ID: 1, Name: "middle"}, row)
			} else {
				require.NotRegexp(t, orderBy, pool.queries[0])
			}
		})
	}
	pool.queries = nil
	require.NoError(t, query.First(db.Table("dialect_rows").Select("id"), new(int)))
	require.Len(t, pool.queries, 1)
	require.NotRegexp(t, orderBy, pool.queries[0])
}

func TestFirstPrimaryKeyWithImplicitProjection(t *testing.T) {
	g, pool := openMySQLQueryDB(t)
	seedDialectRows(t, pool)
	var row dialectRow
	require.NoError(t, query.First(g.Model(&dialectRow{}), &row))
	require.Equal(t, dialectRow{ID: 1, Name: "middle"}, row)
	require.Len(t, pool.queries, 1)
	require.Contains(t, pool.queries[0], "ORDER BY")
	// DISTINCT must not order by an omitted primary key.
	var projected dialectRow
	require.NoError(t, query.First(g.Model(&dialectRow{}).Distinct().Omit("id"), &projected))
	require.NotEmpty(t, projected.Name)
	require.Zero(t, projected.ID)
	require.Len(t, pool.queries, 2)
	require.NotContains(t, pool.queries[1], "ORDER BY")
}
