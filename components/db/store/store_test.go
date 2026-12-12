package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/callbacks"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
	"gorm.io/plugin/dbresolver"

	galadb "github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/mocks"
	"github.com/apus-run/gala/components/db/page"
	"github.com/apus-run/gala/components/db/where"

	genericStore "github.com/apus-run/gala/components/db/store"
)

// ---------------------------------data-------------------------------------------
// 确保 dataStore 实现了 DataStore 接口.
var _ DataStore = (*datastore)(nil)

// DataStore 定义了 Store 层需要实现的方法.
type DataStore interface {
	galadb.Provider

	User() UserStore
}

// datastore 在 db.Provider 之上挂载各业务 store.
type datastore struct {
	galadb.Provider
}

// User 返回一个实现了 UserStore 接口的实例.
func (store *datastore) User() UserStore {
	return newUserStore(store)
}

// ------------------------------------dao----------------------------------------
// 确保 userStore 实现了 UserStore 接口.
var _ UserStore = (*userStore)(nil)

type UserModel struct {
	ID   int64  `gorm:"primaryKey"`
	Name string `gorm:"size:255"`
}

type UserStore interface {
	Create(ctx context.Context, obj *UserModel) error
	Update(ctx context.Context, obj *UserModel) error
	Delete(ctx context.Context, opts *where.Options) error
	Get(ctx context.Context, opts *where.Options) (*UserModel, error)
	List(ctx context.Context, opts *where.Options) (int64, []*UserModel, error)
	Count(ctx context.Context, opts *where.Options) (count int64, err error)
	Pluck(ctx context.Context, column string, opts *where.Options) (rets []any, err error)

	UserExpansionStore
}

// UserExpansion 定义了用户操作的附加方法.
type UserExpansionStore interface {
	FindByUsername(ctx context.Context, opts *where.Options) (*UserModel, error)
}

type userStore struct {
	store *datastore
	*genericStore.Store[UserModel]
}

func newUserStore(store *datastore) *userStore {
	return &userStore{
		store: store,
		Store: genericStore.NewStore[UserModel](store),
	}
}

// FindByUsername implements [UserStore].
func (u *userStore) FindByUsername(ctx context.Context, opts *where.Options) (*UserModel, error) {
	var user UserModel
	err := opts.Where(u.store.DB(ctx)).First(&user).Error
	if err != nil {
		return nil, err
	}
	return &user, nil
}

// ------------------------------------repo----------------------------------------
type UserRequest struct {
	ID   int64
	Name string
}

type UserResponse struct {
	ID   int64
	Name string
}

type LoginRequest struct {
	Name string
}

type LoginResponse struct {
	Token string
}

var _ UserRepository = (*userRepository)(nil)

type UserRepository interface {
	Create(ctx context.Context, rq *UserRequest) (*UserResponse, error)
	Get(ctx context.Context, rq *UserRequest) (*UserResponse, error)
	Login(ctx context.Context, rq *LoginRequest) (*LoginResponse, error)
}

type userRepository struct {
	store DataStore
}

func NewUserRepository(store DataStore) UserRepository {
	return &userRepository{
		store: store,
	}
}

// Create implements [UserRepository].
func (u *userRepository) Create(ctx context.Context, rq *UserRequest) (*UserResponse, error) {
	userM := UserModel{ID: rq.ID, Name: rq.Name}

	if err := u.store.User().Create(ctx, &userM); err != nil {
		return nil, err
	}

	return &UserResponse{ID: userM.ID, Name: userM.Name}, nil
}

// Get implements [UserRepository].
func (u *userRepository) Get(ctx context.Context, rq *UserRequest) (*UserResponse, error) {
	userM, err := u.store.User().Get(ctx, where.T(ctx))
	if err != nil {
		return nil, err
	}

	return &UserResponse{
		ID:   userM.ID,
		Name: userM.Name,
	}, nil
}

// Login implements [UserRepository].
func (u *userRepository) Login(ctx context.Context, rq *LoginRequest) (*LoginResponse, error) {
	// 获取登录用户的所有信息
	whr := where.F("name", rq.Name)
	_, err := u.store.User().Get(ctx, whr)
	if err != nil {
		return nil, errors.New("User Not Found")
	}

	// 密码加密

	// 生成 Token

	return &LoginResponse{
		Token: "ssss",
	}, nil
}

// ----------------------------------------------------------------------------

// setupTestDB 为每个测试打开一个独立的 SQLite 内存库。
//
// 注意两点：
//   - SQLite 的 ":memory:" 是「每个连接一个库」，连接池换连接就会看不到表，
//     所以用带名字的 shared cache DSN，把库限定在单个测试内；
//   - MaxOpenConns(1) 让同一个库只有一个连接，避免并发写时的 database is locked。
func setupTestDB(t *testing.T) (*gorm.DB, *datastore) {
	t.Helper()

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())
	provider, err := galadb.NewDB(sqlite.Open(dsn))
	if err != nil {
		t.Fatalf("Failed to open test database: %v", err)
	}
	db, _ := galadb.Unwrap(provider)

	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("Failed to get sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = provider.Close() })

	if err := db.AutoMigrate(&UserModel{}); err != nil {
		t.Fatalf("Failed to migrate test database: %v", err)
	}
	return db, &datastore{Provider: provider}
}

func TestStore_Create(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)

	ctx := context.Background()
	obj := &UserModel{Name: "Test Name"}

	err := store.Create(ctx, obj)
	assert.NoError(t, err)
	assert.NotZero(t, obj.ID)

	var result UserModel
	err = db.First(&result, obj.ID).Error
	assert.NoError(t, err)
	assert.Equal(t, obj.Name, result.Name)
}

func TestStoreCreateBatchRollsBackEarlierBatches(t *testing.T) {
	g, p := setupTestDB(t)
	ctx := t.Context()
	s := genericStore.NewStore[UserModel](p)
	require.NoError(t, s.Create(ctx, &UserModel{ID: 999, Name: "existing"}))
	rows := make([]UserModel, 101)
	for i := range rows {
		rows[i].ID = int64(i + 1)
	}
	rows[100].ID = 999
	require.ErrorIs(t, s.CreateBatch(ctx, rows), gorm.ErrDuplicatedKey)
	var got []UserModel
	require.NoError(t, g.Find(&got).Error)
	require.Equal(t, []UserModel{{ID: 999, Name: "existing"}}, got)

	rows[100].ID = 0 // Let the database assign this ID on retry.
	require.NoError(t, s.CreateBatch(ctx, rows))
	require.NotZero(t, rows[100].ID)
	total, err := s.Count(ctx, nil)
	require.NoError(t, err)
	require.EqualValues(t, 102, total)
}

func TestStore_Update(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)

	ctx := context.Background()
	obj := &UserModel{Name: "Old Name"}
	db.Create(obj)

	obj.Name = "New Name"
	err := store.Update(ctx, obj)
	assert.NoError(t, err)

	var result UserModel
	err = db.First(&result, obj.ID).Error
	assert.NoError(t, err)
	assert.Equal(t, "New Name", result.Name)
}

// Update 不能把不存在的主键变成一次插入。
func TestStore_UpdateDoesNotInsertMissingRow(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)

	err := store.Update(context.Background(), &UserModel{ID: 9999, Name: "ghost"})
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)

	var n int64
	db.Model(&UserModel{}).Count(&n)
	assert.EqualValues(t, 0, n, "Update must not create a row")
}

// 零值字段必须能被更新（Updates(struct) 默认会跳过零值）。
func TestStore_UpdateWritesZeroValues(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)

	obj := &UserModel{Name: "named"}
	db.Create(obj)
	obj.Name = ""
	assert.NoError(t, store.Update(context.Background(), obj))

	var got UserModel
	assert.NoError(t, db.First(&got, obj.ID).Error)
	assert.Equal(t, "", got.Name)
}

type stockItem struct {
	SKU    string `gorm:"column:stock_code;primaryKey"`
	Name   string
	Stock  int
	Active bool
}

func TestStoreUpdateFieldsWritesExplicitZeros(t *testing.T) {
	g, p := setupTestDB(t)
	ctx := t.Context()
	require.NoError(t, g.AutoMigrate(&stockItem{}))
	items := []stockItem{{"A", "first", 10, true}, {"B", "second", 20, true}, {"C", "third", 30, true}}
	require.NoError(t, g.Create(&items).Error)
	s := genericStore.NewStore[stockItem](p)

	opts := where.F("active", true).S(clause.OrderByColumn{Column: clause.Column{Name: "stock_code"}}).O(1).L(1)
	// The explicit one-row window still selects B when a provider scope supplies a larger limit.
	scoped := g.Scopes(func(q *gorm.DB) *gorm.DB { return q.Limit(3) })
	require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
		return s.UpdateFields(txCtx, opts, map[string]any{"stock": 0, "active": false})
	}, galadb.WithTransaction(scoped)))
	require.ErrorIs(t, s.UpdateFields(ctx, nil, map[string]any{"stock": 1}), gorm.ErrMissingWhereClause)
	require.ErrorIs(t, s.UpdateFields(ctx, where.F("active"), nil), where.ErrInvalidFilter)
	require.NoError(t, s.UpdateFields(ctx, where.F("stock_code", "absent"), map[string]any{"stock": 1}))

	items[1].Stock, items[1].Active = 0, false
	var got []stockItem
	require.NoError(t, g.Order("stock_code").Find(&got).Error)
	require.Equal(t, items, got)
}

func TestStorePatchBatchByIDRollsBackAsAUnit(t *testing.T) {
	g, p := setupTestDB(t)
	g.DisableNestedTransaction = true
	ctx := t.Context()
	require.NoError(t, g.AutoMigrate(&stockItem{}))
	items := []stockItem{{"A", "first", 10, true}, {"B", "second", 20, true}}
	require.NoError(t, g.Create(&items).Error)
	s := genericStore.NewStore[stockItem](p)

	failing := []genericStore.Patch[stockItem]{
		{ID: "A", Values: stockItem{Stock: 99}},
		{ID: "absent", Values: stockItem{Stock: 1}},
	}
	require.ErrorIs(t, s.PatchBatchByID(ctx, failing), gorm.ErrRecordNotFound)
	require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
		require.ErrorIs(t, s.PatchBatchByID(txCtx, failing), gorm.ErrRecordNotFound)
		// Catch the failed batch and commit other patches in the same outer transaction.
		return s.PatchBatchByID(txCtx, []genericStore.Patch[stockItem]{
			{ID: "A", Values: stockItem{}},
			{ID: "B", Values: stockItem{Name: "renamed"}},
		})
	}))

	items[1].Name = "renamed"
	var got []stockItem
	require.NoError(t, g.Order("stock_code").Find(&got).Error)
	require.Equal(t, items, got)
}

func TestStoreRejectsInvalidModels(t *testing.T) {
	type invalidModel struct {
		ID      int
		Invalid chan int
	}
	type keylessModel struct{ Name string }
	g, provider := setupTestDB(t)
	require.NoError(t, g.Use(genericStore.ListSimplePlugin{}))
	pool := &recordingPool{ConnPool: g.Statement.ConnPool}
	g.Statement.ConnPool = pool
	ctx := t.Context()
	bad := genericStore.NewStore[invalidModel](provider)
	require.ErrorIs(t, bad.Update(ctx, &invalidModel{ID: 1}), schema.ErrUnsupportedDataType)
	result, err := bad.ListSimple(ctx, nil)
	require.ErrorIs(t, err, schema.ErrUnsupportedDataType)
	require.Equal(t, page.SimplePage[*invalidModel]{}, result)
	keyless := genericStore.NewStore[keylessModel](provider)
	require.ErrorIs(t, keyless.Update(ctx, &keylessModel{Name: "sample"}), gorm.ErrPrimaryKeyRequired)
	require.Empty(t, pool.queries)
	require.Empty(t, pool.execs)
}

func TestStoreUpdateUnchangedRowWithZeroAffected(t *testing.T) {
	g, p := setupTestDB(t)
	ctx := t.Context()
	users := genericStore.NewStore[UserModel](p)
	row := &UserModel{ID: 7, Name: "unchanged"}
	require.NoError(t, users.Create(ctx, row))
	// Simulate a database reporting changed rows when an UPDATE sets the same values.
	require.NoError(t, g.Exec("CREATE TRIGGER ignore_unchanged BEFORE UPDATE ON user_models WHEN OLD.name = NEW.name BEGIN SELECT RAISE(IGNORE); END").Error)
	require.NoError(t, users.Update(ctx, row))
	got, err := users.Get(ctx, where.F("id", row.ID))
	require.NoError(t, err)
	require.Equal(t, row, got)
	row.ID++
	require.ErrorIs(t, users.Update(ctx, row), gorm.ErrRecordNotFound)
}

func TestStoreEmptyPatchesSkipProvider(t *testing.T) {
	p := mocks.NewMockProvider(gomock.NewController(t))
	require.NoError(t, genericStore.NewStore[UserModel](p).PatchBatchByID(t.Context(), nil))
}

func TestStorePatchBatchNilPointerRollsBack(t *testing.T) {
	g, p := setupTestDB(t)
	row := UserModel{Name: "original"}
	require.NoError(t, g.Create(&row).Error)
	users := genericStore.NewStore[*UserModel](p)
	require.NoError(t, users.PatchBatchByID(t.Context(), []genericStore.Patch[*UserModel]{
		{ID: row.ID, Values: &UserModel{Name: "committed"}},
	}))
	var committed UserModel
	require.NoError(t, g.First(&committed, row.ID).Error)
	require.Equal(t, UserModel{ID: row.ID, Name: "committed"}, committed)

	err := users.PatchBatchByID(t.Context(), []genericStore.Patch[*UserModel]{
		{ID: row.ID, Values: &UserModel{Name: "changed"}},
		{ID: row.ID, Values: nil},
	})
	require.ErrorIs(t, err, gorm.ErrInvalidValue)
	var got UserModel
	require.NoError(t, g.First(&got, row.ID).Error)
	require.Equal(t, committed, got)
}

func TestStoreCompositePrimaryKey(t *testing.T) {
	type Stock struct {
		Tenant string `gorm:"primaryKey;column:tenant_code"`
		Number int    `gorm:"primaryKey;autoIncrement:false"`
		Qty    int
	}
	g, p := setupTestDB(t)
	ctx := t.Context()
	require.NoError(t, g.AutoMigrate(&Stock{}))
	items := []Stock{{"A", 1, 10}, {"B", 1, 20}, {"A", 2, 30}}
	require.NoError(t, g.Create(&items).Error)
	s := genericStore.NewStore[Stock](p)
	require.ErrorIs(t, s.Update(ctx, &Stock{Tenant: "A", Qty: 9}), gorm.ErrPrimaryKeyRequired)
	require.ErrorIs(t, s.Update(ctx, &Stock{Number: 1, Qty: 9}), gorm.ErrPrimaryKeyRequired)
	require.NoError(t, s.Update(ctx, &Stock{Tenant: "A", Number: 2}))
	require.ErrorIs(t, s.Update(ctx, &Stock{Tenant: "B", Number: 2}), gorm.ErrRecordNotFound)

	total, rows, err := s.List(ctx, nil)
	require.NoError(t, err)
	require.EqualValues(t, 3, total)
	require.Equal(t, []*Stock{{"B", 1, 20}, {"A", 2, 0}, {"A", 1, 10}}, rows)

	require.NoError(t, g.Transaction(func(tx *gorm.DB) error {
		scoped := tx.Where("tenant_code = ?", "A").Or("qty = ?", 20)
		return p.TX(ctx, func(txCtx context.Context) error {
			require.NoError(t, s.Update(txCtx, &Stock{"B", 1, 25}))
			require.ErrorIs(t, s.Update(txCtx, &Stock{"C", 1, 30}), gorm.ErrRecordNotFound)
			return nil
		}, galadb.WithTransaction(scoped))
	}))
	_, rows, err = s.List(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, []*Stock{{"B", 1, 25}, {"A", 2, 0}, {"A", 1, 10}}, rows)
}

func TestStoreUpdateRejectsMissingKeyWithGlobalUpdatesEnabled(t *testing.T) {
	g, p := setupTestDB(t)
	g.AllowGlobalUpdate = true
	ctx := t.Context()
	s := genericStore.NewStore[UserModel](p)
	require.NoError(t, s.Create(ctx, &UserModel{Name: "kept"}))
	require.ErrorIs(t, s.Update(ctx, &UserModel{Name: "changed"}), gorm.ErrPrimaryKeyRequired)
	row, err := s.Get(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, "kept", row.Name)
	require.ErrorIs(t, s.Update(ctx, nil), gorm.ErrInvalidValue)
}

func TestStoreListOrdersByCustomPrimaryKey(t *testing.T) {
	type Currency struct {
		Code string `gorm:"primaryKey"`
	}
	g, p := setupTestDB(t)
	require.NoError(t, g.AutoMigrate(&Currency{}))
	require.NoError(t, g.Create(&[]Currency{{"CNY"}, {"USD"}}).Error)
	total, rows, err := genericStore.NewStore[Currency](p).List(t.Context(), nil)
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.Equal(t, []*Currency{{"USD"}, {"CNY"}}, rows)
}

func TestStore_Delete(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)

	ctx := context.Background()
	obj := &UserModel{Name: "To Be Deleted"}
	db.Create(obj)

	err := store.Delete(ctx, where.F("id", obj.ID))
	assert.NoError(t, err)

	var count int64
	db.Model(&UserModel{}).Where("id = ?", obj.ID).Count(&count)
	assert.Equal(t, int64(0), count)
}

func TestStoreDeleteHonorsLimitAndOffset(t *testing.T) {
	g, p := setupTestDB(t)
	ctx := t.Context()
	s := genericStore.NewStore[UserModel](p)
	require.NoError(t, g.Create(&[]UserModel{{Name: "a"}, {Name: "b"}, {Name: "c"}}).Error)
	opts := where.NewWhere().Q("id > ?", 0).S(clause.OrderByColumn{Column: clause.Column{Name: "id"}}).O(1).L(1)
	scoped := g.Scopes(func(q *gorm.DB) *gorm.DB { return q.Limit(3) })
	require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
		return s.Delete(txCtx, opts)
	}, galadb.WithTransaction(scoped)))
	var names []string
	require.NoError(t, g.Model(&UserModel{}).Order("id").Pluck("name", &names).Error)
	require.Equal(t, []string{"a", "c"}, names)
}

func TestStore_Get(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)

	ctx := context.Background()
	obj := &UserModel{Name: "To Be Retrieved"}
	db.Create(obj)

	result, err := store.Get(ctx, where.F("id", obj.ID))
	assert.NoError(t, err)
	assert.Equal(t, obj.Name, result.Name)

	_, err = store.Get(ctx, where.F("id", obj.ID+1))
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
}

func TestStore_Sole(t *testing.T) {
	raw, provider := setupTestDB(t)
	users := genericStore.NewStore[UserModel](provider)
	_, err := users.Sole(t.Context(), nil)
	require.ErrorIs(t, err, errors.ErrUnsupported)
	require.NoError(t, raw.Use(genericStore.ListSimplePlugin{}))
	seed := []UserModel{{Name: "shared"}, {Name: "unique"}, {Name: "shared"}}
	require.NoError(t, raw.Create(&seed).Error)
	recorder := &listSQLRecorder{Interface: raw.Logger}
	raw.Logger = recorder

	tests := []struct {
		name string
		opts *where.Options
		want *UserModel
		err  error
	}{
		{name: "missing", opts: where.F("name", "missing"), err: gorm.ErrRecordNotFound},
		{name: "one match", opts: where.F("name", "unique"), want: &seed[1]},
		{name: "two matches", opts: where.F("name", "shared"), err: genericStore.ErrMultipleRows},
		{name: "limit hides second match", opts: where.F("name", "shared").L(1), err: genericStore.ErrMultipleRows},
		{name: "offset hides first match", opts: where.F("name", "shared").O(1), err: genericStore.ErrMultipleRows},
		{name: "whole table", err: genericStore.ErrMultipleRows},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder.statements = nil
			got, err := users.Sole(t.Context(), tt.opts)
			require.ErrorIs(t, err, tt.err)
			require.Equal(t, tt.want, got)
			require.Len(t, recorder.statements, 1)
			assert.Truef(t, strings.HasSuffix(recorder.statements[0], " LIMIT 2"), "SQL = %s", recorder.statements[0])
		})
	}

	t.Run("invalid filter", func(t *testing.T) {
		recorder.statements = nil
		got, err := users.Sole(t.Context(), where.F("name"))
		require.ErrorIs(t, err, where.ErrInvalidFilter)
		assert.Nil(t, got)
		assert.Empty(t, recorder.statements)
	})

	t.Run("raw session bypasses filters", func(t *testing.T) {
		session := raw.Raw("SELECT * FROM user_models WHERE name = ?", "unique")
		require.NoError(t, provider.TX(t.Context(), func(txCtx context.Context) error {
			got, err := users.Sole(txCtx, where.F("name", "shared"))
			require.ErrorIs(t, err, errors.ErrUnsupported)
			require.Nil(t, got)
			return nil
		}, galadb.WithTransaction(session)))
	})

	t.Run("Get still returns the first match", func(t *testing.T) {
		got, err := users.Get(t.Context(), where.F("name", "shared"))
		require.NoError(t, err)
		require.Equal(t, &seed[0], got)
	})
}

type soleHookUser UserModel

func (soleHookUser) TableName() string { return "user_models" }

type soleHookCountKey struct{}

func (*soleHookUser) AfterFind(tx *gorm.DB) error {
	calls := tx.Statement.Context.Value(soleHookCountKey{}).(*int)
	(*calls)++
	return nil
}

func TestStore_SoleQueryCallback(t *testing.T) {
	annotate := func(q *gorm.DB) {
		callbacks.BuildQuerySQL(q)
		sqlText, args := q.Statement.SQL.String(), q.Statement.Vars
		q.Statement.Vars = nil
		q.Raw(sqlText+" /* trace */", args...)
	}
	for _, tt := range []struct {
		name        string
		apply       func(*gorm.DB)
		err         error
		wantQueries int
		wantHooks   int
		replace     bool
	}{
		{"list window", func(q *gorm.DB) { q.Limit(1).Offset(1) }, genericStore.ErrMultipleRows, 1, 2, false},
		{"live filter", func(q *gorm.DB) {
			if !q.DryRun {
				q.Where("name = ?", "other")
			}
		}, gorm.ErrRecordNotFound, 1, 0, false},
		{"raw SELECT", func(q *gorm.DB) { q.Raw("SELECT * FROM user_models") }, errors.ErrUnsupported, 0, 0, false},
		{"replaced query handler", func(q *gorm.DB) {
			q.Raw("SELECT * FROM user_models")
			callbacks.Query(q)
		}, errors.ErrUnsupported, 0, 0, true},
		{"replaced handler keeps built SELECT", func(q *gorm.DB) {
			callbacks.BuildQuerySQL(q)
			callbacks.Query(q)
		}, genericStore.ErrMultipleRows, 1, 2, true},
		{"raw comment after SELECT build", func(q *gorm.DB) {
			annotate(q)
			callbacks.Query(q)
		}, errors.ErrUnsupported, 0, 0, true},
		{"raw comment without executing", annotate, errors.ErrUnsupported, 0, 0, true},
		{"raw rebinds the same SELECT", func(q *gorm.DB) {
			callbacks.BuildQuerySQL(q)
			sqlText := q.Statement.SQL.String()
			q.Statement.Vars = nil
			q.Raw(sqlText, "other")
			callbacks.Query(q)
		}, errors.ErrUnsupported, 0, 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw, provider := setupTestDB(t)
			require.NoError(t, raw.Use(genericStore.ListSimplePlugin{}))
			require.NoError(t, raw.Create(&[]UserModel{{Name: "shared"}, {Name: "shared"}, {Name: "other"}}).Error)
			pool := &recordingPool{ConnPool: raw.Statement.ConnPool}
			raw.Statement.ConnPool = pool
			t.Cleanup(func() { raw.Statement.ConnPool = pool.ConnPool })
			queryCallbacks := raw.Callback().Query()
			if tt.replace {
				require.NoError(t, queryCallbacks.Replace("gorm:query", tt.apply))
			} else {
				require.NoError(t, queryCallbacks.Before("gorm:query").Register("test:sole", tt.apply))
			}
			var afterFind int
			ctx := context.WithValue(t.Context(), soleHookCountKey{}, &afterFind)
			users := genericStore.NewStore[soleHookUser](provider)
			got, err := users.Sole(ctx, where.F("name", "shared"))
			assert.ErrorIs(t, err, tt.err)
			assert.Nil(t, got)
			assert.Len(t, pool.queries, tt.wantQueries)
			assert.Equal(t, tt.wantHooks, afterFind)
		})
	}
}

func TestStore_SoleWithConcurrentRows(t *testing.T) {
	g, provider := setupTestDB(t)
	require.NoError(t, g.Use(genericStore.ListSimplePlugin{}))
	pool, err := g.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(2)
	seed := []UserModel{{Name: "parent"}, {Name: "child"}}
	require.NoError(t, g.Create(&seed).Error)

	enteredRows := make(chan struct{})
	require.NoError(t, g.Callback().Row().Before("gorm:row").Register("test:rows_started", func(*gorm.DB) {
		enteredRows <- struct{}{}
	}))
	var readers sync.WaitGroup
	var childName string
	require.NoError(t, g.Callback().Query().Before("gorm:query").Register("test:independent_rows", func(q *gorm.DB) {
		child := q.Session(&gorm.Session{NewDB: true}).Model(&UserModel{}).Select("name").Where("id = ?", seed[1].ID)
		readers.Go(func() {
			defer close(enteredRows)
			rows, err := child.Rows()
			if !assert.NoError(t, err) {
				return
			}
			defer rows.Close()
			if assert.True(t, rows.Next()) {
				assert.NoError(t, rows.Scan(&childName))
			}
			assert.NoError(t, rows.Err())
		})
		// Resume Sole only after the child has entered its own Rows callback.
		_, entered := <-enteredRows
		assert.True(t, entered)
	}))

	got, err := genericStore.NewStore[UserModel](provider).Sole(t.Context(), where.F("id", seed[0].ID))
	readers.Wait()
	require.NoError(t, err)
	require.Equal(t, &seed[0], got)
	require.Equal(t, seed[1].Name, childName)
}

func TestStore_SoleInTransaction(t *testing.T) {
	raw, provider := setupTestDB(t)
	require.NoError(t, raw.Use(genericStore.ListSimplePlugin{}))
	pool, err := raw.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(2) // A read outside the transaction must not wait for its connection.
	users := genericStore.NewStore[UserModel](provider)
	ctx := t.Context()
	original := UserModel{Name: "shared"}
	require.NoError(t, users.Create(ctx, &original))
	opts := where.F("name", original.Name)
	rollback := errors.New("roll back duplicate")

	err = provider.TX(ctx, func(txCtx context.Context) error {
		if err := users.Create(txCtx, &UserModel{Name: original.Name}); err != nil {
			return err
		}
		got, err := users.Sole(txCtx, opts)
		require.ErrorIs(t, err, genericStore.ErrMultipleRows)
		require.Nil(t, got)
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	got, err := users.Sole(ctx, opts)
	require.NoError(t, err)
	require.Equal(t, &original, got)
}

func TestStore_List(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)

	ctx := context.Background()
	db.Create(&UserModel{Name: "Item 1"})
	db.Create(&UserModel{Name: "Item 2"})

	count, results, err := store.List(ctx, where.L(10))
	assert.NoError(t, err)
	assert.Equal(t, int64(2), count)
	assert.Len(t, results, 2)
}

func TestStore_Count(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)

	ctx := context.Background()
	db.Create(&UserModel{Name: "Item 1"})
	db.Create(&UserModel{Name: "Item 2"})

	count, err := store.Count(ctx, where.L(10))
	assert.NoError(t, err)
	assert.Equal(t, int64(2), count)
}

func TestStore_Exists(t *testing.T) {
	raw, provider := setupTestDB(t)
	users := genericStore.NewStore[UserModel](provider)
	require.NoError(t, users.Create(t.Context(), &UserModel{Name: "Ada"}))

	for _, tt := range []struct {
		name string
		opts *where.Options
		want bool
	}{
		{"match", where.F("name", "Ada"), true},
		{"no match", where.F("name", "Grace"), false},
		{"offset skips match", where.F("name", "Ada").O(1), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			exists, err := users.Exists(t.Context(), tt.opts)
			require.NoError(t, err)
			assert.Equal(t, tt.want, exists)
		})
	}

	t.Run("query error after match", func(t *testing.T) {
		queryErr := errors.New("query callback failed")
		require.NoError(t, raw.Callback().Query().After("gorm:query").Register("test:exists_error", func(tx *gorm.DB) {
			if tx.RowsAffected == 1 {
				tx.AddError(queryErr)
			}
		}))
		exists, err := users.Exists(t.Context(), where.F("name", "Ada"))
		require.ErrorIs(t, err, queryErr)
		assert.False(t, exists)
	})
}

func TestStore_ExistsRawOptions(t *testing.T) {
	db, provider := setupTestDB(t)
	users := genericStore.NewStore[UserModel](provider)
	require.NoError(t, users.Create(t.Context(), &UserModel{Name: "Ada"}))
	var reads recordingPool
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:record_exists_queries", func(q *gorm.DB) {
		reads.ConnPool = q.Statement.ConnPool
		q.Statement.ConnPool = &reads
	}))
	const selection = "SELECT id, name FROM user_models WHERE name = ?"
	selectAda := func(q *gorm.DB) *gorm.DB {
		return q.Raw(selection, "Ada")
	}
	for _, tt := range []struct {
		name    string
		session *gorm.DB
	}{
		{"session", selectAda(db)},
		{"nested scope", db.Scopes(func(q *gorm.DB) *gorm.DB { return q.Scopes(selectAda) })},
		{"nested scope ending in Debug", db.Scopes(func(q *gorm.DB) *gorm.DB {
			return q.Scopes(func(q *gorm.DB) *gorm.DB { return selectAda(q).Debug() })
		})},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, provider.TX(t.Context(), func(txCtx context.Context) error {
				for _, opts := range []*where.Options{where.F("name", "Grace"), where.O(1)} {
					reads.queries = nil
					exists, err := users.Exists(txCtx, opts)
					assert.ErrorIs(t, err, errors.ErrUnsupported)
					assert.False(t, exists)
					assert.Empty(t, reads.queries)
				}

				for _, opts := range []*where.Options{nil, where.NewWhere()} {
					reads.queries = nil
					exists, err := users.Exists(txCtx, opts)
					require.NoError(t, err)
					assert.True(t, exists)
					require.Len(t, reads.queries, 1)
					assert.Contains(t, reads.queries[0], selection)
				}
				return nil
			}, galadb.WithTransaction(tt.session)))
		})
	}
}

func TestStore_ExistsPropagatesCallbackPanic(t *testing.T) {
	db, provider := setupTestDB(t)
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:panic", func(*gorm.DB) {
		panic(errors.ErrUnsupported)
	}))
	users := genericStore.NewStore[UserModel](provider)
	require.PanicsWithValue(t, errors.ErrUnsupported, func() {
		users.Exists(t.Context(), nil)
	})
}

func TestStore_ExistsScopedPagination(t *testing.T) {
	db, provider := setupTestDB(t)
	users := genericStore.NewStore[UserModel](provider)
	seed := []UserModel{{Name: "Ada"}, {Name: "Ada"}, {Name: "Grace"}}
	require.NoError(t, db.Create(&seed).Error)
	for _, tt := range []struct {
		name       string
		scopeLimit int
		opts       *where.Options
		want       bool
	}{
		{"override skips both matches", 1, where.F("name", "Ada").O(2), false},
		{"inherit leaves one match", 1, where.F("name", "Ada"), true},
		{"inherit skips only match", 1, where.F("name", "Grace"), false},
		{"reset starts at first match", 1, where.F("name", "Grace").O(0), true},
		{"offset preserves inherited zero limit", 0, where.F("name", "Ada").O(0), false},
		{"explicit limit replaces zero limit", 0, where.F("name", "Ada").L(1), true},
	} {
		window := func(q *gorm.DB) *gorm.DB { return q.Offset(1).Limit(tt.scopeLimit) }
		for _, scope := range []struct {
			name  string
			apply func(*gorm.DB) *gorm.DB
		}{
			{"nested scope", window},
			{"nested scope ending in WithContext", func(q *gorm.DB) *gorm.DB {
				return window(q).WithContext(q.Statement.Context)
			}},
		} {
			t.Run(tt.name+"/"+scope.name, func(t *testing.T) {
				session := db.Scopes(func(q *gorm.DB) *gorm.DB { return q.Scopes(scope.apply) })
				require.NoError(t, provider.TX(t.Context(), func(txCtx context.Context) error {
					exists, err := users.Exists(txCtx, tt.opts)
					require.NoError(t, err)
					assert.Equal(t, tt.want, exists)
					return nil
				}, galadb.WithTransaction(session)))
			})
		}
	}
}

func TestStore_ExistsInTransaction(t *testing.T) {
	raw, provider := setupTestDB(t)
	pool, err := raw.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(2) // An accidental read outside the transaction must not block.
	users := genericStore.NewStore[UserModel](provider)
	ctx := t.Context()
	user := UserModel{Name: "tx-only"}
	opts := where.F("name", user.Name)
	rollback := errors.New("roll back user")

	err = provider.TX(ctx, func(txCtx context.Context) error {
		if err := users.Create(txCtx, &user); err != nil {
			return err
		}
		exists, err := users.Exists(txCtx, opts)
		if err != nil {
			return err
		}
		assert.True(t, exists)
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	exists, err := users.Exists(ctx, opts)
	require.NoError(t, err)
	assert.False(t, exists)
}

func TestStore_Pluck(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)

	ctx := context.Background()
	db.Create(&UserModel{Name: "Item 1"})
	db.Create(&UserModel{Name: "Item 2"})
	values, err := store.Pluck(ctx, "name", where.L(10))
	assert.NoError(t, err)
	assert.Len(t, values, 2)
	assert.Contains(t, values, "Item 1")
	assert.Contains(t, values, "Item 2")
}

func TestStore_PluckRejectsNonIdentifierColumn(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)
	db.Create(&UserModel{Name: "Item 1"})

	for _, col := range []string{
		"name FROM user_models UNION SELECT name",
		"name; DROP TABLE user_models",
		"name,id",
		"",
		"1=1",
		"name--",
	} {
		_, err := store.Pluck(context.Background(), col, nil)
		assert.ErrorIs(t, err, genericStore.ErrInvalidColumn, "column %q must be rejected", col)
	}

	// 合法写法不受影响
	values, err := store.Pluck(context.Background(), "user_models.name", nil)
	assert.NoError(t, err)
	assert.Len(t, values, 1)
}

func TestStore_PluckAs(t *testing.T) {
	type RunID string
	type run struct {
		ID     string
		Status string
	}

	// A separate connection can read committed rows while the transaction is open.
	provider, err := galadb.NewDB(sqlite.Open(filepath.Join(t.TempDir(), "runs.db")))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, provider.Close()) })
	db := provider.DB(t.Context())
	require.NoError(t, db.AutoMigrate(&run{}))
	runs := genericStore.NewStore[run](provider)

	t.Run("filter and order", func(t *testing.T) {
		seed := []run{
			{ID: "run-a", Status: "completed"},
			{ID: "run-b", Status: "running"},
			{ID: "run-c", Status: "completed"},
		}
		require.NoError(t, db.Create(&seed).Error)
		opts := where.F("status", "completed").S(clause.OrderByColumn{
			Column: clause.Column{Name: "id"}, Desc: true,
		})

		ids, err := runs.PluckAs[RunID](t.Context(), "id", opts)
		require.NoError(t, err)
		assert.Equal(t, []RunID{"run-c", "run-a"}, ids)
	})

	t.Run("invalid column", func(t *testing.T) {
		ids, err := runs.PluckAs[RunID](t.Context(), "id, status", nil)
		require.ErrorIs(t, err, genericStore.ErrInvalidColumn)
		assert.Nil(t, ids)
	})

	t.Run("transaction", func(t *testing.T) {
		ctx := t.Context()
		row := run{ID: "run-tx", Status: "running"}
		opts := where.F("id", row.ID)
		rollback := errors.New("force rollback")

		err := provider.TX(ctx, func(txCtx context.Context) error {
			if err := runs.Create(txCtx, &row); err != nil {
				return err
			}
			ids, err := runs.PluckAs[RunID](txCtx, "id", opts)
			if err != nil {
				return err
			}
			assert.Equal(t, []RunID{"run-tx"}, ids)
			return rollback
		})
		require.ErrorIs(t, err, rollback)

		ids, err := runs.PluckAs[RunID](ctx, "id", opts)
		require.NoError(t, err)
		assert.Empty(t, ids)
	})
}

func TestStore_Value(t *testing.T) {
	type RunID string
	type run struct {
		ID       string
		Status   string
		Attempts int
	}

	raw, provider := setupTestDB(t)
	require.NoError(t, raw.AutoMigrate(&run{}))
	seed := []run{
		{ID: "run-a", Status: "completed", Attempts: 2},
		{ID: "run-c", Status: "completed", Attempts: 0},
		{ID: "run-z", Status: "running", Attempts: 5},
	}
	require.NoError(t, raw.Create(&seed).Error)
	pool := &recordingPool{ConnPool: raw.Statement.ConnPool}
	raw.Statement.ConnPool = pool
	runs := genericStore.NewStore[run](provider)

	t.Run("one ordered scalar query", func(t *testing.T) {
		opts := where.F("status", "completed").S(clause.OrderByColumn{
			Column: clause.Column{Name: "id"}, Desc: true,
		})
		id, err := runs.Value[RunID](t.Context(), "id", opts)
		require.NoError(t, err)
		require.Equal(t, RunID("run-c"), id)
		require.Len(t, pool.queries, 1)
		statement := strings.ReplaceAll(pool.queries[0], "`", "")
		assert.Regexp(t, `(?i)^SELECT (runs\.)?id FROM runs\b`, statement)
		assert.Regexp(t, `(?i)\bORDER BY (runs\.)?id DESC\b`, statement)
		assert.Truef(t, strings.HasSuffix(statement, " LIMIT 1"), "SQL = %s", statement)
	})

	t.Run("stored zero", func(t *testing.T) {
		attempts, err := runs.Value[int](t.Context(), "attempts", where.F("id", "run-c"))
		require.NoError(t, err)
		assert.Zero(t, attempts)
	})

	t.Run("missing row", func(t *testing.T) {
		attempts, err := runs.Value[int](t.Context(), "attempts", where.F("id", "missing"))
		require.ErrorIs(t, err, gorm.ErrRecordNotFound)
		assert.Zero(t, attempts)
	})

	t.Run("invalid column", func(t *testing.T) {
		pool.queries = nil
		id, err := runs.Value[RunID](t.Context(), "id, status", nil)
		require.ErrorIs(t, err, genericStore.ErrInvalidColumn)
		assert.Zero(t, id)
		assert.Empty(t, pool.queries)
	})
}

// ----------------------------------------------------------------------------

// userIDKey is used to store user ID in context for tenant filtering
type userIDKey struct{}

func TestUserRepository(t *testing.T) {
	_, dataStore := setupTestDB(t)
	userRepo := NewUserRepository(dataStore)

	// 这个 RegisterTenant 应该再 NewServer 开头就初始化好
	where.RegisterTenant("ID", func(ctx context.Context) string {
		if val := ctx.Value(userIDKey{}); val != nil {
			return val.(string)
		}
		return ""
	})

	ctx := context.Background()

	// Test Create
	createReq := &UserRequest{Name: "testuser"}
	userResp, err := userRepo.Create(ctx, createReq)
	assert.NoError(t, err)
	assert.Equal(t, "testuser", userResp.Name)

	// Test Get
	c := context.WithValue(ctx, userIDKey{}, "1")
	userResp, err = userRepo.Get(c, &UserRequest{Name: "testuser"})
	assert.NoError(t, err)
	assert.Equal(t, "testuser", userResp.Name)

	// Test Login
	loginReq := &LoginRequest{Name: "testuser"}
	loginResp, err := userRepo.Login(ctx, loginReq)
	assert.NoError(t, err)
	assert.Equal(t, "ssss", loginResp.Token)
}

func TestStore_ListDefaultOrder(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)

	ctx := context.Background()
	for _, name := range []string{"first", "second", "third"} {
		assert.NoError(t, db.Create(&UserModel{Name: name}).Error)
	}

	count, rows, err := store.List(ctx, where.L(2))
	assert.NoError(t, err)
	assert.Equal(t, int64(3), count, "count must ignore the limit")
	assert.Len(t, rows, 2)
	assert.Equal(t, "third", rows[0].Name)
	assert.Equal(t, "second", rows[1].Name)
}

func TestStore_ListWithSort(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)

	ctx := context.Background()
	for _, name := range []string{"b", "c", "a"} {
		assert.NoError(t, db.Create(&UserModel{Name: name}).Error)
	}

	columns, err := where.Sortable{"name": "name"}.Parse("name")
	assert.NoError(t, err)

	count, rows, err := store.List(ctx, where.P(1, 2).S(columns...))
	assert.NoError(t, err)
	assert.Equal(t, int64(3), count)
	assert.Len(t, rows, 2)
	assert.Equal(t, "a", rows[0].Name)
	assert.Equal(t, "b", rows[1].Name)
}

func TestStore_ListEmpty(t *testing.T) {
	_, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)

	count, rows, err := store.List(context.Background(), where.L(10))
	assert.NoError(t, err)
	assert.Equal(t, int64(0), count)
	assert.NotNil(t, rows, "empty result must be an empty slice, not nil")
	assert.Empty(t, rows)
}

func TestStore_ListPageBeyondEnd(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)

	ctx := context.Background()
	assert.NoError(t, db.Create(&UserModel{Name: "only"}).Error)

	count, rows, err := store.List(ctx, where.P(5, 10))
	assert.NoError(t, err)
	assert.Equal(t, int64(1), count)
	assert.NotNil(t, rows, "empty page must be an empty slice, not nil")
	assert.Empty(t, rows)
}

func TestStore_ListPaginationResult(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)
	rows := make([]UserModel, 106)
	for i := range rows {
		rows[i] = UserModel{ID: int64(i + 1), Name: "included"}
	}
	rows[len(rows)-1].Name = "excluded"
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}

	fromPage, err := page.FromPage(2, 10)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name       string
		pagination page.Pagination
		wantOffset int
		wantLimit  int
		wantRows   int
	}{
		{name: "default", wantLimit: 20, wantRows: 20},
		{name: "page input", pagination: fromPage, wantOffset: 10, wantLimit: 10, wantRows: 10},
		{
			name: "arbitrary offset", pagination: page.Pagination{Offset: 15, Limit: 10},
			wantOffset: 15, wantLimit: 10, wantRows: 10,
		},
		{
			name: "capped limit", pagination: page.Pagination{Limit: 1000},
			wantLimit: 100, wantRows: 100,
		},
		{
			name: "partial last page", pagination: page.Pagination{Offset: 100, Limit: 20},
			wantOffset: 100, wantLimit: 20, wantRows: 5,
		},
		{
			name: "beyond last page", pagination: page.Pagination{Offset: 200, Limit: 20},
			wantOffset: 200, wantLimit: 20,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := tt.pagination.Normalize()
			opts := where.O(p.Offset).L(p.Limit).F("name", "included").S(clause.OrderByColumn{
				Column: clause.Column{Name: "id"},
			})
			total, items, err := store.List(context.Background(), opts)
			if err != nil {
				t.Fatal(err)
			}
			result := page.NewPage(items, total, p)
			if result.Total != 105 || result.Offset != tt.wantOffset || result.Limit != tt.wantLimit {
				t.Fatalf("unexpected result metadata: %+v", result)
			}
			if result.Items == nil || len(result.Items) != tt.wantRows {
				t.Fatalf("Items = %v, want %d rows in a non-nil slice", result.Items, tt.wantRows)
			}
			for i, item := range result.Items {
				if wantID := int64(tt.wantOffset + i + 1); item.ID != wantID {
					t.Fatalf("Items[%d].ID = %d, want %d", i, item.ID, wantID)
				}
			}
		})
	}
}

type listSQLRecorder struct {
	logger.Interface
	statements []string
}

func (r *listSQLRecorder) Trace(_ context.Context, _ time.Time, sql func() (string, int64), _ error) {
	statement, _ := sql()
	r.statements = append(r.statements, statement)
}

func TestStoreListSimple(t *testing.T) {
	raw, provider := setupTestDB(t)
	users := genericStore.NewStore[UserModel](provider)
	rows := make([]UserModel, 102)
	for i := range rows {
		rows[i] = UserModel{ID: int64(i + 1), Name: "included"}
	}
	rows[101].Name = "excluded"
	require.NoError(t, raw.Create(&rows).Error)
	recorder := &listSQLRecorder{Interface: raw.Logger}
	raw.Logger = recorder

	plugin := genericStore.ListSimplePlugin{}
	require.NotContains(t, raw.Plugins, plugin.Name())
	_, err := users.ListSimple(t.Context(), nil)
	require.ErrorIs(t, err, genericStore.ErrListSimplePluginRequired)
	require.Empty(t, recorder.statements)
	require.NoError(t, raw.Use(plugin))

	tests := []struct {
		name      string
		offset    int
		limit     int
		wantLimit int
		wantRows  int
		hasMore   bool
	}{
		{"exact page", 99, 2, 2, 2, false},
		{"one extra row", 98, 2, 2, 2, true},
		{"exactly 100", 1, 100, 100, 100, false},
		{"101st row", 0, 100, 100, 100, true},
		{"oversized limit", 0, math.MaxInt, 100, 100, true},
		{"last partial page", 100, 100, 100, 1, false},
		{"beyond last page", 101, 2, 2, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder.statements = nil
			opts := where.F("name", "included").O(tt.offset).L(tt.limit).
				S(clause.OrderByColumn{Column: clause.Column{Name: "id"}})
			got, err := users.ListSimple(t.Context(), opts)
			require.NoError(t, err)
			require.Equal(t, tt.offset, got.Offset)
			require.Equal(t, tt.wantLimit, got.Limit)
			require.Equal(t, tt.hasMore, got.HasMore)
			require.NotNil(t, got.Items)
			require.Len(t, got.Items, tt.wantRows)
			for i, user := range got.Items {
				require.EqualValues(t, tt.offset+i+1, user.ID)
			}
			require.Equal(t, tt.limit, opts.Limit)
			require.Len(t, recorder.statements, 1)
			sql := strings.ToUpper(recorder.statements[0])
			require.True(t, strings.HasPrefix(sql, "SELECT "), sql)
			require.NotContains(t, sql, "COUNT(")
			require.Regexp(t, fmt.Sprintf(`\bLIMIT %d\b`, tt.wantLimit+1), sql)
		})
	}

	total, counted, err := users.List(t.Context(), where.L(101))
	require.NoError(t, err)
	require.EqualValues(t, 102, total)
	require.Len(t, counted, 101)
}

func TestStoreListSimpleRejectsRaw(t *testing.T) {
	g, p := setupTestDB(t)
	require.NoError(t, g.Use(genericStore.ListSimplePlugin{}))
	users := genericStore.NewStore[UserModel](p)
	require.NoError(t, g.Create(&[]UserModel{{Name: "first"}, {Name: "second"}}).Error)
	recorder := &listSQLRecorder{Interface: g.Logger}
	g.Logger = recorder
	raw := func(q *gorm.DB) *gorm.DB {
		return q.Raw("SELECT id, name FROM user_models WHERE name = ?", "second")
	}
	for _, tt := range []struct {
		name    string
		session *gorm.DB
	}{
		{"direct", raw(g)},
		{"nested scope", g.Scopes(func(q *gorm.DB) *gorm.DB { return q.Scopes(raw) })},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, p.TX(t.Context(), func(ctx context.Context) error {
				recorder.statements = nil
				result, err := users.ListSimple(ctx, where.F("name", "first"))
				require.ErrorIs(t, err, genericStore.ErrRawPagination)
				require.Equal(t, page.SimplePage[*UserModel]{}, result)
				require.Empty(t, recorder.statements)

				total, rows, err := users.List(ctx, nil)
				require.NoError(t, err)
				require.EqualValues(t, 1, total)
				require.Len(t, rows, 1)
				require.Equal(t, "second", rows[0].Name)
				return nil
			}, galadb.WithTransaction(tt.session)))
		})
	}
}

func TestStoreListSimpleCallbackLimit(t *testing.T) {
	g, p := setupTestDB(t)
	require.NoError(t, g.Use(genericStore.ListSimplePlugin{}))
	users := genericStore.NewStore[UserModel](p)
	rows := make([]UserModel, 7)
	for i := range rows {
		rows[i] = UserModel{ID: int64(i + 1), Name: "included"}
	}
	rows[6].Name = "excluded"
	require.NoError(t, g.Create(&rows).Error)
	recorder := &listSQLRecorder{Interface: g.Logger}
	g.Logger = recorder
	require.NoError(t, g.Callback().Query().Before("gorm:query").Register("test:page_window", func(q *gorm.DB) {
		w, _ := q.Statement.Clauses["LIMIT"].Expression.(clause.Limit)
		if w.Limit != nil && *w.Limit > 2 {
			q.Limit(2)
		}
		if w.Offset < 1 {
			q.Offset(1)
		}
	}))
	byID := clause.OrderByColumn{Column: clause.Column{Name: "id"}}
	for _, tt := range []struct {
		name       string
		offset     int
		limit      int
		wantOffset int
		wantIDs    []int64
		hasMore    bool
		reads      int
	}{
		{"probe at callback cap", 0, 2, 1, []int64{2, 3}, true, 2},
		{"callback reduces page size", 3, 10, 3, []int64{4, 5}, true, 2},
		{"full last page", 4, 2, 4, []int64{5, 6}, false, 2},
		{"partial last page", 5, 2, 5, []int64{6}, false, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder.statements = nil
			opts := where.F("name", "included").O(tt.offset).L(tt.limit).S(byID)
			got, err := users.ListSimple(t.Context(), opts)
			require.NoError(t, err)
			require.Equal(t, tt.wantOffset, got.Offset)
			require.Equal(t, 2, got.Limit)
			require.Equal(t, tt.hasMore, got.HasMore)
			require.Len(t, got.Items, len(tt.wantIDs))
			for i, want := range tt.wantIDs {
				require.Equal(t, want, got.Items[i].ID)
			}
			require.Len(t, recorder.statements, tt.reads)
			require.Contains(t, recorder.statements[0], fmt.Sprintf("LIMIT 2 OFFSET %d", tt.wantOffset))
			if tt.reads == 2 {
				require.Contains(t, recorder.statements[1], fmt.Sprintf("LIMIT 1 OFFSET %d", tt.wantOffset+2))
			}
			total, counted, err := users.List(t.Context(), opts)
			require.NoError(t, err)
			require.EqualValues(t, 6, total)
			require.Equal(t, got.Items, counted)
		})
	}

	t.Run("callback pins offset", func(t *testing.T) {
		require.NoError(t, g.Callback().Query().Before("gorm:query").Register("test:fixed_offset", func(q *gorm.DB) {
			q.Offset(1)
		}))
		got, err := users.ListSimple(t.Context(), where.L(2).S(byID))
		require.ErrorContains(t, err, "prevents reading the next row")
		require.Equal(t, page.SimplePage[*UserModel]{}, got)
	})
}

type simplePageHookRow struct{ ID int }

var errProbeAfterFind = errors.New("probe AfterFind failed")

func (row *simplePageHookRow) AfterFind(*gorm.DB) error {
	if row.ID == 3 {
		return errProbeAfterFind
	}
	return nil
}

func TestStoreListSimpleRunsAfterFindOnProbe(t *testing.T) {
	g, p := setupTestDB(t)
	require.NoError(t, g.Use(genericStore.ListSimplePlugin{}))
	require.NoError(t, g.AutoMigrate(&simplePageHookRow{}))
	require.NoError(t, g.Create(&[]simplePageHookRow{{1}, {2}, {3}}).Error)
	s := genericStore.NewStore[simplePageHookRow](p)
	opts := where.L(2).S(clause.OrderByColumn{Column: clause.Column{Name: "id"}})
	total, rows, err := s.List(t.Context(), opts)
	require.NoError(t, err)
	require.EqualValues(t, 3, total)
	require.Equal(t, []*simplePageHookRow{{1}, {2}}, rows)
	got, err := s.ListSimple(t.Context(), opts)
	require.ErrorIs(t, err, errProbeAfterFind)
	require.Equal(t, page.SimplePage[*simplePageHookRow]{}, got)

	// With a hard limit, the same hook runs in the separate one-row query.
	require.NoError(t, g.Callback().Query().Before("gorm:query").Register("test:cap_two", func(q *gorm.DB) {
		q.Limit(2)
	}))
	got, err = s.ListSimple(t.Context(), opts)
	require.ErrorIs(t, err, errProbeAfterFind)
	require.Equal(t, page.SimplePage[*simplePageHookRow]{}, got)
}

type recordingPool struct {
	gorm.ConnPool
	queries []string
	execs   []string
}

func (p *recordingPool) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	p.execs = append(p.execs, query)
	return p.ConnPool.ExecContext(ctx, query, args...)
}

func (p *recordingPool) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	p.queries = append(p.queries, query)
	return p.ConnPool.QueryContext(ctx, query, args...)
}

func (p *recordingPool) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	p.queries = append(p.queries, query)
	return p.ConnPool.QueryRowContext(ctx, query, args...)
}

func TestStoreListSimpleRejectsCallbackRawBeforeQuery(t *testing.T) {
	for _, phase := range []string{"page", "probe"} {
		t.Run(phase, func(t *testing.T) {
			g, p := setupTestDB(t)
			require.NoError(t, g.Use(genericStore.ListSimplePlugin{}))
			require.NoError(t, g.AutoMigrate(&simplePageHookRow{}))
			require.NoError(t, g.Create(&[]simplePageHookRow{{1}, {2}, {3}}).Error)
			pool := &recordingPool{ConnPool: g.Statement.ConnPool}
			g.Statement.ConnPool = pool
			require.NoError(t, g.Callback().Query().Before("gorm:query").Register("test:raw_window", func(q *gorm.DB) {
				window := q.Statement.Clauses["LIMIT"].Expression.(clause.Limit)
				if phase == "page" || *window.Limit == 1 {
					q.Raw("SELECT * FROM simple_page_hook_rows ORDER BY id")
					return
				}
				q.Limit(2)
			}))
			s := genericStore.NewStore[simplePageHookRow](p)
			result, err := s.ListSimple(t.Context(), where.L(2).S(clause.OrderByColumn{Column: clause.Column{Name: "id"}}))
			require.ErrorIs(t, err, genericStore.ErrRawPagination)
			require.Equal(t, page.SimplePage[*simplePageHookRow]{}, result)
			if phase == "page" {
				require.Empty(t, pool.queries)
			} else {
				require.Len(t, pool.queries, 1)
				require.Contains(t, pool.queries[0], "LIMIT 2")
			}
		})
	}
}

func TestStoreListSimpleWithIndependentGORM(t *testing.T) {
	ctx := t.Context()
	g, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "external.db")))
	require.NoError(t, err)
	pool, err := g.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	require.NoError(t, g.AutoMigrate(&UserModel{}))
	require.NoError(t, g.Create(&UserModel{Name: "external"}).Error)
	reads := &recordingPool{ConnPool: g.Statement.ConnPool}
	g.Statement.ConnPool = reads
	p := mocks.NewMockProvider(gomock.NewController(t))
	p.EXPECT().DB(ctx).Return(g.WithContext(ctx)).AnyTimes()
	s := genericStore.NewStore[UserModel](p)
	total, _, err := s.List(ctx, nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	reads.queries = nil
	_, err = s.ListSimple(ctx, nil)
	require.ErrorIs(t, err, genericStore.ErrListSimplePluginRequired)
	require.Empty(t, reads.queries)
	_, err = s.Sole(ctx, nil)
	require.ErrorIs(t, err, errors.ErrUnsupported)
	require.Empty(t, reads.queries)

	query := g.Callback().Query()
	next := query.Get("gorm:query")
	useRaw := false
	require.NoError(t, query.Replace("gorm:query", func(q *gorm.DB) {
		if useRaw {
			q.Raw("SELECT * FROM user_models")
		}
		next(q)
	}))
	require.NoError(t, g.Use(genericStore.ListSimplePlugin{}))
	got, err := s.ListSimple(ctx, nil)
	require.NoError(t, err)
	require.Len(t, got.Items, 1)
	require.Equal(t, "external", got.Items[0].Name)
	one, err := s.Sole(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, "external", one.Name)

	useRaw = true
	reads.queries = nil
	_, err = s.ListSimple(ctx, nil)
	require.ErrorIs(t, err, genericStore.ErrRawPagination)
	require.Empty(t, reads.queries)
	one, err = s.Sole(ctx, nil)
	require.ErrorIs(t, err, errors.ErrUnsupported)
	require.Nil(t, one)
	require.Empty(t, reads.queries)
}

func TestStoreListSimpleKeepsResolvedReplica(t *testing.T) {
	for _, sizes := range [][2]int{{2, 3}, {3, 2}} {
		t.Run(fmt.Sprint(sizes), func(t *testing.T) {
			g, p := setupTestDB(t)
			config := dbresolver.Config{Policy: dbresolver.StrictRoundRobinPolicy()}
			rowCounts := map[gorm.ConnPool]int{}
			for _, size := range sizes {
				replica, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "replica.db")))
				require.NoError(t, err)
				pool, err := replica.DB()
				require.NoError(t, err)
				t.Cleanup(func() { _ = pool.Close() })
				require.NoError(t, replica.AutoMigrate(&UserModel{}))
				users := make([]UserModel, size)
				for i := range users {
					users[i].ID = int64(i + 1)
				}
				require.NoError(t, replica.Create(&users).Error)
				config.Replicas = append(config.Replicas, sqlite.Dialector{Conn: pool})
				rowCounts[pool] = size
			}
			require.NoError(t, g.Use(dbresolver.Register(config)))
			require.NoError(t, g.Use(genericStore.ListSimplePlugin{}))
			require.NoError(t, g.Callback().Query().Before("gorm:query").Register("test:cap", func(q *gorm.DB) { q.Limit(2) }))
			var pools []gorm.ConnPool
			require.NoError(t, g.Callback().Query().After("gorm:query").Register("test:pools", func(q *gorm.DB) {
				pools = append(pools, q.Statement.ConnPool)
			}))
			got, err := genericStore.NewStore[UserModel](p).ListSimple(t.Context(), where.L(2))
			require.NoError(t, err)
			require.Len(t, got.Items, 2)
			require.Len(t, pools, 2)
			require.Same(t, pools[0], pools[1])
			require.Contains(t, rowCounts, pools[0])
			require.Equal(t, rowCounts[pools[0]] > 2, got.HasMore)
		})
	}
}

func TestStoreListSimpleRequiresQueryHandler(t *testing.T) {
	t.Run("missing handler", func(t *testing.T) {
		g, _ := setupTestDB(t)
		require.NoError(t, g.Callback().Query().Remove("gorm:query"))
		require.ErrorContains(t, g.Use(genericStore.ListSimplePlugin{}), "missing GORM query handler")
	})
	for _, tt := range []struct {
		name         string
		beforePlugin bool
		probeOnly    bool
		wantReads    int
	}{
		{"handler skips SELECT before plugin", true, false, 0},
		{"handler skips primary SELECT after plugin", false, false, 0},
		{"handler skips probe SELECT after plugin", false, true, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g, p := setupTestDB(t)
			require.NoError(t, g.Create(&UserModel{Name: "row"}).Error)
			q := g.Callback().Query()
			if !tt.beforePlugin {
				require.NoError(t, g.Use(genericStore.ListSimplePlugin{}))
			}
			next := q.Get("gorm:query")
			require.NoError(t, q.Replace("gorm:query", func(tx *gorm.DB) {
				window := tx.Statement.Clauses["LIMIT"].Expression.(clause.Limit)
				if tt.probeOnly && window.Offset == 0 {
					next(tx)
				}
			}))
			if tt.beforePlugin {
				require.NoError(t, g.Use(genericStore.ListSimplePlugin{}))
			}
			require.NoError(t, q.Before("gorm:query").Register("test:cap_one", func(tx *gorm.DB) { tx.Limit(1) }))
			pool := &recordingPool{ConnPool: g.Statement.ConnPool}
			g.Statement.ConnPool = pool
			got, err := genericStore.NewStore[UserModel](p).ListSimple(t.Context(), where.L(1))
			if tt.beforePlugin {
				require.ErrorIs(t, err, genericStore.ErrRawPagination)
			} else {
				require.ErrorContains(t, err, "requires a GORM-built SELECT")
			}
			require.Equal(t, page.SimplePage[*UserModel]{}, got)
			require.Len(t, pool.queries, tt.wantReads)
		})
	}
}

func TestStoreListSimpleNeedsLimitClause(t *testing.T) {
	g, p := setupTestDB(t)
	require.NoError(t, g.Use(genericStore.ListSimplePlugin{}))
	q := g.Callback().Query()
	q.Clauses = slices.DeleteFunc(slices.Clone(q.Clauses), func(s string) bool { return s == "LIMIT" })
	require.NoError(t, q.Before("gorm:query").Register("test:cap_one", func(tx *gorm.DB) { tx.Limit(1) }))
	pool := &recordingPool{ConnPool: g.Statement.ConnPool}
	g.Statement.ConnPool = pool
	got, err := genericStore.NewStore[UserModel](p).ListSimple(t.Context(), where.L(1))
	require.ErrorContains(t, err, "requires a LIMIT clause")
	require.Equal(t, page.SimplePage[*UserModel]{}, got)
	require.Empty(t, pool.queries)
}

func TestStoreListSimpleProbeBuildErrors(t *testing.T) {
	g, p := setupTestDB(t)
	require.NoError(t, g.Use(genericStore.ListSimplePlugin{}))
	require.NoError(t, g.Create(&UserModel{Name: "row"}).Error)
	require.NoError(t, g.Callback().Query().Before("gorm:query").Register("test:cap_one", func(tx *gorm.DB) { tx.Limit(1) }))
	pool := &recordingPool{ConnPool: g.Statement.ConnPool}
	g.Statement.ConnPool = pool
	users := genericStore.NewStore[UserModel](p)
	printLimit := g.ClauseBuilders["LIMIT"]
	t.Run("error rendering next offset", func(t *testing.T) {
		want := errors.New("dialect rejected probe offset")
		g.ClauseBuilders["LIMIT"] = func(c clause.Clause, b clause.Builder) {
			if w := c.Expression.(clause.Limit); w.Offset > 0 {
				b.AddError(want)
				return
			}
			printLimit(c, b)
		}
		got, err := users.ListSimple(t.Context(), where.L(1))
		require.ErrorIs(t, err, want)
		require.Equal(t, page.SimplePage[*UserModel]{}, got)
		require.Len(t, pool.queries, 1)
	})
	t.Run("offset overflow", func(t *testing.T) {
		pool.queries = nil
		// This partition contains the row at logical offset MaxInt.
		g.ClauseBuilders["LIMIT"] = func(c clause.Clause, b clause.Builder) {
			w := c.Expression.(clause.Limit)
			require.Equal(t, math.MaxInt, w.Offset)
			w.Offset = 0
			c.Expression = w
			printLimit(c, b)
		}
		got, err := users.ListSimple(t.Context(), where.L(1).O(math.MaxInt))
		require.ErrorContains(t, err, "probe offset overflows int")
		require.Equal(t, page.SimplePage[*UserModel]{}, got)
		require.Len(t, pool.queries, 1)
	})
}

func TestStore_ListNilOptions(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)

	ctx := context.Background()
	assert.NoError(t, db.Create(&UserModel{Name: "first"}).Error)
	assert.NoError(t, db.Create(&UserModel{Name: "second"}).Error)

	count, rows, err := store.List(ctx, nil)
	assert.NoError(t, err)
	assert.Equal(t, int64(2), count)
	assert.Len(t, rows, 2)
	assert.Equal(t, "second", rows[0].Name, "default ordering is still id desc")
}

func TestStore_ListWithFilterAndSort(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)

	ctx := context.Background()
	for _, name := range []string{"bob", "alice", "carol"} {
		assert.NoError(t, db.Create(&UserModel{Name: name}).Error)
	}

	columns, err := where.Sortable{"name": "name"}.Parse("name")
	assert.NoError(t, err)

	// 过滤、分页、排序走同一个 Options，计数与查询各应用一次。
	count, rows, err := store.List(ctx, where.F("name", "bob").P(1, 10).S(columns...))
	assert.NoError(t, err)
	assert.Equal(t, int64(1), count)
	assert.Len(t, rows, 1)
	assert.Equal(t, "bob", rows[0].Name)
}

// Store 在 db.Provider.TX 的 ctx 下自动参与事务。
func TestStore_InTransaction(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)
	ctx := context.Background()

	err := dataStore.TX(ctx, func(ctx context.Context) error {
		if err := store.Create(ctx, &UserModel{Name: "rolled back"}); err != nil {
			return err
		}
		return errors.New("abort")
	})
	assert.Error(t, err)

	var count int64
	db.Model(&UserModel{}).Count(&count)
	assert.Equal(t, int64(0), count)
}

// 表不存在时，每个方法都应把数据库错误原样返回，而不是吞掉。
func TestStore_PropagatesDBErrors(t *testing.T) {
	_, dataStore := setupTestDB(t)
	type Missing struct{ ID int64 }
	store := genericStore.NewStore[Missing](dataStore)
	ctx := context.Background()

	assert.Error(t, store.Create(ctx, &Missing{}))
	assert.Error(t, store.Update(ctx, &Missing{ID: 1}))
	assert.Error(t, store.Delete(ctx, where.F("id", 1)))

	_, err := store.Get(ctx, where.F("id", 1))
	assert.Error(t, err)
	assert.NotErrorIs(t, err, gorm.ErrRecordNotFound)

	_, _, err = store.List(ctx, nil)
	assert.Error(t, err)
	_, err = store.Count(ctx, nil)
	assert.Error(t, err)
	exists, err := store.Exists(ctx, nil)
	assert.Error(t, err)
	assert.False(t, exists)
	_, err = store.Pluck(ctx, "id", nil)
	assert.Error(t, err)
}

// 先 Count 为正、再取页失败时同样要返回错误：用不存在的排序列触发第二条查询失败。
func TestStore_ListPageQueryError(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)
	assert.NoError(t, db.Create(&UserModel{Name: "a"}).Error)

	_, _, err := store.List(context.Background(), where.NewWhere().S(clause.OrderByColumn{
		Column: clause.Column{Name: "no_such_column"},
	}))
	assert.Error(t, err)
}

// Delete 命中 0 行不是错误。
func TestStore_DeleteNoMatch(t *testing.T) {
	_, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)
	assert.NoError(t, store.Delete(context.Background(), where.F("id", 999)))
}

// 事务内 Count / Pluck / Update / Delete 也参与事务。
func TestStore_InTransactionAllOps(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)
	ctx := context.Background()
	seed := &UserModel{Name: "seed"}
	assert.NoError(t, db.Create(seed).Error)

	_ = dataStore.TX(ctx, func(ctx context.Context) error {
		seed.Name = "changed"
		assert.NoError(t, store.Update(ctx, seed))
		n, err := store.Count(ctx, where.F("name", "changed"))
		assert.NoError(t, err)
		assert.Equal(t, int64(1), n)
		names, err := store.Pluck(ctx, "name", nil)
		assert.NoError(t, err)
		assert.Equal(t, []any{"changed"}, names)
		assert.NoError(t, store.Delete(ctx, where.F("id", seed.ID)))
		return errors.New("rollback")
	})

	got, err := store.Get(ctx, where.F("id", seed.ID))
	assert.NoError(t, err)
	assert.Equal(t, "seed", got.Name)
}

// Count 忽略 opts 里的分页：返回全量匹配数，而不是 LIMIT/OFFSET 之后的行数。
func TestStore_CountIgnoresPaging(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)
	ctx := context.Background()
	for i := range 25 {
		assert.NoError(t, db.Create(&UserModel{Name: fmt.Sprintf("u%02d", i)}).Error)
	}

	for _, opts := range []*where.Options{where.P(2, 10), where.P(3, 10), where.P(9, 10), where.L(5), where.O(20)} {
		n, err := store.Count(ctx, opts)
		assert.NoError(t, err)
		assert.Equal(t, int64(25), n, "Count must return the total regardless of paging: %+v", opts)
	}
	n, err := store.Count(ctx, where.P(1, 10).F("name", "u03"))
	assert.NoError(t, err)
	assert.Equal(t, int64(1), n, "filters still apply, paging does not")
}

func TestStoreCountAndListAfterNestedScopes(t *testing.T) {
	raw, p := setupTestDB(t)
	require.NoError(t, raw.Use(genericStore.ListSimplePlugin{}))
	s := genericStore.NewStore[UserModel](p)
	require.NoError(t, raw.Create(&[]UserModel{{Name: "team-a"}, {Name: "team-b"}, {Name: "team-c"}, {Name: "other"}}).Error)
	filtered := raw.Scopes(func(q *gorm.DB) *gorm.DB {
		return q.Where("name LIKE ?", "team-%").Scopes(func(q *gorm.DB) *gorm.DB {
			return q.Offset(1).Limit(1)
		})
	})
	err := p.TX(t.Context(), func(ctx context.Context) error {
		total, err := s.Count(ctx, nil)
		require.NoError(t, err)
		require.EqualValues(t, 3, total)
		total, rows, err := s.List(ctx, where.P(1, 2))
		require.NoError(t, err)
		require.EqualValues(t, 3, total)
		require.Len(t, rows, 2)
		require.Equal(t, "team-c", rows[0].Name)
		require.Equal(t, "team-b", rows[1].Name)
		total, rows, err = s.List(ctx, where.O(2))
		require.NoError(t, err)
		require.EqualValues(t, 3, total)
		require.Len(t, rows, 1)
		require.Equal(t, "team-a", rows[0].Name)

		simple, err := s.ListSimple(ctx, nil)
		require.NoError(t, err)
		require.Equal(t, 1, simple.Offset)
		require.Equal(t, 1, simple.Limit)
		require.True(t, simple.HasMore)
		require.Len(t, simple.Items, 1)
		require.Equal(t, "team-b", simple.Items[0].Name)
		return nil
	}, galadb.WithTransaction(filtered))
	require.NoError(t, err)

	require.NoError(t, p.TX(t.Context(), func(ctx context.Context) error {
		_, err := s.Get(ctx, nil)
		require.ErrorIs(t, err, gorm.ErrRecordNotFound)
		total, rows, err := s.List(ctx, nil)
		require.NoError(t, err)
		require.EqualValues(t, 4, total)
		require.Empty(t, rows)
		simple, err := s.ListSimple(ctx, nil)
		require.NoError(t, err)
		require.Equal(t, page.SimplePage[*UserModel]{Items: []*UserModel{}}, simple)
		return nil
	}, galadb.WithTransaction(raw.Limit(0))))
}

func TestStoreListHonorsOrderFromProviderScope(t *testing.T) {
	raw, p := setupTestDB(t)
	require.NoError(t, raw.Create(&[]UserModel{{Name: "b"}, {Name: "a"}, {Name: "c"}}).Error)
	byName := raw.Scopes(func(q *gorm.DB) *gorm.DB { return q.Order("name ASC") })
	require.NoError(t, p.TX(t.Context(), func(ctx context.Context) error {
		_, rows, err := p.User().List(ctx, where.P(1, 2))
		require.NoError(t, err)
		require.Len(t, rows, 2)
		require.Equal(t, []string{"a", "b"}, []string{rows[0].Name, rows[1].Name})
		return nil
	}, galadb.WithTransaction(byName)))
}

// 没指定条数时 List 只取 page.DefaultSize 条，count 仍是全量。
func TestStore_ListDefaultsToPageSize(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)
	ctx := context.Background()
	total := page.DefaultSize + 7
	for i := range total {
		assert.NoError(t, db.Create(&UserModel{Name: fmt.Sprintf("u%03d", i)}).Error)
	}

	for name, opts := range map[string]*where.Options{
		"nil opts":        nil,
		"no limit":        where.NewWhere(),
		"filter only":     where.F("id", 1).C(),
		"limit 0 -> none": where.L(0),
	} {
		count, rows, err := store.List(ctx, opts)
		assert.NoError(t, err, name)
		if name == "filter only" {
			assert.Len(t, rows, 1, name)
			continue
		}
		assert.Equal(t, int64(total), count, name)
		assert.Len(t, rows, page.DefaultSize, name)
	}

	// 显式指定条数时不被默认值覆盖。
	_, rows, err := store.List(ctx, where.L(total))
	assert.NoError(t, err)
	assert.Len(t, rows, total)
	_, rows, err = store.List(ctx, where.P(1, 3))
	assert.NoError(t, err)
	assert.Len(t, rows, 3)
}

// F 的参数不成对时，所有执行点都返回 ErrInvalidFilter，并且不碰数据。
func TestStore_InvalidFilterReturnsError(t *testing.T) {
	db, dataStore := setupTestDB(t)
	store := genericStore.NewStore[UserModel](dataStore)
	ctx := context.Background()
	assert.NoError(t, db.Create(&[]UserModel{{Name: "a"}, {Name: "b"}}).Error)

	bad := func() *where.Options { return where.F("name") }

	assert.NotPanics(t, func() { _ = bad() })
	_, err := store.Get(ctx, bad())
	assert.ErrorIs(t, err, where.ErrInvalidFilter)
	_, _, err = store.List(ctx, bad())
	assert.ErrorIs(t, err, where.ErrInvalidFilter)
	_, err = store.ListSimple(ctx, bad())
	assert.ErrorIs(t, err, where.ErrInvalidFilter)
	_, err = store.Count(ctx, bad())
	assert.ErrorIs(t, err, where.ErrInvalidFilter)
	_, err = store.Pluck(ctx, "name", bad())
	assert.ErrorIs(t, err, where.ErrInvalidFilter)
	assert.ErrorIs(t, store.Delete(ctx, bad()), where.ErrInvalidFilter)

	var n int64
	db.Model(&UserModel{}).Count(&n)
	assert.Equal(t, int64(2), n, "a rejected Delete must not delete anything")

	// 出错的 Options 不污染 store：下一次正常查询照常工作。
	got, err := store.Get(ctx, where.F("name", "a"))
	assert.NoError(t, err)
	assert.Equal(t, "a", got.Name)
}

func TestSoleRejectsSkippedQuery(t *testing.T) {
	g, provider := setupTestDB(t)
	require.NoError(t, g.Use(genericStore.ListSimplePlugin{}))
	require.NoError(t, g.Create(&UserModel{Name: "exists"}).Error)
	// A replacement may skip the model query without returning an error.
	// Sole must not report that a matching record was absent.
	require.NoError(t, g.Callback().Query().Replace("gorm:query", func(*gorm.DB) {}))
	got, err := genericStore.NewStore[UserModel](provider).Sole(t.Context(), where.F("name", "exists"))
	require.ErrorIs(t, err, errors.ErrUnsupported)
	require.Nil(t, got)
}
