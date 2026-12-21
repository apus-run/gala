package sqlite_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/apus-run/gala/components/bdb"
	"github.com/apus-run/gala/components/bdb/driver/sqlite"
	"github.com/apus-run/gala/components/bdb/migrate"
	"github.com/apus-run/gala/components/bdb/page"
	"github.com/uptrace/bun"
	modernsqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func TestSQLiteNativeConnectorAndUnwrap(t *testing.T) {
	t.Parallel()
	drv := sqlite.New()
	if _, err := drv.OpenConnector("file:bad.db?vfs=%zz"); err == nil {
		t.Error("expected invalid DSN to fail before connecting")
	}
	connector, connectorErr := drv.OpenConnector(":memory:")
	if connectorErr != nil {
		t.Fatal(connectorErr)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if conn, err := connector.Connect(ctx); !errors.Is(err, context.Canceled) {
		if conn != nil {
			conn.Close()
		}
		t.Errorf("canceled connect: %v", err)
	}
	p := openMemory(t)
	db, ok := bdb.Unwrap(p)
	if !ok {
		t.Fatal("unable to unwrap primary")
	}
	conn, err := db.DB.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	limit, err := modernsqlite.Limit(conn, sqlite3.SQLITE_LIMIT_VARIABLE_NUMBER, -1)
	if err != nil || limit <= 0 {
		t.Fatalf("native variable limit = %d, err = %v", limit, err)
	}
}

func TestDefaultLogHidesBunBindings(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	p := openMemory(t, bdb.WithHooks(bdb.NewLogHook(logger, bdb.LogHookOptions{})))
	ctx := t.Context()
	if _, err := p.DB(ctx).ExecContext(ctx, "INSERT INTO private_table VALUES (?)", "private-value"); err == nil {
		t.Fatal("expected missing table error")
	}
	if text := logs.String(); !strings.Contains(text, "sql operation failed") || strings.Contains(text, "private") {
		t.Fatalf("unexpected error log: %s", text)
	}
}

func TestSQLiteReadOnlyReplica(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dsn := "file:" + filepath.Join(t.TempDir(), "readonly.db")
	p, openErr := bdb.NewDB(ctx, sqlite.New(), dsn, bdb.WithReplicas(dsn+"?mode=ro"))
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer p.Close()
	if _, err := p.SQL(ctx).ExecContext(ctx, "CREATE TABLE items (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	err := p.TX(ctx, func(txCtx context.Context) error {
		var count int
		if err := p.SQL(txCtx).QueryRowContext(txCtx, "SELECT count(*) FROM items").Scan(&count); err != nil {
			return err
		}
		_, err := p.SQL(txCtx).ExecContext(txCtx, "INSERT INTO items VALUES (1)")
		return err
	}, bdb.WithReadOnly())
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) || sqliteErr.Code()&0xff != 8 { // SQLITE_READONLY
		t.Fatalf("expected SQLite read-only error, got %v", err)
	}
}

type itemModel struct {
	bun.BaseModel `bun:"table:items"`
	ID            int64  `bun:"id,pk,autoincrement"`
	Code          string `bun:"code,notnull,unique"`
	Qty           int    `bun:"qty,notnull"`
}

type parentModel struct {
	bun.BaseModel `bun:"table:parents"`
	ID            int64         `bun:"id,pk"`
	Children      []*childModel `bun:"rel:has-many,join:id=parent_id"`
}

type childModel struct {
	bun.BaseModel `bun:"table:children"`
	ID            int64 `bun:"id,pk"`
	ParentID      int64
}

func TestPaginatePreservesWherePK(t *testing.T) {
	t.Parallel()
	p := openMemory(t)
	ctx := t.Context()
	if _, err := p.SQL(ctx).ExecContext(ctx, `
		CREATE TABLE items (id INTEGER PRIMARY KEY, code TEXT, qty INTEGER);
		INSERT INTO items VALUES (1,'a',1),(2,'b',2),(3,'c',3)`); err != nil {
		t.Fatal(err)
	}
	keys := []itemModel{{ID: 2}, {ID: 3}}
	q := p.DB(ctx).NewSelect().Model(&keys).WherePK()
	before := q.String()
	for i, want := range []int64{2, 3} {
		result, err := page.Paginate[itemModel](ctx, q, page.Request{Page: i + 1, PageSize: 1}, page.SortWhitelist{Default: "id ASC"})
		if err != nil || result.Total != 2 || len(result.Items) != 1 || result.Items[0].ID != want {
			t.Fatalf("page %d: %+v, err=%v", i+1, result, err)
		}
	}
	if q.String() != before || len(keys) != 2 || keys[0].Code != "" || keys[1].Code != "" {
		t.Fatalf("input changed: %s, %+v", q, keys)
	}
}

func TestPaginateReusesQueryAndLoadsRelations(t *testing.T) {
	t.Parallel()
	p := openMemory(t)
	ctx := t.Context()
	_, err := p.SQL(ctx).ExecContext(ctx, `
		CREATE TABLE parents (id INTEGER PRIMARY KEY);
		CREATE TABLE children (id INTEGER PRIMARY KEY, parent_id INTEGER);
		INSERT INTO parents VALUES (1),(2),(3);
		INSERT INTO children VALUES (10,1),(20,2);`)
	if err != nil {
		t.Fatal(err)
	}
	var parents []parentModel
	q := p.DB(ctx).NewSelect().Model(&parents).Relation("Children").Where("id IN (?)", bun.List([]int64{1, 2}))
	before := q.String()
	load := func(dir string) *page.Result[parentModel] {
		t.Helper()
		result, err := page.Paginate[parentModel](ctx, q,
			page.Request{PageSize: 1, SortBy: "id", SortDir: dir},
			page.SortWhitelist{Allowed: map[string]string{"id": "id"}})
		if err != nil || result.Total != 2 || len(result.Items) != 1 {
			t.Fatalf("page = %+v, err = %v", result, err)
		}
		return result
	}
	asc, desc := load("asc"), load("desc")
	for i, result := range []*page.Result[parentModel]{asc, desc} {
		row := result.Items[0]
		if row.ID != int64(i+1) || len(row.Children) != 1 || row.Children[0].ID != 10*row.ID {
			t.Errorf("page %d: %+v", i, row)
		}
	}
	if q.String() != before || parents != nil {
		t.Fatalf("base query or destination changed: %s %+v", q, parents)
	}
}

func TestSQLiteBunAndSqlcSharedTxSavepointMigratePaginate(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "test.db")
	ctx := context.Background()

	provider, openErr := bdb.NewDB(ctx, sqlite.New(), "file:"+dbPath)
	if openErr != nil {
		t.Fatalf("bdb.NewDB: %v", openErr)
	}
	defer provider.Close()

	var journalMode string
	if err := provider.SQL(ctx).QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatalf("pragma journal_mode: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("expected wal mode, got %q", journalMode)
	}

	migFS := fstest.MapFS{
		"20261220000001_init.up.sql": &fstest.MapFile{
			Data: []byte(`CREATE TABLE items (id INTEGER PRIMARY KEY AUTOINCREMENT, code TEXT NOT NULL UNIQUE, qty INTEGER NOT NULL);`),
		},
		"20261220000001_init.down.sql": &fstest.MapFile{
			Data: []byte(`DROP TABLE items;`),
		},
	}
	mg, migrateErr := migrate.New(provider, migFS)
	if migrateErr != nil {
		t.Fatalf("migrate.New: %v", migrateErr)
	}
	if _, err := mg.Up(ctx); err != nil {
		t.Fatalf("Migrator.Up: %v", err)
	}

	afterCommitRan := false
	err := provider.TX(ctx, func(txCtx context.Context) error {
		if _, err := provider.SQL(txCtx).ExecContext(txCtx, `INSERT INTO items(code, qty) VALUES (?, ?)`, "A-001", 10); err != nil {
			return err
		}
		if _, err := provider.DB(txCtx).NewUpdate().Model((*itemModel)(nil)).Set("qty = qty + 5").Where("code = ?", "A-001").Exec(txCtx); err != nil {
			return err
		}

		_ = provider.TX(txCtx, func(spCtx context.Context) error {
			if _, err := provider.SQL(spCtx).ExecContext(spCtx, `INSERT INTO items(code, qty) VALUES (?, ?)`, "ROLLBACK-ME", 99); err != nil {
				return err
			}
			return errors.New("abort inner savepoint")
		})

		return bdb.AfterCommit(txCtx, func(outCtx context.Context) error {
			afterCommitRan = true
			return nil
		})
	})
	if err != nil {
		t.Fatalf("TX: %v", err)
	}
	if !afterCommitRan {
		t.Fatal("expected AfterCommit hook to execute")
	}

	_, dupErr := provider.SQL(ctx).ExecContext(ctx, `INSERT INTO items(code, qty) VALUES (?, ?)`, "A-001", 1)
	if !bdb.IsDuplicateKey(dupErr) {
		t.Fatalf("expected IsDuplicateKey=true, got %v", dupErr)
	}

	result, err := page.Paginate[itemModel](ctx,
		provider.DB(ctx).NewSelect(),
		page.Request{Page: 1, PageSize: 10, SortBy: "id; DROP TABLE items;--", SortDir: "desc"},
		page.SortWhitelist{Allowed: map[string]string{"qty": "qty"}, Default: "id ASC"},
	)
	if err != nil {
		t.Fatalf("Paginate: %v", err)
	}
	if result.Total != 1 || len(result.Items) != 1 || result.Items[0].Code != "A-001" || result.Items[0].Qty != 15 {
		t.Fatalf("unexpected page: %+v", result)
	}
}
