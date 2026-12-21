// Package migrate runs embedded SQL migrations on a bdb primary.
package migrate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/apus-run/gala/components/bdb"
	bunmigrate "github.com/uptrace/bun/migrate"
)

// ErrIrreversibleMigration means the last group contains a migration without down SQL.
var ErrIrreversibleMigration = errors.New("bdb: migration has no down operation")

// Migrator wraps bun/migrate to execute SQL migrations discovered from an fs.FS.
type Migrator struct {
	m       *bunmigrate.Migrator
	hasDown map[string]bool
}

// New constructs a Migrator from a bdb Provider and an embedded/local fs.FS.
// By default Up and Down change the migration record only after SQL succeeds.
func New(p bdb.Provider, fsys fs.FS, opts ...bunmigrate.MigratorOption) (*Migrator, error) {
	if p == nil {
		return nil, fmt.Errorf("bdb: nil provider")
	}
	if fsys == nil {
		return nil, fmt.Errorf("bdb: nil migration fs")
	}
	bunDB, ok := bdb.Unwrap(p)
	if !ok {
		return nil, fmt.Errorf("bdb: migrator requires root *bun.DB")
	}

	migrations := bunmigrate.NewMigrations()
	if err := migrations.Discover(fsys); err != nil {
		return nil, fmt.Errorf("bdb: discover migrations: %w", err)
	}

	hasDown := make(map[string]bool)
	for _, migration := range migrations.Sorted() {
		if migration.Up == nil {
			return nil, fmt.Errorf("bdb: migration %s has no up operation", migration.Name)
		}
		hasDown[migration.Name] = migration.Down != nil
	}
	opts = append([]bunmigrate.MigratorOption{bunmigrate.WithMarkAppliedOnSuccess(true)}, opts...)
	return &Migrator{
		m:       bunmigrate.NewMigrator(bunDB, migrations, opts...),
		hasDown: hasDown,
	}, nil
}

// Up initializes the migration table, acquires a migration lock, and runs pending migrations.
func (mg *Migrator) Up(ctx context.Context) (*bunmigrate.MigrationGroup, error) {
	if err := mg.m.Init(ctx); err != nil {
		return nil, fmt.Errorf("bdb: init migrations table: %w", err)
	}
	return mg.withLock(ctx, mg.m.Migrate)
}

// Down checks the entire last group under the lock before rolling back any member.
func (mg *Migrator) Down(ctx context.Context) (*bunmigrate.MigrationGroup, error) {
	return mg.withLock(ctx, mg.rollback)
}

func (mg *Migrator) rollback(ctx context.Context, opts ...bunmigrate.MigrationOption) (*bunmigrate.MigrationGroup, error) {
	// Include applied versions whose files have disappeared from the current FS.
	applied, err := mg.m.AppliedMigrations(ctx)
	if err != nil {
		return nil, err
	}
	for _, migration := range applied.LastGroup().Migrations {
		if !mg.hasDown[migration.Name] {
			return nil, fmt.Errorf("%w: %s", ErrIrreversibleMigration, migration.Name)
		}
	}
	return mg.m.Rollback(ctx, opts...)
}

func (mg *Migrator) withLock(
	ctx context.Context,
	run func(context.Context, ...bunmigrate.MigrationOption) (*bunmigrate.MigrationGroup, error),
) (group *bunmigrate.MigrationGroup, err error) {
	if err = mg.m.Lock(ctx); err != nil {
		return nil, fmt.Errorf("bdb: lock migrations: %w", err)
	}
	defer func() {
		if unlockErr := mg.m.Unlock(context.WithoutCancel(ctx)); unlockErr != nil {
			err = errors.Join(err, fmt.Errorf("bdb: unlock migrations: %w", unlockErr))
		}
	}()
	return run(ctx)
}

// Status returns all discovered migrations alongside their applied status.
func (mg *Migrator) Status(ctx context.Context) (bunmigrate.MigrationSlice, error) {
	return mg.m.MigrationsWithStatus(ctx)
}
