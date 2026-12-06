package gormstore_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/store"
	"github.com/apus-run/gala/components/workflows/storetest"
	"github.com/glebarez/sqlite"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestSQLiteStoreContract(t *testing.T) {
	storetest.Run(t, func(t *testing.T, now func() time.Time) storetest.Store {
		return migrate(t, openSQLite(t), gormstore.WithSystemClock(now))
	})
}

func TestTableNamesConfiguration(t *testing.T) {
	db := openSQLite(t)

	t.Run("default prefix", func(t *testing.T) {
		s, err := gormstore.New(db)
		check(t, err)
		want := gormstore.DefaultTableNames(gormstore.DefaultPrefix)
		if got := s.TableNames(); got != want {
			t.Fatalf("TableNames() = %+v, want %+v", got, want)
		}
	})

	t.Run("partial override falls back to prefix", func(t *testing.T) {
		s, err := gormstore.New(db,
			gormstore.WithPrefix("billing_"),
			gormstore.WithTableNames(gormstore.TableNames{
				Runs:    "t_billing_run",
				Signals: "t_billing_signal",
			}),
		)
		check(t, err)
		want := gormstore.TableNames{
			Runs:       "t_billing_run",
			Payloads:   "billing_run_payloads",
			Entries:    "billing_entries",
			Attributes: "billing_attributes",
			Tokens:     "billing_tokens",
			Signals:    "t_billing_signal",
		}
		if got := s.TableNames(); got != want {
			t.Fatalf("TableNames() = %+v, want %+v", got, want)
		}
	})

	t.Run("schema qualifies unqualified names only", func(t *testing.T) {
		s, err := gormstore.New(db,
			gormstore.WithSchema("wf_schema"),
			gormstore.WithTableNames(gormstore.TableNames{
				Runs: "custom_schema.custom_runs",
			}),
		)
		check(t, err)
		want := gormstore.TableNames{
			Runs:       "custom_schema.custom_runs",
			Payloads:   "wf_schema.workflow_run_payloads",
			Entries:    "wf_schema.workflow_entries",
			Attributes: "wf_schema.workflow_attributes",
			Tokens:     "wf_schema.workflow_tokens",
			Signals:    "wf_schema.workflow_signals",
		}
		if got := s.TableNames(); got != want {
			t.Fatalf("TableNames() = %+v, want %+v", got, want)
		}
	})

	t.Run("invalid configurations rejected", func(t *testing.T) {
		cases := []struct {
			name string
			opts []gormstore.Option
		}{
			{name: "empty prefix", opts: []gormstore.Option{gormstore.WithPrefix("")}},
			{name: "prefix without underscore", opts: []gormstore.Option{gormstore.WithPrefix("wf")}},
			{name: "invalid schema", opts: []gormstore.Option{gormstore.WithSchema("a.b")}},
			{name: "invalid table name", opts: []gormstore.Option{gormstore.WithTableNames(gormstore.TableNames{Runs: "runs; DROP TABLE x"})}},
			{name: "duplicate table names", opts: []gormstore.Option{gormstore.WithTableNames(gormstore.TableNames{Runs: "wf_shared", Entries: "WF_SHARED"})}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := gormstore.New(db, tc.opts...)
				if !errors.Is(err, store.ErrInvalid) {
					t.Fatalf("New(%s) = %v, want ErrInvalid", tc.name, err)
				}
			})
		}
	})

	t.Run("custom table names work end to end", func(t *testing.T) {
		custom := gormstore.TableNames{
			Runs:       "t_wf_run",
			Payloads:   "t_wf_payload",
			Entries:    "t_wf_entry",
			Attributes: "t_wf_attr",
			Tokens:     "t_wf_token",
			Signals:    "t_wf_signal",
		}
		customDB := openSQLite(t)
		s := migrate(t, customDB, gormstore.WithTableNames(custom), gormstore.WithSystemClock(func() time.Time { return now }))
		if got := s.TableNames(); got != custom {
			t.Fatalf("TableNames() = %+v, want %+v", got, custom)
		}
		for _, name := range custom.All() {
			if !customDB.Migrator().HasTable(name) {
				t.Fatalf("expected custom table %q to exist", name)
			}
		}
		for _, name := range gormstore.DefaultTableNames(gormstore.DefaultPrefix).All() {
			if customDB.Migrator().HasTable(name) {
				t.Fatalf("unexpected default table %q created", name)
			}
		}
		req := request("custom-tables")
		req.Attributes = map[string]string{"tenant": "acme"}
		req.Tokens = []string{"cb"}
		create(t, s, req)
		lease := acquire(t, s, req.RunID)
		_, err := s.Finish(t.Context(), lease, store.Outcome{Kind: store.OutcomeCompleted, Now: now, Output: []byte("ok")})
		check(t, err)
		rec, found, err := s.Find(t.Context(), req.RunID)
		check(t, err)
		if !found || rec.Status != store.StatusCompleted || string(rec.Output) != "ok" || rec.Attributes["tenant"] != "acme" {
			t.Fatalf("Find() = %+v, found=%v", rec, found)
		}
		assertCount(t, customDB, custom.Runs, 1)
		assertCount(t, customDB, custom.Payloads, 1)
		assertCount(t, customDB, custom.Attributes, 1)
	})
}

func TestHotColdPayloadSplit(t *testing.T) {
	db := openSQLite(t)
	s := migrate(t, db, gormstore.WithSystemClock(func() time.Time { return now }))
	tables := s.TableNames()

	// Verify cold payload columns are absent from the hot runs table.
	cols, err := db.Migrator().ColumnTypes(tables.Runs)
	check(t, err)
	hotCols := make(map[string]bool, len(cols))
	for _, c := range cols {
		hotCols[strings.ToLower(c.Name())] = true
	}
	for _, cold := range []string{"input", "output", "failure", "metadata", "claims"} {
		if hotCols[cold] {
			t.Fatalf("cold column %q should not be in hot table %q", cold, tables.Runs)
		}
	}

	// PurgeData deletes the cold payload row completely upon completion.
	req := request("purge-me")
	req.Input = []byte("sensitive-input")
	req.Metadata = map[string]string{"trace": "abc"}
	req.PurgeData = true
	create(t, s, req)
	assertCount(t, db, tables.Payloads, 1)

	lease := acquire(t, s, req.RunID)
	_, err = s.Renew(t.Context(), lease, time.Minute)
	check(t, err)
	_, err = s.Finish(t.Context(), lease, store.Outcome{Kind: store.OutcomeCompleted, Now: now, Output: []byte("secret")})
	check(t, err)
	assertCount(t, db, tables.Runs, 1)
	assertCount(t, db, tables.Payloads, 0)

	rec, found, err := s.Find(t.Context(), req.RunID)
	check(t, err)
	if !found || !rec.Purged || len(rec.Input) != 0 || len(rec.Output) != 0 || len(rec.Metadata) != 0 {
		t.Fatalf("purged record = %+v, found=%v", rec, found)
	}
}

func TestNewWithSessionJoinsContextTransaction(t *testing.T) {
	if _, err := gormstore.NewWithSession(nil); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("NewWithSession(nil) = %v, want ErrInvalid", err)
	}

	// Simulate a context-propagated DB provider such as components/db.Provider.
	type ctxTxKey struct{}
	db := openSQLite(t)
	check(t, db.Exec("CREATE TABLE orders (id TEXT PRIMARY KEY)").Error)
	providerDB := func(ctx context.Context) *gorm.DB {
		if tx, ok := ctx.Value(ctxTxKey{}).(*gorm.DB); ok {
			return tx
		}
		return db
	}

	s, err := gormstore.NewWithSession(providerDB, gormstore.WithSystemClock(func() time.Time { return now }))
	check(t, err)
	check(t, s.Migrate(t.Context()))

	// Nil session returned at runtime yields ErrInvalid instead of panicking.
	nilStore, err := gormstore.NewWithSession(func(context.Context) *gorm.DB { return nil })
	check(t, err)
	if _, _, err := nilStore.Find(t.Context(), "missing"); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("Find with nil session = %v, want ErrInvalid", err)
	}

	client, err := workflows.NewClient(s)
	check(t, err)
	ref := workflows.NewRef[string, string](definition)

	// Rolling back the context transaction rolls back both business and workflow writes.
	rollbackErr := errors.New("abort business tx")
	err = db.Transaction(func(tx *gorm.DB) error {
		txCtx := context.WithValue(t.Context(), ctxTxKey{}, tx)
		check(t, providerDB(txCtx).Exec("INSERT INTO orders (id) VALUES (?)", "ord-1").Error)
		if _, err := client.Start(txCtx, ref, "payload-1"); err != nil {
			return err
		}
		return rollbackErr
	})
	if !errors.Is(err, rollbackErr) {
		t.Fatalf("rollback tx = %v, want %v", err, rollbackErr)
	}
	assertCount(t, db, "orders", 0)
	assertCount(t, db, s.TableNames().Runs, 0)
	assertCount(t, db, s.TableNames().Payloads, 0)

	// Committing the context transaction persists both writes without calling WithTx.
	var runID workflows.RunID
	err = db.Transaction(func(tx *gorm.DB) error {
		txCtx := context.WithValue(t.Context(), ctxTxKey{}, tx)
		check(t, providerDB(txCtx).Exec("INSERT INTO orders (id) VALUES (?)", "ord-2").Error)
		handle, err := client.Start(txCtx, ref, "payload-2")
		if err != nil {
			return err
		}
		runID = handle.ID()
		return nil
	})
	check(t, err)
	assertCount(t, db, "orders", 1)
	rec, found, err := s.Find(t.Context(), runID)
	check(t, err)
	if !found || rec.Status != store.StatusPending {
		t.Fatalf("committed run = %+v, found=%v", rec, found)
	}
}

func TestMigrateRejectsLegacyNamespaceBeforeDDL(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prefix gormstore.Option
		table  string
		create string
		insert string
	}{
		{
			name:   "legacy runs with default prefix",
			table:  "workflow_runs",
			create: "CREATE TABLE workflow_runs (id VARCHAR(36) PRIMARY KEY, workflow TEXT NOT NULL, created_at DATETIME NOT NULL)",
			insert: "INSERT INTO workflow_runs VALUES ('old', 'approval', '2026-10-11 12:00:00')",
		},
		{
			name:   "legacy runs with added columns",
			prefix: gormstore.WithPrefix("WORKFLOW_"),
			table:  "workflow_runs",
			create: "CREATE TABLE workflow_runs (id VARCHAR(36) PRIMARY KEY, workflow TEXT NOT NULL, definition_name TEXT, leased_until DATETIME)",
			insert: "INSERT INTO workflow_runs (id, workflow) VALUES ('old', 'approval')",
		},
		{
			name:   "legacy attributes alone",
			prefix: gormstore.WithPrefix("billing_workflow_"),
			table:  "billing_workflow_attributes",
			create: "CREATE TABLE billing_workflow_attributes (run_id VARCHAR(36), name VARCHAR(128), value VARCHAR(255), PRIMARY KEY (run_id, name))",
			insert: "INSERT INTO billing_workflow_attributes VALUES ('old', 'tenant', 'acme')",
		},
		{
			name:   "legacy custom runs table",
			prefix: gormstore.WithTableNames(gormstore.TableNames{Runs: "legacy_wf_run"}),
			table:  "legacy_wf_run",
			create: "CREATE TABLE legacy_wf_run (id VARCHAR(36) PRIMARY KEY, workflow TEXT NOT NULL, created_at DATETIME NOT NULL)",
			insert: "INSERT INTO legacy_wf_run VALUES ('old', 'approval', '2026-10-11 12:00:00')",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openSQLite(t)
			check(t, db.Exec(tc.create).Error)
			check(t, db.Exec(tc.insert).Error)
			ddl := func() []string {
				var definitions []string
				check(t, db.Raw("SELECT COALESCE(sql, '') FROM sqlite_master ORDER BY type, name").Scan(&definitions).Error)
				return definitions
			}
			before := ddl()
			s, err := gormstore.New(db, tc.prefix)
			check(t, err)
			err = s.Migrate(t.Context())
			if !errors.Is(err, gormstore.ErrLegacySchema) || !strings.Contains(err.Error(), tc.table) {
				t.Fatalf("Migrate for %q = %v", tc.table, err)
			}
			if after := ddl(); !slices.Equal(before, after) {
				t.Fatalf("rejected migration changed the database schema: %v -> %v", before, after)
			}
			assertCount(t, db, tc.table, 1)
			// A distinct namespace can still be initialized with legacy tables present.
			migrate(t, db, gormstore.WithPrefix("separate_"))
			assertCount(t, db, tc.table, 1)
		})
	}
}

func TestSQLStoreContract(t *testing.T) {
	for _, db := range []struct {
		name string
		env  string
		open func(string) gorm.Dialector
	}{
		{"mysql", "WORKFLOWS_V2_MYSQL_DSN", mysql.Open},
		{"postgres", "WORKFLOWS_V2_POSTGRES_DSN", postgres.Open},
	} {
		t.Run(db.name, func(t *testing.T) {
			dsn := os.Getenv(db.env)
			if dsn == "" {
				t.Skipf("%s is unset", db.env)
			}
			shared := openDB(t, db.open(dsn))
			storetest.Run(t, func(t *testing.T, now func() time.Time) storetest.Store {
				return isolatedSQLStore(t, shared, gormstore.WithSystemClock(now))
			})
			t.Run("savepoint cancellation", func(t *testing.T) {
				assertNestedCancellation(t, shared.Session(&gorm.Session{PrepareStmt: true}), isolatedSQLStore(t, shared))
			})
			t.Run("signal during repeatable read", func(t *testing.T) {
				assertSignalInRepeatableRead(t, shared, isolatedSQLStore(t, shared), db.name)
			})
			if db.name == "postgres" {
				t.Run("signal run invisible in repeatable read", func(t *testing.T) {
					assertSignalAfterSnapshotInsert(t, shared, isolatedSQLStore(t, shared))
				})
			}
			t.Run("database lease clock", func(t *testing.T) {
				s := isolatedSQLStore(t, shared)
				r := request("server-clock")
				create(t, s, r)
				lease := acquire(t, s, r.RunID)
				renewed, err := s.Renew(t.Context(), lease, 2*time.Minute)
				check(t, err)
				if !renewed.ExpiresAt.After(lease.ExpiresAt) || renewed.Token != lease.Token {
					t.Fatalf("renewal with the database clock = %+v, acquired = %+v", renewed, lease)
				}
				due, err := s.Due(t.Context(), store.DueRequest{
					Filter:     store.WorkerFilter{Definitions: []store.DefinitionKey{definition}},
					LogicalNow: now.Add(100 * time.Hour), Limit: 1,
				})
				check(t, err)
				if len(due) != 0 {
					t.Fatalf("logical time made a live lease due: %+v", due)
				}
			})
		})
	}
}

func assertSignalInRepeatableRead(t *testing.T, db *gorm.DB, s *gormstore.Store, dialect string) {
	t.Helper()
	req := request("snapshot")
	req.Tokens = []string{"token"}
	create(t, s, req)
	_, err := s.Finish(t.Context(), acquire(t, s, req.RunID),
		store.Outcome{Kind: store.OutcomeFailed, Now: now, Error: "initial failure"})
	check(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tx := db.WithContext(ctx).Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	check(t, tx.Error)
	defer tx.Rollback()
	bound := s.WithTx(tx)
	snapshot, found, err := bound.Find(ctx, req.RunID)
	check(t, err)
	if !found || snapshot.Status != store.StatusFailed {
		t.Fatalf("initial snapshot = %+v", snapshot)
	}
	retried, err := s.Retry(ctx, store.RetryRequest{RunID: req.RunID, Now: now})
	check(t, err)
	if !retried {
		t.Fatal("retry did not reactivate the run")
	}
	delivery := workflows.Signal[string]{RunID: req.RunID, Token: "token", MessageID: "callback", Value: "approved"}
	client, err := workflows.NewClient(bound)
	check(t, err)
	sent, err := client.Signal(ctx, delivery)
	if dialect == "mysql" {
		check(t, err)
		if sent.Kind != workflows.SignalStored || sent.Sequence != 1 {
			t.Fatalf("current read did not recover the active target: %+v", sent)
		}
		check(t, tx.Commit().Error)
		return
	}
	if err == nil || sent.Kind == workflows.SignalNoOwner {
		t.Fatalf("signal under stale snapshot = %+v, %v", sent, err)
	}
	check(t, tx.Rollback().Error)
	client, err = workflows.NewClient(s)
	check(t, err)
	sent, err = client.Signal(ctx, delivery)
	check(t, err)
	if sent.Kind != workflows.SignalStored || sent.Sequence != 1 {
		t.Fatalf("signal after retry = %+v", sent)
	}
}

func assertSignalAfterSnapshotInsert(t *testing.T, db *gorm.DB, s *gormstore.Store) {
	t.Helper()
	create(t, s, request("baseline"))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tx := db.WithContext(ctx).Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	check(t, tx.Error)
	defer tx.Rollback()
	bound := s.WithTx(tx)
	_, found, err := bound.Find(ctx, "baseline")
	check(t, err)
	if !found {
		t.Fatal("baseline did not establish the snapshot")
	}
	req := request("newly-inserted")
	req.Tokens = []string{"token"}
	create(t, s, req)
	client, err := workflows.NewClient(bound)
	check(t, err)
	sent, err := client.Signal(ctx, workflows.Signal[string]{
		RunID: req.RunID, Token: "token", MessageID: "callback", Value: "approved",
	})
	if !errors.Is(err, gormstore.ErrSignalSnapshot) || sent.Kind == workflows.SignalNoOwner {
		t.Fatalf("signal for a run outside the snapshot = %+v, %v", sent, err)
	}
}

func isolatedSQLStore(t *testing.T, db *gorm.DB, opts ...gormstore.Option) *gormstore.Store {
	t.Helper()
	prefix := "wf_test_" + strings.ToLower(rand.Text()[:12]) + "_"
	s := migrate(t, db, append(opts, gormstore.WithPrefix(prefix))...)
	t.Cleanup(func() {
		all := s.TableNames().All()
		slices.Reverse(all)
		args := make([]any, len(all))
		for i, name := range all {
			args[i] = name
		}
		if err := db.Migrator().DropTable(args...); err != nil {
			t.Errorf("drop test tables: %v", err)
		}
	})
	return s
}

func openSQLite(t *testing.T) *gorm.DB {
	t.Helper()
	return openSQLiteFile(t, filepath.Join(t.TempDir(), "workflow.db"))
}

func openSQLiteFile(t *testing.T, path string) *gorm.DB {
	t.Helper()
	return openDB(t, sqlite.Open("file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"))
}

func openDB(t *testing.T, dialector gorm.Dialector) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	check(t, err)
	sql, err := db.DB()
	check(t, err)
	t.Cleanup(func() { check(t, sql.Close()) })
	return db
}

func migrate(t *testing.T, db *gorm.DB, opts ...gormstore.Option) *gormstore.Store {
	t.Helper()
	s, err := gormstore.New(db, opts...)
	check(t, err)
	check(t, s.Migrate(t.Context()))
	return s
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
