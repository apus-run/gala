package integration

import (
	"context"
	"encoding/json/v2"
	"math"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/store"
	"github.com/apus-run/gala/components/db/where"
	"github.com/apus-run/gala/pkg/optional"
	"github.com/apus-run/gala/pkg/sqljson"
)

type preferences struct {
	Theme string `json:"theme"`
}

type jsonTicket struct {
	ID       uint
	Steps    sqljson.Array[string]       `gorm:"type:json;not null"`
	Settings sqljson.Value[*preferences] `gorm:"type:json"`
	Metadata sqljson.Map[int64]          `gorm:"type:json;not null"`
	Quota    sqljson.Value[*int]         `gorm:"type:json"`
}

func TestStoreJSONColumns(t *testing.T) {
	forEachJSONDB(t, checkJSONColumns)
}

func forEachJSONDB(t *testing.T, check func(*testing.T, db.Provider)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		dsn := filepath.Join(t.TempDir(), "json.db") + "?_busy_timeout=5000&_journal_mode=WAL"
		p, err := db.NewDB(sqlite.Open(dsn))
		require.NoError(t, err)
		t.Cleanup(func() { _ = p.Close() })
		check(t, p)
	})
	forEach(t, func(t *testing.T, p db.Provider, _ backend) {
		check(t, p)
	})
}

type jsonReading struct {
	ID      uint
	Payload sqljson.Raw `gorm:"type:json;not null"`
}

func TestJSONReadingBatch(t *testing.T) {
	forEachJSONDB(t, func(t *testing.T, p db.Provider) {
		ctx := t.Context()
		g := p.DB(ctx)
		require.NoError(t, g.AutoMigrate(&jsonReading{}))
		defer func() { require.NoError(t, g.Migrator().DropTable(&jsonReading{})) }()
		readings := store.NewStore[jsonReading](p)
		// A malformed reading starts the second batch of a single import.
		rows := make([]jsonReading, 101)
		for i := range rows {
			rows[i] = jsonReading{ID: uint(i + 1), Payload: sqljson.Raw("1.25")}
		}
		rows[0].Payload = sqljson.Raw("9007199254740993")
		rows[100].Payload = sqljson.Raw("1 2")
		var failure *sqljson.Error
		require.ErrorAs(t, readings.CreateBatch(ctx, rows), &failure)
		require.Equal(t, "encode", failure.Op)
		require.Equal(t, reflect.TypeFor[sqljson.Raw](), failure.Type)
		require.ErrorContains(t, failure.Err, "invalid JSON document")
		count, err := readings.Count(ctx, nil)
		require.NoError(t, err)
		require.Zero(t, count)

		rows[100].Payload = sqljson.Raw("false")
		require.NoError(t, readings.CreateBatch(ctx, rows))
		var stored []jsonReading
		require.NoError(t, g.Order("id").Find(&stored).Error)
		require.Equal(t, rows, stored)

		// Exercise the actual driver's failed-argument formatting.
		for _, invalid := range []any{
			sqljson.New(map[string]any{"label": "private", "value": math.NaN()}),
			sqljson.Array[any]{"private", math.Inf(1)},
			sqljson.Map[any]{"private": math.NaN()},
		} {
			err := readings.UpdateFields(ctx, where.F("id", 1), map[string]any{"payload": invalid})
			require.ErrorContains(t, err, "encode failed")
			require.NotContains(t, err.Error(), "private")
		}
		got, err := readings.Get(ctx, where.F("id", 1))
		require.NoError(t, err)
		require.Equal(t, rows[0], *got)
	})
}

func TestJSONColumnConnectionReuse(t *testing.T) {
	forEachJSONDB(t, func(t *testing.T, p db.Provider) {
		ctx := t.Context()
		g := p.DB(ctx)
		require.NoError(t, g.AutoMigrate(&jsonTicket{}))
		defer func() { require.NoError(t, g.Migrator().DropTable(&jsonTicket{})) }()
		pool, err := g.DB()
		require.NoError(t, err)
		pool.SetMaxOpenConns(1)
		tickets := store.NewStore[jsonTicket](p)
		row := jsonTicket{Quota: sqljson.New(new(10))}
		require.NoError(t, tickets.Create(ctx, &row))
		var got sqljson.Value[*int]
		read := func(ctx context.Context) error {
			return p.DB(ctx).Model(&jsonTicket{}).Select("quota").Where("id = ?", row.ID).Row().Scan(&got)
		}
		require.NoError(t, read(ctx))
		require.Equal(t, row.Quota, got)

		canceled, cancel := context.WithCancel(ctx)
		cancel()
		require.ErrorIs(t, read(canceled), context.Canceled)
		require.Equal(t, row.Quota, got)
		// A valid JSON object is incompatible with the older integer reader.
		replacement := sqljson.New(map[string]int{"limit": 20})
		filter := where.F("id", row.ID)
		require.NoError(t, tickets.UpdateFields(ctx, filter, map[string]any{"quota": replacement}))
		require.ErrorContains(t, read(ctx), "decode failed")
		require.Equal(t, row.Quota, got)
		require.Zero(t, pool.Stats().InUse)

		// Force the next operations onto fresh connections.
		pool.SetMaxIdleConns(0)
		require.NoError(t, tickets.UpdateFields(ctx, filter, map[string]any{"quota": nil}))
		require.NoError(t, read(ctx))
		require.Equal(t, sqljson.Value[*int]{}, got)
		require.Zero(t, pool.Stats().InUse)
	})
}

func checkJSONColumns(t *testing.T, p db.Provider) {
	t.Helper()
	ctx := t.Context()
	g := p.DB(context.Background())
	require.NoError(t, g.AutoMigrate(&jsonTicket{}))
	t.Cleanup(func() { require.NoError(t, g.Migrator().DropTable(&jsonTicket{})) })
	tickets := store.NewStore[jsonTicket](p)
	row := jsonTicket{
		Steps:    sqljson.Array[string]{"review", "approve"},
		Metadata: sqljson.Map[int64]{"order_id": 9007199254740993},
	}
	require.NoError(t, tickets.Create(ctx, &row))
	get := func() *jsonTicket {
		t.Helper()
		got, err := tickets.Get(ctx, where.F("id", row.ID))
		require.NoError(t, err)
		return got
	}
	require.Equal(t, &row, get())

	row.Steps = append(row.Steps, "ship")
	row.Metadata["attempt"] = 1
	require.NoError(t, tickets.UpdateFields(ctx, where.F("id", row.ID), map[string]any{
		"steps":    row.Steps,
		"metadata": row.Metadata,
	}))
	require.Equal(t, &row, get())

	patch := func(body string) {
		t.Helper()
		var input struct {
			Settings optional.PatchField[sqljson.Value[*preferences]] `json:"settings"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &input))
		fields := make(map[string]any)
		if settings, supplied := input.Settings.Get(); supplied {
			fields["settings"] = settings
		}
		require.NoError(t, tickets.UpdateFields(ctx, where.F("id", row.ID), fields))
	}
	patch(`{"settings":{"theme":"dark"}}`)
	row.Settings = sqljson.New(&preferences{Theme: "dark"})
	require.Equal(t, &row, get())
	patch(`{}`)
	require.Equal(t, &row, get())

	// Valid stays true, so a nil pointer stores the JSON literal null.
	row.Settings.V = nil
	row.Steps = sqljson.Array[string]{}
	require.NoError(t, tickets.Update(ctx, &row))
	require.Equal(t, &row, get())

	patch(`{"settings":null}`)
	require.Equal(t, sqljson.Value[*preferences]{}, get().Settings)

	// Reuse one database/sql destination across a zero quota, JSON null and SQL NULL.
	var scanned sqljson.Value[*int]
	for _, quota := range []sqljson.Value[*int]{
		sqljson.New(new(0)),
		sqljson.New((*int)(nil)),
		{},
	} {
		require.NoError(t, tickets.UpdateFields(ctx, where.F("id", row.ID), map[string]any{"quota": quota}))
		require.Equal(t, quota, get().Quota)
		require.NoError(t, p.DB(ctx).Model(&jsonTicket{}).Select("quota").Where("id = ?", row.ID).Row().Scan(&scanned))
		require.Equal(t, quota, scanned)
	}
}

func TestPatchRejectsUnknownNestedFields(t *testing.T) {
	var patch struct {
		Settings optional.PatchField[sqljson.Value[preferences]] `json:"settings"`
	}
	err := json.Unmarshal([]byte(`{"settings":{"thmee":"dark"}}`), &patch, json.RejectUnknownMembers(true))
	require.Error(t, err)
	_, present := patch.Settings.Get()
	require.False(t, present)
}

func TestOptionalColumnOptions(t *testing.T) {
	type policy struct {
		Delay  optional.Value[time.Duration]  `json:"delay"`
		Limits optional.Value[map[string]int] `json:"limits"`
		Groups optional.Value[[]int]          `json:"groups"`
	}
	v := sqljson.New(policy{optional.New(time.Second), optional.New(map[string]int{"z": 2, "a": 1}), optional.New([]int(nil))})
	raw, err := v.Value()
	require.NoError(t, err)
	require.Equal(t, `{"delay":1000000000,"limits":{"a":1,"z":2},"groups":null}`, raw)
	var dst sqljson.Value[optional.Value[policy]]
	require.NoError(t, dst.Scan(`{"DELAY":1000000000,"LIMITS":{"a":1,"z":2},"groups":null}`))
	require.Equal(t, v.V.Delay, dst.V.V.Delay)
	require.Equal(t, v.V.Limits, dst.V.V.Limits)
	require.False(t, dst.V.V.Groups.Valid)
}
