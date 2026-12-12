package repo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/internal/query"
	"github.com/apus-run/gala/components/db/page"
)

type UserModel struct {
	ID    uint   `gorm:"primaryKey"`
	Name  string `gorm:"uniqueIndex"`
	Email string `gorm:"uniqueIndex"`
}

func setupTestDB(t *testing.T, opts ...gorm.Option) db.Provider {
	t.Helper()
	p, err := db.NewDB(sqlite.Open(":memory:"), opts...)
	if err != nil {
		t.Fatalf("Failed to open test database: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	if err := p.DB(t.Context()).AutoMigrate(&UserModel{}); err != nil {
		t.Fatalf("Failed to migrate test database: %v", err)
	}
	return p
}

func TestWhereExprPreservesBaseQuery(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	base := r.WhereExpr(gorm.Expr("score >= ?", 20)).OrderByAsc("id")
	rows, err := base.WhereExpr(gorm.Expr("grp = ?", "x")).Find(t.Context())
	require.NoError(t, err)
	require.Equal(t, "b", names(rows))
	rows, err = base.Find(t.Context())
	require.NoError(t, err)
	require.Equal(t, "bcd", names(rows))
}

func TestWhereExprRejectsMissingPredicate(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	base := r.Where("grp", "x")
	for _, expr := range []clause.Expression{nil, (*clause.Eq)(nil)} {
		q := base.WhereExpr(expr)
		_, err := q.Find(t.Context())
		require.ErrorIs(t, err, gorm.ErrInvalidData)
		require.ErrorIs(t, q.Update(t.Context(), map[string]any{"grp": "changed"}), gorm.ErrInvalidData)
		require.ErrorIs(t, q.Delete(t.Context()), gorm.ErrInvalidData)
	}
	rows, err := base.OrderByAsc("id").Find(t.Context())
	require.NoError(t, err)
	require.Equal(t, "ab", names(rows))
}

func TestScalarQueriesMatchFind(t *testing.T) {
	for _, name := range []string{"ordinal order", "scoped model", "distinct query callback"} {
		t.Run(name, func(t *testing.T) {
			r, g := newItemRepo(t)
			seedItems(t, g)
			ctx := t.Context()
			if name == "distinct query callback" {
				require.NoError(t, g.Callback().Query().Before("gorm:query").Register("test:distinct", func(q *gorm.DB) {
					q.Distinct()
				}))
			}
			require.NoError(t, g.Transaction(func(tx *gorm.DB) error {
				switch name {
				case "ordinal order":
					tx = tx.Order("2 DESC")
				case "scoped model":
					tx = tx.Scopes(func(q *gorm.DB) *gorm.DB { return q.Model(&Item{ID: 2}) })
				}
				q := r.WithTransaction(tx).WhereNotNull("id").Offset(1)
				rows, err := q.Find(ctx)
				require.NoError(t, err)
				require.Len(t, rows, 3)
				count, err := q.Count(ctx)
				require.NoError(t, err)
				require.EqualValues(t, len(rows), count)
				exists, err := q.Exists(ctx)
				require.NoError(t, err)
				require.True(t, exists)
				meta, page, err := q.Paginate(2, 1).Execute(ctx)
				require.NoError(t, err)
				require.EqualValues(t, 4, meta.Total)
				require.Len(t, page, 1)
				return nil
			}))
		})
	}
}

func TestScalarQueriesApplyLiveQueryFilters(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	var calls int
	require.NoError(t, g.Callback().Query().Before("gorm:query").Register("test:tenant", func(q *gorm.DB) {
		if !q.DryRun {
			calls++
			q.Where("grp = ?", "x")
		}
	}))
	q := r.WhereNotNull("id")
	count, err := q.Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, count)
	exists, err := r.Where("grp", "y").Exists(ctx)
	require.NoError(t, err)
	require.False(t, exists)
	meta, rows, err := q.Paginate(1, 3).Execute(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, meta.Total)
	require.Len(t, rows, 2)
	require.Equal(t, 4, calls)
}

func TestScalarQueriesPreserveGroupPositions(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	require.NoError(t, g.Transaction(func(tx *gorm.DB) error {
		q := r.WithTransaction(tx.Group("1, 2")).WhereNotNull("id")
		rows, err := q.Find(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 4)
		n, err := q.Count(ctx)
		require.NoError(t, err)
		require.EqualValues(t, len(rows), n)
		exists, err := q.Offset(1).Exists(ctx)
		require.NoError(t, err)
		require.True(t, exists)
		meta, pageRows, err := q.Paginate(2, 1).Execute(ctx)
		require.NoError(t, err)
		require.EqualValues(t, len(rows), meta.Total)
		require.Len(t, pageRows, 1)
		return nil
	}))
}

func TestResultColumnsClosesRowsOnCallbackError(t *testing.T) {
	_, g := newItemRepo(t)
	pool, err := g.DB()
	require.NoError(t, err)
	var cursor *sql.Rows
	rejected := errors.New("metadata rejected")
	require.NoError(t, g.Callback().Row().After("gorm:row").Register("test:reject_metadata", func(q *gorm.DB) {
		cursor, _ = q.Statement.Dest.(*sql.Rows)
		q.AddError(rejected)
	}))
	t.Cleanup(func() {
		if cursor != nil {
			_ = cursor.Close()
		}
	})
	compiled := g.Session(&gorm.Session{DryRun: true}).Select("COUNT(*) AS score").Find(&[]Item{})
	require.NoError(t, compiled.Error)
	_, err = query.ResultColumns(compiled, false)
	require.ErrorIs(t, err, rejected)
	require.NotNil(t, cursor)
	require.Zero(t, pool.Stats().InUse)
}

func TestPluckUsesFinalTransactionScope(t *testing.T) {
	r, g := newItemRepo(t)
	require.NoError(t, g.Create(&[]Item{{Grp: "x", Score: 1}, {Grp: "x", Score: 1}, {Grp: "y", Score: 2}}).Error)
	ctx := t.Context()
	require.NoError(t, g.Transaction(func(tx *gorm.DB) error {
		r := r.WithTransaction(tx.Scopes(func(q *gorm.DB) *gorm.DB { return q.Distinct() }))
		groups, err := r.Pluck(ctx, "grp")
		require.NoError(t, err)
		require.ElementsMatch(t, []any{"x", "y"}, groups)
		groups, err = r.WhereNotNull("id").Pluck(ctx, "items.grp")
		require.NoError(t, err)
		require.ElementsMatch(t, []any{"x", "y"}, groups)
		names, err := r.PluckString(ctx, "Grp")
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"x", "y"}, names)
		scores, err := r.PluckInt(ctx, "score")
		require.NoError(t, err)
		require.ElementsMatch(t, []int{1, 2}, scores)
		return nil
	}))
}

func TestFirstRespectsFinalWindow(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	_, err := r.Limit(0).First(ctx)
	require.ErrorIs(t, err, ErrRecordNotFound)
	require.NoError(t, g.Transaction(func(tx *gorm.DB) error {
		empty := r.WithTransaction(tx.Scopes(func(q *gorm.DB) *gorm.DB { return q.Limit(0) }))
		_, err := empty.First(ctx)
		require.ErrorIs(t, err, ErrRecordNotFound)
		_, err = empty.FindByID(ctx, 1)
		require.ErrorIs(t, err, ErrRecordNotFound)
		scoped := r.WithTransaction(tx.Scopes(func(q *gorm.DB) *gorm.DB {
			return q.Where("grp = ?", "y").Order("score DESC")
		}))
		row, err := scoped.First(ctx)
		require.NoError(t, err)
		require.Equal(t, "d", row.Name)
		_, err = scoped.FindByID(ctx, 1)
		require.ErrorIs(t, err, ErrRecordNotFound)
		return nil
	}))
}

func TestConnectDB(t *testing.T) {
	p := setupTestDB(t)
	sqlDB, err := p.DB(t.Context()).DB()
	if err != nil {
		t.Fatalf("Failed to get sql.DB from gorm.DB: %v", err)
	}

	if err := sqlDB.Ping(); err != nil {
		t.Fatalf("Failed to ping database: %v", err)
	}
}

type userRepository struct {
	*Repository[UserModel]
}

func NewUserRepository(p db.Provider) (*userRepository, error) {
	r, err := New[UserModel](p)
	if err != nil {
		return nil, err
	}
	return &userRepository{Repository: r}, nil
}

func (r *userRepository) FindByEmail(ctx context.Context, email string) (*UserModel, error) {
	result, err := r.Where("email", email).First(ctx)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrRecordNotFound
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

func TestRepoCRUD(t *testing.T) {
	p := setupTestDB(t)
	userRepo, err := NewUserRepository(p)
	require.NoError(t, err)

	ctx := context.Background()
	// Create
	user := &UserModel{Name: "John Doe", Email: "moocss@163.com"}
	err = userRepo.Create(ctx, user)
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}

	// Read
	fetchedUser, err := userRepo.FindByID(ctx, user.ID)
	if err != nil {
		t.Fatalf("Failed to find user by ID: %v", err)
	}
	if fetchedUser.Name != "John Doe" {
		t.Fatalf("Expected name 'John Doe', got '%s'", fetchedUser.Name)
	}

	// Query
	result, err := userRepo.FindByEmail(ctx, "moocss@163.com")
	if err != nil {
		t.Fatalf("Failed to find user by email: %v", err)
	}
	if result.ID != user.ID {
		t.Fatalf("Expected user ID '%d', got '%d'", user.ID, result.ID)
	}
}

func TestGormPaginate(t *testing.T) {
	p := setupTestDB(t)

	for i := range 25 {
		user := &UserModel{
			Name:  fmt.Sprintf("user-%02d", i),
			Email: fmt.Sprintf("user-%02d@example.com", i),
		}
		if err := p.DB(t.Context()).Create(user).Error; err != nil {
			t.Fatalf("seed user: %v", err)
		}
	}

	userRepo := mustRepository[UserModel](t, p)

	// 调用方事先设置的 Limit/Offset 不能影响总数与分页参数。
	meta, rows, err := userRepo.Limit(5).Offset(3).OrderBy("id", "ASC").Paginate(2, 10).Execute(context.Background())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if meta.Total != 25 || meta.TotalPages != 3 {
		t.Fatalf("meta = %+v, want total=25 totalPages=3", meta)
	}
	if meta.Page != 2 || meta.PerPage != 10 || !meta.HasNext || !meta.HasPrev {
		t.Fatalf("meta = %+v, want page=2 perPage=10 hasNext=true hasPrev=true", meta)
	}
	if len(rows) != 10 {
		t.Fatalf("len(rows) = %d, want 10", len(rows))
	}
	if rows[0].ID != 11 || rows[9].ID != 20 {
		t.Fatalf("rows span ids %d..%d, want 11..20", rows[0].ID, rows[9].ID)
	}

	// 末页不越界，也不误报下一页。
	meta, rows, err = userRepo.Limit(100).Paginate(3, 10).Execute(context.Background())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(rows) != 5 || meta.HasNext {
		t.Fatalf("len(rows) = %d, hasNext = %v, want 5 and false", len(rows), meta.HasNext)
	}
}

func TestFirstPageOverridesExistingWindow(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	q := r.OrderBy("id", "asc").Limit(1).Offset(2)
	check := func(q *Query[Item]) {
		t.Helper()
		meta, rows, err := q.Paginate(1, 2).Execute(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 4, meta.Total)
		require.Equal(t, "ab", names(rows))
	}
	check(q)
	rows, err := q.Offset(0).Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "a", names(rows))

	require.NoError(t, g.Transaction(func(tx *gorm.DB) error {
		scoped := r.WithTransaction(tx.Scopes(func(q *gorm.DB) *gorm.DB {
			return q.Scopes(func(q *gorm.DB) *gorm.DB { return q.Limit(1).Offset(3) })
		}))
		check(scoped.OrderBy("id", "asc"))
		return nil
	}))
}

func TestGormPaginateEmpty(t *testing.T) {
	p := setupTestDB(t)
	userRepo := mustRepository[UserModel](t, p)

	meta, rows, err := userRepo.Limit(100).Paginate(1, 0).Execute(context.Background())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if rows == nil || len(rows) != 0 {
		t.Fatalf("rows = %#v, want an empty non-nil slice", rows)
	}
	if meta.Total != 0 || meta.TotalPages != 0 || meta.HasNext || meta.HasPrev {
		t.Fatalf("meta = %+v, want a zero-value meta", meta)
	}
	if meta.PerPage != page.DefaultSize {
		t.Fatalf("PerPage = %d, want %d", meta.PerPage, page.DefaultSize)
	}
}

func TestGormPaginateBeyondEnd(t *testing.T) {
	p := setupTestDB(t)
	if err := p.DB(t.Context()).Create(&UserModel{Name: "only", Email: "only@example.com"}).Error; err != nil {
		t.Fatalf("seed user: %v", err)
	}
	userRepo := mustRepository[UserModel](t, p)

	meta, rows, err := userRepo.Limit(100).Paginate(9, 10).Execute(context.Background())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if meta.Total != 1 || meta.Page != 9 || meta.TotalPages != 1 || meta.HasNext {
		t.Fatalf("meta = %+v, want total=1 page=9 totalPages=1 hasNext=false", meta)
	}
	if rows == nil || len(rows) != 0 {
		t.Fatalf("rows = %#v, want an empty non-nil slice", rows)
	}
}

func TestWhereExprKeepsTenantScope(t *testing.T) {
	ctx := t.Context()
	match := clause.Gte{Column: "score", Value: 20}
	for _, tc := range []struct {
		name string
		expr clause.Expression
	}{
		{"single", clause.Or(match)},
		{"multiple", clause.Or(match, clause.Eq{Column: "name", Value: "none"})},
		{"raw", gorm.Expr("score = ?\nOR score > ?", 20, 20)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, g := newItemRepo(t)
			seedItems(t, g)
			q := r.Where("grp", "x").WhereExpr(tc.expr)
			rows, err := q.Find(ctx)
			require.NoError(t, err)
			require.Equal(t, "b", names(rows))
			require.NoError(t, q.Update(ctx, map[string]any{"note": "updated"}))
			rows, err = r.Where("note", "updated").Find(ctx)
			require.NoError(t, err)
			require.Equal(t, "b", names(rows))
			require.NoError(t, q.Delete(ctx))
			rows, err = r.OrderBy("id", "asc").Find(ctx)
			require.NoError(t, err)
			require.Equal(t, "acd", names(rows))
		})
	}
}

type scoreFilter []int

func (s scoreFilter) Build(b clause.Builder) {
	clause.Eq{Column: "score", Value: s[0]}.Build(b)
}

func TestWhereExprBuildsSlicePredicate(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	rows, err := r.Where("grp", "x").WhereExpr(scoreFilter{20}).Find(t.Context())
	require.NoError(t, err)
	require.Equal(t, "b", names(rows))
}

func TestWhereExprNestedEmptyPredicates(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	for _, expr := range []clause.Expression{
		clause.Or(clause.Or()),
		clause.And(clause.Eq{Column: "score", Value: 20}, (*clause.Eq)(nil)),
		clause.Not((*clause.OrConditions)(nil)),
		&clause.Where{Exprs: []clause.Expression{nil}},
		clause.OrConditions{},
	} {
		q := r.Where("grp", "x").WhereExpr(expr)
		require.ErrorIs(t, q.Delete(t.Context()), gorm.ErrInvalidData)
	}
	rows, err := r.OrderBy("id", "asc").Find(t.Context())
	require.NoError(t, err)
	require.Equal(t, "abcd", names(rows))
}
