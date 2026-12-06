// Package gormstore implements the workflow store using GORM transactions.
package gormstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/apus-run/gala/components/workflows/store"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// SessionFunc resolves the *gorm.DB session for ctx. Callers using a
// context-propagated DB provider (such as components/db.Provider) can pass
// func(ctx context.Context) *gorm.DB { return p.DB(ctx, db.WithMaster()) }
// so workflow commands automatically join active business transactions.
type SessionFunc func(context.Context) *gorm.DB

type Store struct {
	session SessionFunc
	tables  TableNames
	now     func() time.Time
}

type config struct {
	prefix    string
	prefixSet bool
	schema    string
	tables    TableNames
	now       func() time.Time
}

var (
	_ store.ClientStore       = (*Store)(nil)
	_ store.SignalTargetStore = (*Store)(nil)
	_ store.WorkerStore       = (*Store)(nil)
	_ store.Pruner            = (*Store)(nil)
	_ store.CommitScheduler   = (*Store)(nil)
)

// ErrLegacySchema indicates that the migration namespace overlaps a v1 table.
var ErrLegacySchema = errors.New("workflows: legacy v1 table requires a separate workflow prefix")

type Option func(*config)

// WithPrefix sets the prefix used to derive default workflow table names.
func WithPrefix(prefix string) Option {
	return func(c *config) {
		c.prefix = prefix
		c.prefixSet = true
	}
}

// WithTableNames overrides any or all of the five workflow table names.
// Empty fields fall back to DefaultTableNames with the configured prefix.
func WithTableNames(names TableNames) Option {
	return func(c *config) { c.tables = names }
}

// WithSchema qualifies unqualified workflow table names with schema (for
// example, "workflow" produces "workflow.workflow_runs").
func WithSchema(schema string) Option {
	return func(c *config) { c.schema = schema }
}

func WithSystemClock(now func() time.Time) Option {
	return func(c *config) {
		if now != nil {
			c.now = now
		}
	}
}

func New(db *gorm.DB, opts ...Option) (*Store, error) {
	if db == nil {
		return nil, fmt.Errorf("%w: gorm database is required", store.ErrInvalid)
	}
	return NewWithSession(func(context.Context) *gorm.DB { return db }, opts...)
}

// NewWithSession creates a Store that resolves its *gorm.DB session per call
// through session(ctx). This integrates directly with context-based database
// providers without requiring WithTx on every transaction.
func NewWithSession(session SessionFunc, opts ...Option) (*Store, error) {
	if session == nil {
		return nil, fmt.Errorf("%w: gorm session provider is required", store.ErrInvalid)
	}
	var cfg config
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	tables, err := resolveTables(cfg.prefix, cfg.prefixSet, cfg.schema, cfg.tables)
	if err != nil {
		return nil, err
	}
	return &Store{session: session, tables: tables, now: cfg.now}, nil
}

func (s *Store) rawDB(ctx context.Context) (*gorm.DB, error) {
	db := s.session(ctx)
	if db == nil {
		return nil, fmt.Errorf("%w: gorm session provider returned nil", store.ErrInvalid)
	}
	return db, nil
}

func (s *Store) sessionDB(ctx context.Context) (*gorm.DB, error) {
	raw, err := s.rawDB(ctx)
	if err != nil {
		return nil, err
	}
	return raw.WithContext(ctx), nil
}

// Migrate creates the workflow tables and indexes in this store's namespace.
func (s *Store) Migrate(ctx context.Context) error {
	db, err := s.sessionDB(ctx)
	if err != nil {
		return err
	}
	if err := s.checkLegacySchema(db); err != nil {
		return err
	}
	for _, tm := range s.tableModels() {
		if err := db.Table(tm.name).AutoMigrate(tm.model); err != nil {
			return fmt.Errorf("workflows: migrate %s: %w", tm.name, err)
		}
	}
	return nil
}

func (s *Store) checkLegacySchema(db *gorm.DB) error {
	// AutoMigrate itself inspects the live catalog in DryRun mode as well.
	probe := db.Session(&gorm.Session{})
	probe.DryRun = false
	migrator := probe.Migrator()

	caseInsensitive := probe.Dialector.Name() == "sqlite"
	if probe.Dialector.Name() == "mysql" {
		var mode int
		if err := probe.Raw("SELECT @@lower_case_table_names").Scan(&mode).Error; err != nil {
			return fmt.Errorf("workflows: inspect MySQL table name settings: %w", err)
		}
		caseInsensitive = mode != 0
	}

	inspect := func(table string, isRuns bool) error {
		columns, err := migrator.ColumnTypes(table)
		if err != nil {
			return fmt.Errorf("workflows: inspect migration table %q: %w", table, err)
		}
		fields := make(map[string]bool, len(columns))
		for _, column := range columns {
			fields[strings.ToLower(column.Name())] = true
		}
		legacyRuns := isRuns && fields["workflow"] &&
			(!fields["definition_name"] || fields["leased_until"] || fields["keep_unique"])
		legacyAttributes := !isRuns && fields["run_id"] && fields["name"] &&
			fields["value"] && !fields["name_hash"]
		if legacyRuns || legacyAttributes {
			return fmt.Errorf("%w: %q", ErrLegacySchema, table)
		}
		return nil
	}

	var catalog []string
	var catalogLoaded bool
	checkTarget := func(target string, isRuns bool) error {
		if strings.Contains(target, ".") {
			if !migrator.HasTable(target) {
				return nil
			}
			return inspect(target, isRuns)
		}
		if !catalogLoaded {
			var err error
			catalog, err = migrator.GetTables()
			if err != nil {
				return fmt.Errorf("workflows: inspect migration namespace %q: %w", target, err)
			}
			catalogLoaded = true
		}
		want := target
		if caseInsensitive {
			want = strings.ToLower(want)
		}
		for _, table := range catalog {
			name := table
			if caseInsensitive {
				name = strings.ToLower(name)
			}
			if name == want {
				if err := inspect(table, isRuns); err != nil {
					return err
				}
			}
		}
		return nil
	}

	if err := checkTarget(s.tables.Runs, true); err != nil {
		return err
	}
	return checkTarget(s.tables.Attributes, false)
}

func (s *Store) write(ctx context.Context, fn func(*gorm.DB) error) error {
	raw, err := s.rawDB(ctx)
	if err != nil {
		return err
	}
	db := raw.WithContext(ctx)
	execute := func(tx *gorm.DB) error {
		if tx.Dialector.Name() == "sqlite" {
			// Begin as a writer before taking a snapshot. A deferred read followed
			// by a write cannot upgrade after another SQLite writer commits.
			if err := s.runs(tx).Where("1 = 0").
				UpdateColumn("lease_epoch", gorm.Expr("lease_epoch")).Error; err != nil {
				return err
			}
		}
		return fn(tx)
	}
	if pool := transactionPool(db); pool != nil {
		unlock, err := lockTransaction(ctx, pool, hooksFor(ctx, raw, pool))
		if err != nil {
			return err
		}
		defer unlock()
		return savepoint(db, execute)
	}
	var options []*sql.TxOptions
	if db.Dialector.Name() == "mysql" {
		// Parent-row locks serialize workflow writes. Avoid gap locks between
		// unrelated runs in standalone commands.
		options = append(options, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	}
	return db.Transaction(execute, options...)
}

func forUpdate(q *gorm.DB) *gorm.DB {
	if q.Dialector.Name() == "sqlite" {
		return q
	}
	return q.Clauses(clause.Locking{Strength: "UPDATE"})
}

func (s *Store) lockRun(tx *gorm.DB, id store.RunID) (runRow, bool, error) {
	var row runRow
	found, err := take(forUpdate(s.runs(tx)).Where("id = ?", id), &row)
	return row, found && row.ID == id, err
}

func (s *Store) systemNow(db *gorm.DB) (time.Time, error) {
	if s.now != nil {
		return s.now(), nil
	}
	var query string
	switch db.Dialector.Name() {
	case "mysql":
		query = "SELECT TIMESTAMPDIFF(MICROSECOND, '1970-01-01 00:00:00', UTC_TIMESTAMP(6))"
	case "postgres":
		query = "SELECT floor(extract(epoch FROM clock_timestamp()) * 1000000)::bigint"
	default:
		return time.Now(), nil
	}
	var micros int64
	if err := db.Raw(query).Scan(&micros).Error; err != nil {
		return time.Time{}, err
	}
	return time.UnixMicro(micros), nil
}

func (s *Store) held(tx *gorm.DB, lease store.Lease) (runRow, time.Time, error) {
	row, found, err := s.lockRun(tx, lease.RunID)
	if err != nil {
		return runRow{}, time.Time{}, err
	}
	if !found || row.Status != store.StatusRunning || lease.Token == "" ||
		lease.Token != row.LeaseToken || lease.Epoch != row.LeaseEpoch {
		return runRow{}, time.Time{}, store.ErrLeaseLost
	}
	now, err := s.systemNow(tx)
	if err != nil {
		return runRow{}, time.Time{}, err
	}
	if !row.lease().ExpiresAt.After(now) {
		return runRow{}, time.Time{}, store.ErrLeaseLost
	}
	return row, now, nil
}
