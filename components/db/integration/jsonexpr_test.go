package integration

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/jsonexpr"
	"github.com/apus-run/gala/components/db/store"
	"github.com/apus-run/gala/components/db/where"
	"github.com/apus-run/gala/pkg/sqljson"
)

type jsonAccount struct {
	ID       uint
	Settings *sqljson.Raw `gorm:"type:json"`
}

func TestJSONExpressions(t *testing.T) {
	forEachJSONDB(t, checkJSONExpressions)
}

func checkJSONExpressions(t *testing.T, p db.Provider) {
	t.Helper()
	ctx := t.Context()
	g := p.DB(ctx)
	require.NoError(t, g.AutoMigrate(&jsonAccount{}))
	defer func() { require.NoError(t, g.Migrator().DropTable(&jsonAccount{})) }()
	accounts := store.NewStore[jsonAccount](p)
	r := mustRepository[jsonAccount](t, p)
	const doc = `{"ui":{"theme":"dark","compact":true},"tags":["vip",1,false,null],"empty":null,"a.b":"x"}`
	settings := sqljson.Raw(doc)
	rows := []jsonAccount{{Settings: &settings}, {Settings: &settings}, {}}
	require.NoError(t, accounts.CreateBatch(ctx, rows))
	id := rows[0].ID
	theme := jsonexpr.At("settings", "ui", "theme")
	tags := jsonexpr.At("settings", "tags")
	for _, tc := range []struct {
		name string
		expr clause.Expression
		want bool
	}{
		{"nested", theme.Equal("dark"), true},
		{"key with dot", jsonexpr.At("settings", "a.b").Equal("x"), true},
		{"array index", jsonexpr.At("settings", "tags", 0).Equal("vip"), true},
		{"index on object", jsonexpr.At("settings", "ui", 0, "theme").Exists(), false},
		{"index on scalar", jsonexpr.At("settings", "ui", "theme", 0).Exists(), false},
		{"key on array", jsonexpr.At("settings", "tags", "0").Exists(), false},
		{"missing", jsonexpr.At("settings", "missing").Exists(), false},
		{"missing differs from null", jsonexpr.At("settings", "missing").Equal(nil), false},
		{"null exists", jsonexpr.At("settings", "empty").Exists(), true},
		{"json null", jsonexpr.At("settings", "empty").Equal(nil), true},
		{"boolean", jsonexpr.At("settings", "ui", "compact").Equal(true), true},
		{"boolean differs from number", jsonexpr.At("settings", "ui", "compact").Equal(1), false},
		{"number", jsonexpr.At("settings", "tags", 1).Equal(1), true},
		{"string differs from number", jsonexpr.At("settings", "tags", 1).Equal("1"), false},
		{"member", tags.Contains("vip"), true},
		{"number member", tags.Contains(1), true},
		{"boolean member", tags.Contains(false), true},
		{"null member", tags.Contains(nil), true},
		{"typed member", tags.Contains(true), false},
		{"scalar", theme.Contains("dark"), false},
		{"length", gorm.Expr("? >= ?", tags.Length(), 4), true},
		{"non array", gorm.Expr("? IS NULL", theme.Length()), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			found, err := accounts.Exists(t.Context(), where.F("id", id).C(tc.expr))
			require.NoError(t, err)
			require.Equal(t, tc.want, found)
		})
	}
	count, err := r.WhereExpr(jsonexpr.At("settings").Exists()).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, count)
	require.NoError(t, accounts.UpdateFields(ctx, where.F("id", rows[2].ID), map[string]any{
		"settings": jsonexpr.At("settings", "theme").Set("dark"),
	}))
	empty, err := accounts.Get(ctx, where.F("id", rows[2].ID))
	require.NoError(t, err)
	require.Nil(t, empty.Settings)

	change := func(expr clause.Expression) {
		t.Helper()
		require.NoError(t, accounts.UpdateFields(ctx, where.F("id", id), map[string]any{"settings": expr}))
	}
	read := func(id uint) string {
		t.Helper()
		row, err := accounts.Get(ctx, where.F("id", id))
		require.NoError(t, err)
		require.NotNil(t, row.Settings)
		return row.Settings.String()
	}
	active := r.Where("id", id).WhereExpr(theme.Equal("dark"))
	require.NoError(t, active.Update(ctx, map[string]any{"settings": theme.Set("light")}))
	require.NoError(t, active.Update(ctx, map[string]any{"settings": theme.Set("stale")}))
	change(jsonexpr.At("settings", "ui", "compact").Set(false))
	change(jsonexpr.At("settings", "ui", "extra").Set(map[string]any{"n": 5, "list": []int{1, 2}}))
	change(jsonexpr.At("settings", "empty").Remove())
	change(jsonexpr.At("settings", "tags", 0).Set(nil))
	change(jsonexpr.At("settings", "tags", 1).Remove())
	change(jsonexpr.At("settings", "tags", 99).Set(4))
	change(jsonexpr.At("settings", "ui", 0, "theme").Set("wrong"))
	change(jsonexpr.At("settings", "missing", "key").Set(1))
	change(jsonexpr.At("settings", "a.b").Remove())
	require.JSONEq(t, `{"ui":{"theme":"light","compact":false,"extra":{"n":5,"list":[1,2]}},"tags":[null,false,null]}`, read(id))
	require.JSONEq(t, doc, read(rows[1].ID))

	if g.Dialector.Name() == "postgres" {
		require.NoError(t, g.Exec("ALTER TABLE json_accounts ALTER COLUMN settings TYPE jsonb USING settings::jsonb").Error)
	}
	abort := errors.New("abort settings change")
	err = p.TX(ctx, func(txCtx context.Context) error {
		if err := accounts.UpdateFields(txCtx, where.F("id", id), map[string]any{"settings": theme.Remove()}); err != nil {
			return err
		}
		found, err := accounts.Exists(txCtx, where.F("id", id).C(theme.Exists()))
		if err != nil {
			return err
		}
		if found {
			return errors.New("theme still present after removal")
		}
		return abort
	})
	require.ErrorIs(t, err, abort)
	restored, err := accounts.Exists(ctx, where.F("id", id).C(theme.Equal("light")))
	require.NoError(t, err)
	require.True(t, restored)

	// Both writers start together and update independent keys on the same row.
	start := make(chan struct{})
	done := make(chan error, 2)
	for _, key := range []string{"email", "sms"} {
		go func() {
			<-start
			done <- accounts.UpdateFields(ctx, where.F("id", id), map[string]any{
				"settings": jsonexpr.At("settings", key).Set(true),
			})
		}()
	}
	close(start)
	first, second := <-done, <-done
	require.NoError(t, first)
	require.NoError(t, second)
	found, err := accounts.Exists(ctx, where.F("id", id).C(
		jsonexpr.At("settings", "email").Equal(true), jsonexpr.At("settings", "sms").Equal(true),
	))
	require.NoError(t, err)
	require.True(t, found)
}

func TestScopedJSONPredicate(t *testing.T) {
	forEachJSONDB(t, func(t *testing.T, p db.Provider) {
		type member struct {
			ID       uint
			TenantID uint
			Config   sqljson.Raw `gorm:"type:json"`
			Selected bool
		}
		ctx := t.Context()
		g := p.DB(ctx)
		require.NoError(t, g.AutoMigrate(&member{}))
		defer func() { require.NoError(t, g.Migrator().DropTable(&member{})) }()
		rows := []member{{ID: 1, TenantID: 1, Config: sqljson.Raw(`{"active":false}`)}, {ID: 2, TenantID: 1, Config: sqljson.Raw(`{"active":true}`)}, {ID: 3, TenantID: 2, Config: sqljson.Raw(`{"active":true}`)}}
		require.NoError(t, g.Create(&rows).Error)
		r := mustRepository[member](t, p)
		active := jsonexpr.At("config", "active").Equal(true)
		q := r.Where("tenant_id", 1).WhereExpr(clause.Or(active))
		count, err := q.Count(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 1, count)
		require.NoError(t, q.Update(ctx, map[string]any{"selected": true}))
		found, err := r.Where("selected", true).Find(ctx)
		require.NoError(t, err)
		require.Len(t, found, 1)
		require.EqualValues(t, 2, found[0].ID)
		require.NoError(t, q.Delete(ctx))
		found, err = r.OrderBy("id", "asc").Find(ctx)
		require.NoError(t, err)
		require.Len(t, found, 2)
		require.EqualValues(t, 1, found[0].ID)
		require.EqualValues(t, 3, found[1].ID)
	})
}
