package jsonexpr_test

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"

	"github.com/apus-run/gala/components/db/jsonexpr"
)

type dialect struct {
	gorm.Dialector
	name string
}

func (d dialect) Name() string { return d.name }

// Use SQLite's placeholder writer to inspect bindings for each SQL dialect.
func open(t *testing.T, name string) *gorm.DB {
	t.Helper()
	g, err := gorm.Open(dialect{sqlite.Open(":memory:"), name}, &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	pool, err := g.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	return g
}

func TestBindings(t *testing.T) {
	const key = "user.name') OR true --"
	const value = "O'Reilly?"
	steps := []any{key, 0, "value"}
	path := jsonexpr.At("accounts.data", steps...)
	steps[0] = "changed"
	payload := map[string]string{"name": value}
	update := path.Set(payload)
	payload["name"] = "changed"
	for _, name := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(name, func(t *testing.T) {
			g := open(t, name).Session(&gorm.Session{DryRun: true})
			for _, expr := range []clause.Expression{
				path.Exists(), path.Equal(value), path.Contains(value), path.Length(),
				path.Set(nil), update, path.Remove(), jsonexpr.At("data", key, 1).Set(1),
				jsonexpr.At("data", key, 1).Remove(), jsonexpr.At("data", key, 1).Equal(1),
			} {
				tx := g.Raw("SELECT ?", expr)
				require.NoError(t, tx.Error)
				sql := tx.Statement.SQL.String()
				require.NotContains(t, sql, key)
				require.NotContains(t, sql, value)
				require.NotEmpty(t, tx.Statement.Vars)
				require.NotContains(t, tx.Statement.Vars, "changed")
			}
			tx := g.Raw("SELECT ?", update)
			require.Contains(t, tx.Statement.Vars, `{"name":"O'Reilly?"}`)
			if name == "postgres" {
				require.Contains(t, tx.Statement.Vars, key)
			} else {
				require.Contains(t, tx.Statement.Vars, `$."`+key+`"[0]."value"`)
			}
		})
	}
}

func TestInvalidExpressions(t *testing.T) {
	g := open(t, "sqlite")
	require.NoError(t, g.Exec("CREATE TABLE records (data JSON)").Error)
	require.NoError(t, g.Exec("INSERT INTO records VALUES ('{}')").Error)
	for _, expr := range []clause.Expression{
		jsonexpr.Path{}.Exists(),
		jsonexpr.At("data OR 1=1", "x").Exists(),
		jsonexpr.At("data", "").Exists(),
		jsonexpr.At("data", "a\nb").Exists(),
		jsonexpr.At("data", -1).Remove(),
		jsonexpr.At("data", true).Set(1),
		jsonexpr.At("data").Set(nil),
		jsonexpr.At("data").Remove(),
		jsonexpr.At("data", "x").Set(make(chan int)),
		jsonexpr.At("data").Equal(map[string]int{}),
		jsonexpr.At("data").Contains([]string{}),
	} {
		tx := g.Table("records").Where("1 = 1").Update("data", expr)
		require.ErrorContains(t, tx.Error, "jsonexpr:")
	}
	var got string
	require.NoError(t, g.Raw("SELECT data FROM records").Scan(&got).Error)
	require.Equal(t, "{}", got)
}

func TestUnsupportedDialect(t *testing.T) {
	g := open(t, "other")
	expr := jsonexpr.At("data", "x").Exists()
	require.ErrorIs(t, g.Raw("SELECT ?", expr).Error, gorm.ErrUnsupportedDriver)
	// A clause.Builder without a GORM statement cannot supply a dialect.
	stmt := &gorm.Statement{DB: g.Session(&gorm.Session{})}
	expr.Build(struct{ clause.Builder }{stmt})
	require.ErrorIs(t, stmt.Error, gorm.ErrUnsupportedDriver)
}

func TestSQLiteScalarMembership(t *testing.T) {
	g := open(t, "sqlite")
	require.NoError(t, g.Exec("CREATE TABLE docs (value JSON)").Error)
	require.NoError(t, g.Exec("INSERT INTO docs VALUES (?)", `[false,null,1,"tag"]`).Error)
	for _, tc := range []struct {
		value any
		want  int64
	}{
		{false, 1}, {nil, 1}, {1, 1}, {"tag", 1}, {true, 0}, {0, 0}, {"1", 0},
	} {
		var count int64
		require.NoError(t, g.Table("docs").Where(jsonexpr.At("value").Contains(tc.value)).Count(&count).Error)
		require.Equal(t, tc.want, count)
	}
}

func TestSQLiteIntegerPredicatesKeepAdjacentIDsDistinct(t *testing.T) {
	g := open(t, "sqlite")
	require.NoError(t, g.Exec("CREATE TABLE docs (id INTEGER PRIMARY KEY, data JSON, selected INTEGER DEFAULT 0)").Error)
	ids := []uint64{math.MaxInt64, math.MaxInt64 + 1, math.MaxInt64 + 2, math.MaxUint64 - 1, math.MaxUint64}
	for i, id := range ids {
		body := fmt.Sprintf(`{"id":%d,"grants":[0,%d]}`, id, id)
		require.NoError(t, g.Exec("INSERT INTO docs (id, data) VALUES (?, ?)", i+1, body).Error)
	}
	for i, id := range ids {
		for _, predicate := range []clause.Expression{
			jsonexpr.At("data", "id").Equal(id),
			jsonexpr.At("data", "grants").Contains(id),
		} {
			tx := g.Table("docs").Where(predicate).Update("selected", gorm.Expr("selected + 1"))
			require.NoError(t, tx.Error)
			require.EqualValues(t, 1, tx.RowsAffected, "ID %d", id)
		}
		var hits int
		require.NoError(t, g.Raw("SELECT selected FROM docs WHERE id = ?", i+1).Scan(&hits).Error)
		require.Equal(t, 2, hits)
	}
}

func TestSetUsesColumnEncoding(t *testing.T) {
	g := open(t, "sqlite")
	require.NoError(t, g.Exec("CREATE TABLE docs (data JSON)").Error)
	require.NoError(t, g.Exec("INSERT INTO docs VALUES ('{}')").Error)
	field := jsonexpr.At("data", "value")
	for _, tc := range []struct {
		input any
		want  string
	}{
		{[]int(nil), `{"value":null}`},
		{map[string]int(nil), `{"value":null}`},
		{time.Second, `{"value":1000000000}`},
		{map[string][]int{"z": nil, "a": {}}, `{"value":{"a":[],"z":null}}`},
	} {
		require.NoError(t, g.Table("docs").Where("1=1").Update("data", field.Set(tc.input)).Error)
		var got string
		require.NoError(t, g.Raw("SELECT data FROM docs").Scan(&got).Error)
		require.Equal(t, tc.want, got)
	}
	tx := g.Table("docs").Where("1=1").Update("data", field.Set(map[string]float64{"secret-key": math.NaN()}))
	require.Error(t, tx.Error)
	require.NotContains(t, tx.Error.Error(), "secret-key")
}

func TestSQLiteMembershipWithShadowedColumn(t *testing.T) {
	g := open(t, "sqlite")
	require.NoError(t, g.Exec("CREATE TABLE element (value TEXT)").Error)
	require.NoError(t, g.Exec("INSERT INTO element VALUES (?)", "[2,9223372036854775808]").Error)
	var qualified int64
	require.NoError(t, g.Table("element").Where(jsonexpr.At("element.value").Contains(2)).Count(&qualified).Error)
	require.EqualValues(t, 1, qualified)
	for _, table := range []string{"element", "element AS e", "element AS ELEMENT", "element AS json_each"} {
		for _, value := range []uint64{2, 1 << 63} {
			var n int64
			require.NoError(t, g.Table(table).Where(jsonexpr.At("value").Contains(value)).Count(&n).Error)
			require.EqualValues(t, 1, n, table)
		}
	}
}
