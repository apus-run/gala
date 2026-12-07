package db

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/plugin/dbresolver"
)

// DB provider tests
func TestNewDB(t *testing.T) {
	prov, err := NewDB(sqlite.Open(":memory:"))
	if err != nil {
		t.Fatalf("NewDB failed: %v", err)
	}
	if prov == nil {
		t.Fatal("NewDB returned nil provider")
	}
}

func TestProvider_NewSession(t *testing.T) {
	prov, _ := NewDB(sqlite.Open(":memory:"))
	ctx := context.Background()
	db := prov.(*provider).DB(ctx)
	if db == nil {
		t.Fatal("NewSession returned nil")
	}
	if db.Statement.Context != ctx {
		t.Fatal("NewSession did not set context")
	}
}

func TestProvider_Transaction(t *testing.T) {
	prov, _ := NewDB(sqlite.Open(":memory:"))
	ctx := context.Background()
	called := false
	err := prov.(*provider).TX(ctx, func(ctx context.Context) error {
		called = true
		return nil
	})
	if err != nil {
		t.Fatalf("Transaction failed: %v", err)
	}
	if !called {
		t.Fatal("Transaction did not call function")
	}
}

func TestProvider_Transaction_Error(t *testing.T) {
	prov, _ := NewDB(sqlite.Open(":memory:"))
	ctx := context.Background()
	testErr := errors.New("test error")
	err := prov.(*provider).TX(ctx, func(ctx context.Context) error {
		return testErr
	})
	if err == nil || err.Error() != testErr.Error() {
		t.Fatalf("Transaction did not propagate error, got: %v", err)
	}
}

type txItem struct {
	ID   uint
	Name string
}

func openTxDB(t *testing.T, name ...string) Provider {
	t.Helper()
	dsn := "file:" + t.Name() + strings.Join(name, "") + "?mode=memory&cache=shared"
	prov, err := NewDB(sqlite.Open(dsn))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = prov.Close() })
	if err := prov.DB(context.Background()).AutoMigrate(&txItem{}); err != nil {
		t.Fatal(err)
	}
	return prov
}

func TestTxValueCommit(t *testing.T) {
	p := openTxDB(t)
	type callerKey struct{}
	ctx := context.WithValue(t.Context(), callerKey{}, "caller")
	var applied []string
	first := OptionFunc(func(*Options) { applied = append(applied, "first") })
	second := OptionFunc(func(*Options) { applied = append(applied, "second") })

	got, err := TxValue(ctx, p, func(txCtx context.Context) (txItem, error) {
		require.Equal(t, "caller", txCtx.Value(callerKey{}))
		require.Equal(t, []string{"first", "second"}, applied)
		item := txItem{Name: "committed"}
		err := p.DB(txCtx).Create(&item).Error
		return item, err
	}, first, second)
	require.NoError(t, err)
	require.NotZero(t, got.ID)
	var stored txItem
	require.NoError(t, p.DB(ctx).First(&stored, got.ID).Error)
	require.Equal(t, stored, got)
}

func TestTxValueCallbackError(t *testing.T) {
	p := openTxDB(t)
	ctx := t.Context()
	wantErr := errors.New("reject insert")
	got, err := TxValue(ctx, p, func(txCtx context.Context) (uint, error) {
		item := txItem{Name: "rolled back"}
		require.NoError(t, p.DB(txCtx).Create(&item).Error)
		require.NotZero(t, item.ID)
		return item.ID, wantErr
	})
	require.Same(t, wantErr, err)
	require.Zero(t, got)
	var count int64
	require.NoError(t, p.DB(ctx).Model(&txItem{}).Count(&count).Error)
	require.Zero(t, count)
}

func TestTxValueCommitError(t *testing.T) {
	p, err := NewDB(sqlite.Open(filepath.Join(t.TempDir(), "deferred.db") + "?_foreign_keys=on"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	ctx := t.Context()
	session := p.DB(ctx)
	require.NoError(t, session.Exec(`CREATE TABLE nodes (
		id INTEGER PRIMARY KEY,
		parent_id INTEGER REFERENCES nodes(id) DEFERRABLE INITIALLY DEFERRED
	)`).Error)

	got, err := TxValue(ctx, p, func(txCtx context.Context) (int, error) {
		require.NoError(t, p.DB(txCtx).Exec("INSERT INTO nodes (id, parent_id) VALUES (?, ?)", 1, 99).Error)
		return 1, nil
	})
	require.Same(t, gorm.ErrForeignKeyViolated, err)
	require.Zero(t, got)
	var count int64
	require.NoError(t, session.Table("nodes").Count(&count).Error)
	require.Zero(t, count)
}

// DB(ctx) 在 TX 传入的 ctx 下落在事务上：fn 返回错误时，经 DB(ctx) 的写入一并回滚。
func TestProvider_TXPropagatesThroughContext(t *testing.T) {
	prov := openTxDB(t)
	ctx := context.Background()
	rollback := errors.New("rollback")

	err := prov.TX(ctx, func(ctx context.Context) error {
		if err := prov.DB(ctx).Create(&txItem{Name: "a"}).Error; err != nil {
			return err
		}
		var n int64
		if err := prov.DB(ctx).Model(&txItem{}).Count(&n).Error; err != nil || n != 1 {
			t.Fatalf("in-tx count = %d, err = %v, want 1", n, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("TX err = %v, want rollback", err)
	}

	var n int64
	prov.DB(ctx).Model(&txItem{}).Count(&n)
	if n != 0 {
		t.Fatalf("after rollback count = %d, want 0", n)
	}
}

// 嵌套 TX 走 savepoint：内层失败只回滚内层，外层提交。
func TestProvider_TXNested(t *testing.T) {
	prov := openTxDB(t)
	ctx := context.Background()

	err := prov.TX(ctx, func(ctx context.Context) error {
		if err := prov.DB(ctx).Create(&txItem{Name: "outer"}).Error; err != nil {
			return err
		}
		_ = prov.TX(ctx, func(ctx context.Context) error {
			prov.DB(ctx).Create(&txItem{Name: "inner"})
			return errors.New("inner fails")
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	var names []string
	prov.DB(ctx).Model(&txItem{}).Pluck("name", &names)
	if len(names) != 1 || names[0] != "outer" {
		t.Fatalf("names = %v, want [outer]", names)
	}
}

// 每次打开连接都在自己的配置上开启 TranslateError。
func TestWithTranslateError(t *testing.T) {
	cfg := &gorm.Config{SkipDefaultTransaction: true}
	input := []gorm.Option{nil, cfg}
	opts := withTranslateError(input)
	applied := opts[1].(*gorm.Config)
	require.NotSame(t, cfg, applied)
	require.True(t, applied.TranslateError)
	require.True(t, applied.SkipDefaultTransaction)
	require.False(t, cfg.TranslateError)
	require.Same(t, cfg, input[1])

	opts = withTranslateError(nil)
	if c, ok := opts[0].(*gorm.Config); len(opts) != 1 || !ok || !c.TranslateError {
		t.Fatalf("opts = %v", opts)
	}
}

func TestNewDBSharedConfigKeepsProviderWritesIsolated(t *testing.T) {
	cfg := &gorm.Config{ClauseBuilders: map[string]clause.ClauseBuilder{}, Plugins: map[string]gorm.Plugin{}}
	opts := []gorm.Option{nil, cfg}
	dir := t.TempDir()
	first, err := NewDB(sqlite.Open(filepath.Join(dir, "orders.db")), opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Close() })
	second, err := NewDB(sqlite.Open(filepath.Join(dir, "billing.db")), opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Close() })

	ctx := t.Context()
	for _, p := range []Provider{first, second} {
		require.NoError(t, p.DB(ctx).AutoMigrate(&txItem{}))
	}
	require.NoError(t, second.DB(ctx).Create(&txItem{Name: "invoice"}).Error)
	require.NoError(t, first.DB(ctx).Create(&txItem{Name: "order"}).Error)
	for _, item := range []struct {
		p    Provider
		name string
	}{{first, "order"}, {second, "invoice"}} {
		var names []string
		require.NoError(t, item.p.DB(ctx).Model(&txItem{}).Pluck("name", &names).Error)
		require.Equal(t, []string{item.name}, names)
	}
	require.Nil(t, opts[0], "GORM's option sort must be private to the open")
	require.Same(t, cfg, opts[1])
	require.Empty(t, cfg.ClauseBuilders)
	require.Nil(t, cfg.ConnPool)
}

type configure func(*gorm.Config)

func (f configure) Apply(c *gorm.Config) error {
	f(c)
	return nil
}

func (configure) AfterInitialize(*gorm.DB) error { return nil }

func TestNewDBTranslatesErrorsWithCustomOptions(t *testing.T) {
	var cfg *gorm.Config
	p, err := NewDB(sqlite.Open(":memory:"), cfg, configure(func(c *gorm.Config) {
		c.TranslateError = false
	}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	q := p.DB(t.Context())
	require.NoError(t, q.AutoMigrate(&txItem{}))
	require.NoError(t, q.Create(&txItem{ID: 1}).Error)
	require.ErrorIs(t, q.Create(&txItem{ID: 1}).Error, gorm.ErrDuplicatedKey)
}

// NewDB 总是开启 TranslateError：唯一键冲突统一为 gorm.ErrDuplicatedKey。
func TestNewDB_TranslatesErrors(t *testing.T) {
	prov := openTxDB(t)
	ctx := context.Background()
	if err := prov.DB(ctx).Create(&txItem{ID: 1}).Error; err != nil {
		t.Fatal(err)
	}
	err := prov.DB(ctx).Create(&txItem{ID: 1}).Error
	if !errors.Is(err, gorm.ErrDuplicatedKey) {
		t.Fatalf("err = %v, want gorm.ErrDuplicatedKey", err)
	}
}

// 两个 Provider 的事务互不串用：mainDB.TX 的 ctx 交给 statsDB.DB，
// 写入落在 statsDB 自己的库，不随 mainDB 回滚。
func TestProvider_TXIsolatedPerProvider(t *testing.T) {
	mainDB := openTxDB(t, "main")
	statsDB := openTxDB(t, "stats")
	ctx := context.Background()
	rollback := errors.New("rollback")

	err := mainDB.TX(ctx, func(ctx context.Context) error {
		if err := mainDB.DB(ctx).Create(&txItem{Name: "main"}).Error; err != nil {
			return err
		}
		if err := statsDB.DB(ctx).Create(&txItem{Name: "stats"}).Error; err != nil {
			return err
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("TX err = %v, want rollback", err)
	}

	var mainNames, statsNames []string
	mainDB.DB(ctx).Model(&txItem{}).Pluck("name", &mainNames)
	statsDB.DB(ctx).Model(&txItem{}).Pluck("name", &statsNames)
	if len(mainNames) != 0 {
		t.Fatalf("main = %v, want [] (rolled back)", mainNames)
	}
	if len(statsNames) != 1 || statsNames[0] != "stats" {
		t.Fatalf("stats = %v, want [stats]", statsNames)
	}
}

type softItem struct {
	ID        uint
	Name      string
	DeletedAt gorm.DeletedAt
}

func TestNewDB_OpenError(t *testing.T) {
	if _, err := NewDB(sqlite.Open("/nonexistent-dir/x.db")); err == nil {
		t.Fatal("NewDB on an unopenable path should fail")
	}
}

type fakeProvider struct{ Provider }

func TestUnwrap(t *testing.T) {
	prov := openTxDB(t)
	if g, ok := Unwrap(prov); !ok || g == nil {
		t.Fatalf("Unwrap(real) = %v, %v", g, ok)
	}
	if g, ok := Unwrap(fakeProvider{}); ok || g != nil {
		t.Fatalf("Unwrap(foreign) = %v, %v, want nil,false", g, ok)
	}
	if g, ok := Unwrap(&provider{}); ok || g != nil {
		t.Fatalf("Unwrap(empty provider) = %v, %v, want nil,false", g, ok)
	}
}

func TestProvider_Close(t *testing.T) {
	if err := (&provider{}).Close(); err != nil {
		t.Fatalf("Close on empty provider = %v, want nil", err)
	}

	prov, err := NewDB(sqlite.Open("file:" + t.Name() + "?mode=memory&cache=shared"))
	if err != nil {
		t.Fatal(err)
	}
	if err := prov.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}
	if err := prov.DB(context.Background()).Exec("SELECT 1").Error; err == nil {
		t.Fatal("query after Close should fail")
	}
}

func TestProviderCloseReportsExternallyManagedPool(t *testing.T) {
	source := openTxDB(t)
	raw, _ := Unwrap(source)
	p, err := NewDB(&sqlite.Dialector{Conn: struct{ gorm.ConnPool }{raw.ConnPool}})
	require.NoError(t, err)
	require.ErrorIs(t, p.Close(), gorm.ErrInvalidDB)
	require.NoError(t, source.DB(t.Context()).Exec("SELECT 1").Error)
}

func TestApply(t *testing.T) {
	o := NewOptions(WithMaster(), Debug(), WithDeleted(), WithSelectForUpdate())
	if !o.withMaster || !o.debug || !o.withDeleted || !o.selectForUpdate {
		t.Fatalf("Apply did not set all flags: %+v", o)
	}
	if o := NewOptions(); o.withMaster || o.debug || o.withDeleted || o.selectForUpdate || o.tx != nil {
		t.Fatalf("NewOptions() should be the zero Options, got %+v", o)
	}
}

// WithTransaction 让 DB 落在调用方已有的事务上。
func TestDB_WithTransaction(t *testing.T) {
	prov := openTxDB(t)
	ctx := context.Background()
	raw, _ := Unwrap(prov)

	tx := raw.Begin()
	if err := prov.DB(ctx, WithTransaction(tx)).Create(&txItem{Name: "x"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback().Error; err != nil {
		t.Fatal(err)
	}

	var n int64
	prov.DB(ctx).Model(&txItem{}).Count(&n)
	if n != 0 {
		t.Fatalf("count = %d, want 0 (row written through the rolled-back tx)", n)
	}
}

func TestDB_WithDeleted(t *testing.T) {
	prov := openTxDB(t)
	ctx := context.Background()
	if err := prov.DB(ctx).AutoMigrate(&softItem{}); err != nil {
		t.Fatal(err)
	}
	it := &softItem{Name: "gone"}
	prov.DB(ctx).Create(it)
	prov.DB(ctx).Delete(it)

	var visible, all int64
	prov.DB(ctx).Model(&softItem{}).Count(&visible)
	prov.DB(ctx, WithDeleted()).Model(&softItem{}).Count(&all)
	if visible != 0 || all != 1 {
		t.Fatalf("visible = %d, all = %d, want 0 and 1", visible, all)
	}
}

func TestDBOptionsPrivateToScopedTransactionCall(t *testing.T) {
	p := openTxDB(t)
	ctx := t.Context()
	g := p.DB(ctx)
	require.NoError(t, g.AutoMigrate(&softItem{}))
	require.NoError(t, g.Create(&[]softItem{{Name: "active"}, {Name: "archived"}}).Error)
	require.NoError(t, g.Where("name = ?", "archived").Delete(&softItem{}).Error)
	require.NoError(t, g.Transaction(func(tx *gorm.DB) error {
		scoped := WithTransaction(tx.Where("id > ?", 0))
		withDeleted := p.DB(ctx, scoped, WithDeleted(), WithSelectForUpdate())
		var rows []softItem
		require.NoError(t, withDeleted.Find(&rows).Error)
		require.Len(t, rows, 2)
		require.NoError(t, withDeleted.Where("name = ?", "archived").Find(&rows).Error)
		require.Len(t, rows, 1)
		require.NoError(t, withDeleted.Find(&rows).Error)
		require.Len(t, rows, 2)
		ordinary := p.DB(ctx, scoped)
		require.NotContains(t, ordinary.Statement.Clauses, "FOR")
		require.NoError(t, ordinary.Find(&rows).Error)
		require.Len(t, rows, 1)
		require.Equal(t, "active", rows[0].Name)
		return nil
	}))
}

func TestDB_WithSelectForUpdate(t *testing.T) {
	prov := openTxDB(t)
	ctx := context.Background()

	stmt := prov.DB(ctx, WithSelectForUpdate()).Statement
	c, ok := stmt.Clauses["FOR"]
	if !ok {
		t.Fatal("WithSelectForUpdate did not add a FOR clause")
	}
	if l, _ := c.Expression.(clause.Locking); l.Strength != "UPDATE" {
		t.Fatalf("locking = %+v, want UPDATE", c.Expression)
	}
	if _, ok := prov.DB(ctx).Statement.Clauses["FOR"]; ok {
		t.Fatal("FOR clause leaked into a plain DB(ctx)")
	}
}

func TestDB_Debug(t *testing.T) {
	prov := openTxDB(t)
	ctx := context.Background()

	var n int64
	if err := prov.DB(ctx, Debug()).Model(&txItem{}).Count(&n).Error; err != nil {
		t.Fatalf("Debug() session query failed: %v", err)
	}
	plain, debug := prov.DB(ctx).Logger, prov.DB(ctx, Debug()).Logger
	if plain == debug {
		t.Fatal("Debug() should switch to a different logger")
	}
}

// WithMaster 在读写分离下强制读主库：默认读副本，WithMaster 读主库。
func TestDB_WithMaster(t *testing.T) {
	ctx := context.Background()
	primary := "file:" + t.Name() + "primary?mode=memory&cache=shared"
	replica := "file:" + t.Name() + "replica?mode=memory&cache=shared"

	prov, err := NewDB(sqlite.Open(primary))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = prov.Close() })
	rep, err := gorm.Open(sqlite.Open(replica), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	repSQL, _ := rep.DB()
	t.Cleanup(func() { _ = repSQL.Close() })

	raw, _ := Unwrap(prov)
	for _, g := range []*gorm.DB{raw, rep} {
		if err := g.AutoMigrate(&txItem{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := raw.Use(dbresolver.Register(dbresolver.Config{
		Replicas: []gorm.Dialector{sqlite.Open(replica)},
	})); err != nil {
		t.Fatal(err)
	}

	rep.Create(&txItem{Name: "on-replica"})
	prov.DB(ctx, WithMaster()).Create(&txItem{Name: "on-primary"})

	var def, master []string
	prov.DB(ctx).Model(&txItem{}).Pluck("name", &def)
	prov.DB(ctx, WithMaster()).Model(&txItem{}).Pluck("name", &master)
	if len(def) != 1 || def[0] != "on-replica" {
		t.Fatalf("default read = %v, want [on-replica]", def)
	}
	if len(master) != 1 || master[0] != "on-primary" {
		t.Fatalf("WithMaster read = %v, want [on-primary]", master)
	}
}

func TestIsReadOnlySQL(t *testing.T) {
	for _, sql := range []string{
		"SELECT * FROM users", "  select id from users where id = 1", "(SELECT 1);",
		"SAVEPOINT sp1", "RELEASE SAVEPOINT sp1", "ROLLBACK TO sp1",
	} {
		if !isReadOnlySQL(sql) {
			t.Errorf("classified read-only SQL as a write: %q", sql)
		}
	}
	for _, sql := range []string{
		"SELECT * FROM users FOR UPDATE", "SELECT * FROM users for share",
		"SELECT * FROM users FOR NO KEY UPDATE", "SELECT * FROM users LOCK IN SHARE MODE",
		"SELECT id INTO archived FROM users", "SELECT 1; UPDATE users SET a=1", "WITH cte AS (UPDATE users SET a=1 RETURNING *) SELECT * FROM cte",
		"INSERT INTO users (name) VALUES ('a')", "UPDATE users SET name = 'b'", "DELETE FROM users", "",
	} {
		if isReadOnlySQL(sql) {
			t.Errorf("classified possible write as read-only: %q", sql)
		}
	}
}
