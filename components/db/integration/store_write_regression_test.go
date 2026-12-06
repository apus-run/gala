package integration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/store"
	"github.com/apus-run/gala/components/db/where"
)

type writeTestUser struct {
	ID       uint
	TenantID string
	Name     string
	Credits  int
	Active   bool
}

type writeTestSignupEvent struct {
	ID     uint
	UserID uint `gorm:"uniqueIndex"`
}

func TestStoreWriteRegressions(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		// A second pool sees only what the writer committed.
		observer, err := db.NewDB(b.open(os.Getenv(b.envDSN)))
		require.NoError(t, err)
		t.Cleanup(func() { _ = observer.Close() })

		dropTables := func() {
			m := p.DB(context.Background()).Migrator()
			require.NoError(t, m.DropTable(&writeTestSignupEvent{}, &writeTestUser{}))
		}
		dropTables()
		t.Cleanup(dropTables)
		require.NoError(t, p.DB(t.Context()).AutoMigrate(&writeTestUser{}, &writeTestSignupEvent{}))

		for _, tc := range []struct {
			name string
			run  func(*testing.T, db.Provider, *gorm.DB)
		}{
			{"explicit_zero_values", checkExplicitZeroValues},
			{"create_batch_rollback_and_retry", checkCreateBatchRollback},
			{"patch_batch_rollback", checkPatchBatchRollback},
			{"cross_table_transaction", checkCrossTableTransaction},
		} {
			t.Run(tc.name, func(t *testing.T) { tc.run(t, p, observer.DB(t.Context())) })
		}
	})
}

func checkExplicitZeroValues(t *testing.T, p db.Provider, read *gorm.DB) {
	ctx := t.Context()
	users := store.NewStore[writeTestUser](p)
	rows := []writeTestUser{
		{TenantID: "north", Name: "target", Credits: 27, Active: true},
		{TenantID: "south", Name: "control", Credits: 15, Active: true},
		{TenantID: "north", Name: "neighbor", Credits: 8, Active: true},
	}
	require.NoError(t, users.CreateBatch(ctx, rows))
	fields := map[string]any{"name": "", "credits": 0, "active": false}
	require.NoError(t, users.UpdateFields(ctx, where.F("tenant_id", "north", "id", rows[0].ID), fields))
	require.NoError(t, users.UpdateFields(ctx, where.F("tenant_id", "north", "id", rows[1].ID), fields))

	// SQL equality distinguishes each stored zero from NULL.
	require.NoError(t, read.Where("id = ? AND tenant_id = ? AND name = ? AND credits = ? AND active = ?",
		rows[0].ID, "north", "", 0, false).Take(&writeTestUser{}).Error)
	var controls []writeTestUser
	require.NoError(t, read.Find(&controls, []uint{rows[1].ID, rows[2].ID}).Error)
	require.ElementsMatch(t, rows[1:], controls)
}

func checkCreateBatchRollback(t *testing.T, p db.Provider, read *gorm.DB) {
	ctx := t.Context()
	accounts := store.NewStore[Account](p)
	baseline := Account{Name: "existing", Balance: 12}
	require.NoError(t, accounts.Create(ctx, &baseline))

	// Row 101 conflicts with row 1 in the preceding 100-row insert.
	rows := make([]Account, 101)
	for i := range rows {
		rows[i].Name = fmt.Sprintf("import-%03d", i)
	}
	conflicting := slices.Clone(rows)
	conflicting[100].Name = conflicting[0].Name
	require.ErrorIs(t, accounts.CreateBatch(ctx, conflicting), gorm.ErrDuplicatedKey)
	var got []Account
	require.NoError(t, read.Unscoped().Find(&got).Error)
	require.Equal(t, []Account{baseline}, got)

	require.NoError(t, accounts.CreateBatch(ctx, rows))
	require.NoError(t, read.Unscoped().Find(&got).Error)
	require.ElementsMatch(t, append([]Account{baseline}, rows...), got)
}

func checkPatchBatchRollback(t *testing.T, p db.Provider, read *gorm.DB) {
	ctx := t.Context()
	users := store.NewStore[writeTestUser](p)
	rows := []writeTestUser{
		{TenantID: "patch", Name: "original"},
		{TenantID: "patch", Name: "removed"},
		{TenantID: "patch", Name: "control"},
	}
	require.NoError(t, users.CreateBatch(ctx, rows))
	require.NoError(t, users.Delete(ctx, where.F("id", rows[1].ID)))

	patches := []store.Patch[writeTestUser]{
		{ID: rows[0].ID, Values: writeTestUser{Name: "patched"}},
		{ID: rows[1].ID, Values: writeTestUser{Name: "missing"}},
	}
	assertUsers := func(control writeTestUser) {
		t.Helper()
		var got []writeTestUser
		require.NoError(t, read.Where("tenant_id = ?", "patch").Find(&got).Error)
		require.ElementsMatch(t, []writeTestUser{rows[0], control}, got)
	}
	require.ErrorIs(t, users.PatchBatchByID(ctx, patches), gorm.ErrRecordNotFound)
	assertUsers(rows[2])

	// The caller catches the batch error and commits an unrelated change.
	control := rows[2]
	control.Name = "outer committed"
	var patchErr error
	err := p.TX(ctx, func(txCtx context.Context) error {
		patchErr = users.PatchBatchByID(txCtx, patches)
		return users.UpdateFields(txCtx, where.F("id", control.ID), map[string]any{"name": control.Name})
	})
	require.ErrorIs(t, patchErr, gorm.ErrRecordNotFound)
	require.NoError(t, err)
	assertUsers(control)
}

func checkCrossTableTransaction(t *testing.T, p db.Provider, read *gorm.DB) {
	ctx := t.Context()
	users := store.NewStore[writeTestUser](p)
	events := store.NewStore[writeTestSignupEvent](p)
	register := func(user *writeTestUser, afterWrites error) error {
		return p.TX(ctx, func(txCtx context.Context) error {
			if err := users.Create(txCtx, user); err != nil {
				return err
			}
			if err := events.Create(txCtx, &writeTestSignupEvent{UserID: user.ID}); err != nil {
				return err
			}
			return afterWrites
		}, db.WithMaster())
	}
	assertState := func(wantUsers []writeTestUser, wantEvents []writeTestSignupEvent) {
		t.Helper()
		var gotUsers []writeTestUser
		var gotEvents []writeTestSignupEvent
		require.NoError(t, read.Where("tenant_id = ?", "signup").Find(&gotUsers).Error)
		require.NoError(t, read.Find(&gotEvents).Error)
		require.ElementsMatch(t, wantUsers, gotUsers)
		require.ElementsMatch(t, wantEvents, gotEvents)
	}

	user := writeTestUser{TenantID: "signup", Name: "registered"}
	require.NoError(t, register(&user, nil))
	var event writeTestSignupEvent
	require.NoError(t, read.Where("user_id = ?", user.ID).Take(&event).Error)
	assertState([]writeTestUser{user}, []writeTestSignupEvent{event})

	abort := errors.New("abort after both inserts")
	other := writeTestUser{TenantID: "signup", Name: "aborted"}
	require.ErrorIs(t, register(&other, abort), abort)
	assertState([]writeTestUser{user}, []writeTestSignupEvent{event})

	// Re-registering a deleted user conflicts with their retained signup event.
	require.NoError(t, users.Delete(ctx, where.F("id", user.ID)))
	assertState(nil, []writeTestSignupEvent{event})
	require.ErrorIs(t, register(&user, nil), gorm.ErrDuplicatedKey)
	assertState(nil, []writeTestSignupEvent{event})
}
