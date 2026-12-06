package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/apus-run/gala/components/db"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

type Item struct {
	ID    uint `gorm:"primaryKey"`
	Name  string
	Grp   string
	Score int
	Note  *string
}

func newItemRepo(t *testing.T, opts ...gorm.Option) (Repository[Item], *gorm.DB) {
	t.Helper()
	p := setupTestDB(t, opts...)
	db := p.DB(t.Context())
	if err := db.AutoMigrate(&Item{}); err != nil {
		t.Fatal(err)
	}
	return mustRepository[Item](t, p), db
}

func seedItems(t *testing.T, db *gorm.DB) {
	t.Helper()
	note := "n"
	rows := []Item{
		{Name: "a", Grp: "x", Score: 10, Note: &note},
		{Name: "b", Grp: "x", Score: 20},
		{Name: "c", Grp: "y", Score: 30, Note: &note},
		{Name: "d", Grp: "y", Score: 40},
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
}

func names(rows []Item) string {
	s := ""
	for _, r := range rows {
		s += r.Name
	}
	return s
}

func TestRepo_FindAndFirst(t *testing.T) {
	r, db := newItemRepo(t)
	ctx := context.Background()

	if _, err := r.FindByID(ctx, 1); !errors.Is(err, ErrRecordNotFound) {
		t.Fatalf("FindByID on empty = %v, want ErrRecordNotFound", err)
	}
	if _, err := r.First(ctx); !errors.Is(err, ErrRecordNotFound) {
		t.Fatalf("First on empty = %v, want ErrRecordNotFound", err)
	}
	_, err := r.FindOrFail(ctx, 1)
	require.ErrorIs(t, err, ErrRecordNotFound)
	require.ErrorContains(t, err, "Item with id 1")
	_, err = r.FirstOrFail(ctx)
	require.ErrorIs(t, err, ErrRecordNotFound)
	require.ErrorContains(t, err, "Item")

	seedItems(t, db)
	if got, err := r.FindByID(ctx, 2); err != nil || got.Name != "b" {
		t.Fatalf("FindByID(2) = %+v, %v", got, err)
	}
	if got, err := r.FindOrFail(ctx, 3); err != nil || got.Name != "c" {
		t.Fatalf("FindOrFail(3) = %+v, %v", got, err)
	}
	if got, err := r.First(ctx); err != nil || got.Name != "a" {
		t.Fatalf("First = %+v, %v", got, err)
	}
	if got, err := r.FirstOrFail(ctx); err != nil || got.Name != "a" {
		t.Fatalf("FirstOrFail = %+v, %v", got, err)
	}
	all, err := r.FindAll(ctx)
	if err != nil || len(all) != 4 {
		t.Fatalf("FindAll = %d rows, %v", len(all), err)
	}
}

func TestRepo_IDOperationsRequireSinglePrimaryKey(t *testing.T) {
	type Stock struct {
		Tenant string `gorm:"primaryKey"`
		Code   string `gorm:"primaryKey"`
		Qty    int
	}
	type Label struct{ Category, Name string }
	p := setupTestDB(t)
	ctx := t.Context()
	g := p.DB(ctx)
	require.NoError(t, g.AutoMigrate(&Stock{}, &Label{}))
	stocks := []Stock{{"shop", "a", 1}, {"shop", "b", 2}}
	require.NoError(t, g.Create(&stocks).Error)
	r := mustRepository[Stock](t, p)
	_, err := r.FindByID(ctx, "shop")
	require.ErrorIs(t, err, ErrInvalidID)
	require.ErrorIs(t, r.Update(ctx, "shop", &Stock{Qty: 9}), ErrInvalidID)
	require.ErrorIs(t, r.UpdateBatch(ctx, []any{"shop"}, []Stock{{Qty: 9}}), ErrInvalidID)
	require.ErrorIs(t, r.Increment(ctx, "shop", "qty", 1), ErrInvalidID)
	require.ErrorIs(t, r.Decrement(ctx, "shop", "qty", 1), ErrInvalidID)
	require.ErrorIs(t, r.Delete(ctx, "shop"), ErrInvalidID)
	require.ErrorIs(t, r.DeleteBatch(ctx, []any{"shop"}), ErrInvalidID)
	var got []Stock
	require.NoError(t, g.Order("code").Find(&got).Error)
	require.Equal(t, stocks, got)

	labels := []Label{{"shop", "a"}, {"shop", "b"}}
	require.NoError(t, g.Create(&labels).Error)
	r2 := mustRepository[Label](t, p)
	require.ErrorIs(t, r2.Delete(ctx, "shop"), ErrInvalidID)
	require.ErrorIs(t, r2.Where("category", "shop").Limit(1).Delete(ctx), gorm.ErrPrimaryKeyRequired)
	left, err := r2.Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, len(labels), left)
}

func TestRepoDistinctProjectionCountAndPagination(t *testing.T) {
	r, g := newItemRepo(t)
	ctx := t.Context()
	require.NoError(t, g.Create(&[]Item{
		{Name: "a", Grp: "x"}, {Name: "b", Grp: "x"}, {Name: "other", Grp: "y", Score: 2},
	}).Error)
	q := r.Where("grp", "x").Select("grp", "note").Distinct()
	count, err := q.Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	meta, rows, err := q.OrderByAsc("grp").Paginate(1, 1).Execute(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Nil(t, rows[0].Note)
	require.EqualValues(t, 1, meta.Total)
	require.False(t, meta.HasNext)
	_, rows, err = q.Paginate(2, 1).Execute(ctx)
	require.NoError(t, err)
	require.Empty(t, rows)

	require.NoError(t, g.Transaction(func(tx *gorm.DB) error {
		scoped := r.WithTransaction(tx.Where("grp = ?", "x"))
		// The transaction session filters by a column outside the projection.
		count, err := scoped.WhereNotNull("name").Select("score", "note").Distinct().Count(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 1, count)
		return nil
	}))
}

func TestRepoPrimaryKeyWithinScopedTransaction(t *testing.T) {
	r, g := newItemRepo(t, &gorm.Config{ClauseBuilders: map[string]clause.ClauseBuilder{
		"WHERE": func(c clause.Clause, b clause.Builder) {
			c.Builder = nil
			c.Build(b)
		},
	}})
	seedItems(t, g)
	ctx := t.Context()
	require.NoError(t, g.Transaction(func(tx *gorm.DB) error {
		scoped := r.WithTransaction(tx.Scopes(func(q *gorm.DB) *gorm.DB {
			return q.Scopes(func(q *gorm.DB) *gorm.DB {
				return q.Where("grp = ?", "x").Or("name = ?", "c")
			})
		}))
		got, err := scoped.FindByID(ctx, 3)
		require.NoError(t, err)
		require.Equal(t, "c", got.Name)
		require.ErrorIs(t, scoped.Update(ctx, 4, &Item{}), ErrRecordNotFound)
		require.NoError(t, scoped.Increment(ctx, 3, "score", 1))
		require.NoError(t, scoped.DeleteBatch(ctx, []any{2, 3}))
		return nil
	}))
	rows, err := r.OrderBy("id", "asc").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "ad", names(rows))
	require.Equal(t, 10, rows[0].Score)
}

func TestRepoCountAndExistsUseProjectedRows(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	nullable := r.WhereNull("note").Select("note")
	count, err := nullable.Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, count)
	meta, rows, err := nullable.Paginate(1, 1).Execute(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.EqualValues(t, 2, meta.Total)
	require.True(t, meta.HasNext)

	distinct := r.WhereNotNull("id").Select("grp").Distinct().Offset(1)
	exists, err := distinct.Exists(ctx)
	require.NoError(t, err)
	require.True(t, exists)
	empty, err := distinct.Offset(2).DoesNotExist(ctx)
	require.NoError(t, err)
	require.True(t, empty)
	exists, err = r.Limit(0).Exists(ctx)
	require.NoError(t, err)
	require.False(t, exists)
}

func TestRepoResultRowsAfterNestedScopes(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	require.NoError(t, g.Transaction(func(tx *gorm.DB) error {
		calls := 0
		scoped := tx.Scopes(func(q *gorm.DB) *gorm.DB {
			return q.Scopes(func(q *gorm.DB) *gorm.DB {
				calls++
				return q.Distinct().Offset(1)
			})
		})
		q := r.WithTransaction(scoped).WhereNotNull("id")
		rows, err := q.Find(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 3)
		count, err := q.Count(ctx)
		require.NoError(t, err)
		require.EqualValues(t, len(rows), count)
		require.Equal(t, 2, calls)
		exists, err := q.Exists(ctx)
		require.NoError(t, err)
		require.True(t, exists)
		require.Equal(t, 3, calls)
		meta, _, err := q.Paginate(1, 2).Execute(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 4, meta.Total)
		return nil
	}))
}

func TestRepoResultRowsKeepQueryCallbacksAndAggregates(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	require.NoError(t, g.Callback().Query().Before("gorm:query").Register("test:group_filter", func(db *gorm.DB) {
		db.Where("grp = ?", "x")
	}))
	q := r.WhereNotNull("id").Select("name")
	count, err := q.Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, count)
	exists, err := q.Offset(2).Exists(ctx)
	require.NoError(t, err)
	require.False(t, exists)

	aggregate := r.Where("grp", "empty").Select("COUNT(*) AS score")
	count, err = aggregate.Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	exists, err = aggregate.Exists(ctx)
	require.NoError(t, err)
	require.True(t, exists)
	exists, err = aggregate.Limit(0).Exists(ctx)
	require.NoError(t, err)
	require.False(t, exists)
}

func TestRepoLimitedWritesUseSelectedKeys(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	q := r.Where("grp", "x").OrWhere("grp", "y").OrderByDesc("id").Offset(1).Limit(1)
	selected, err := q.Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "c", names(selected))
	require.NoError(t, q.Update(ctx, map[string]any{"score": 99}))
	changed, err := r.Where("score", 99).Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "c", names(changed))
	require.NoError(t, q.Delete(ctx))
	require.NoError(t, r.WhereNotNull("id").Limit(0).Delete(ctx))
	require.ErrorIs(t, r.Limit(1).Delete(ctx), gorm.ErrMissingWhereClause)
	require.Error(t, r.WhereNotNull("id").Select("grp").Distinct().Limit(1).Delete(ctx))
	require.Error(t, r.WhereNotNull("id").GroupBy("grp").Limit(1).Delete(ctx))
	rows, err := r.OrderBy("id", "asc").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "abd", names(rows))
	require.NoError(t, r.WhereNotNull("id").OrderByAsc("id").Offset(2).Delete(ctx))
	rows, err = r.OrderBy("id", "asc").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "ab", names(rows))
}

func TestRepoLimitedWriteCompositeKey(t *testing.T) {
	type Stock struct {
		Tenant string `gorm:"primaryKey;column:tenant_code"`
		SKU    string `gorm:"primaryKey"`
		Qty    int
	}
	p := setupTestDB(t)
	ctx := t.Context()
	g := p.DB(ctx)
	require.NoError(t, g.AutoMigrate(&Stock{}))
	stocks := []Stock{{"a", "red", 1}, {"a", "blue", 2}, {"b", "red", 3}}
	require.NoError(t, g.Create(&stocks).Error)
	r := mustRepository[Stock](t, p)
	require.NoError(t, r.WhereNotNull("sku").OrderByAsc("qty").Limit(1).Delete(ctx))
	left, err := r.OrderBy("qty", "asc").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, stocks[1:], left)
}

func TestLimitedDeleteUsesProjectedOrder(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	// Both sort names shadow real columns. The projection also omits the real key.
	q := r.WhereNotNull("id").Select("name", "-score AS score", "100 - id AS id", "5 - id AS __gala_key_0").
		OrderByAsc("score").OrderByAsc("id").Limit(1)
	rows, err := q.Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "d", names(rows))
	require.NoError(t, q.Delete(ctx))
	left, err := r.OrderBy("id", "asc").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "abc", names(left))
}

func TestLimitedWritesWithPopulatedScopeModelMatchFind(t *testing.T) {
	for _, op := range []string{"update", "delete"} {
		t.Run(op, func(t *testing.T) {
			r, g := newItemRepo(t)
			seedItems(t, g)
			ctx := t.Context()
			scoped := g.Scopes(func(tx *gorm.DB) *gorm.DB { return tx.Model(&Item{ID: 4}) })
			q := r.WithTransaction(scoped).WhereNotNull("id").OrderByAsc("id").Limit(1)
			rows, err := q.Find(ctx)
			require.NoError(t, err)
			require.Equal(t, "a", names(rows))
			if op == "update" {
				require.NoError(t, q.Update(ctx, map[string]any{"score": 99}))
				changed, err := r.Where("score", 99).Find(ctx)
				require.NoError(t, err)
				require.Equal(t, names(rows), names(changed))
			} else {
				require.NoError(t, q.Delete(ctx))
				left, err := r.OrderBy("id", "asc").Find(ctx)
				require.NoError(t, err)
				require.Equal(t, "bcd", names(left))
			}
		})
	}
}

func TestLimitedWritesRejectAmbiguousProjection(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	for _, q := range []Query[Item]{
		r.WhereNotNull("id").Select("MAX(id) AS id").Limit(1),
		r.WhereNotNull("id").Select("DISTINCT grp").OrderByAsc("grp").Offset(1).Limit(1),
		r.WithTransaction(g.Select("COALESCE(MAX(id), ?) AS id", 0)).WhereNotNull("id").Limit(1),
	} {
		rows, err := q.Find(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Error(t, q.Update(ctx, map[string]any{"score": 99}))
		require.Error(t, q.Delete(ctx))
	}
	rows, err := r.OrderBy("id", "asc").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "abcd", names(rows))
	require.Equal(t, []int{10, 20, 30, 40}, []int{rows[0].Score, rows[1].Score, rows[2].Score, rows[3].Score})
}

func TestUnpaginatedWriteWithPopulatedScopeModelMatchesFind(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	q := r.WithTransaction(g.Scopes(func(tx *gorm.DB) *gorm.DB { return tx.Model(&Item{ID: 4}) })).
		Where("grp", "x").OrderByAsc("id")
	rows, err := q.Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "ab", names(rows))
	require.NoError(t, q.Update(ctx, map[string]any{"score": 99}))
	rows, err = r.Where("score", 99).OrderByAsc("id").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "ab", names(rows))
}

func TestUpdateBatchRechecksPhysicalRowAfterScopes(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	for _, withHaving := range []bool{false, true} {
		scoped := r.WithTransaction(g.Scopes(func(q *gorm.DB) *gorm.DB {
			q = q.Select("COALESCE(SUM(score), ?) AS score", 0)
			if withHaving {
				return q.Having("COUNT(*) >= ?", 0)
			}
			return q
		}))
		err := scoped.UpdateBatch(t.Context(), []any{1, 404}, []Item{{Name: "partial"}, {Name: "missing"}})
		require.ErrorIs(t, err, ErrRecordNotFound)
		rows, err := r.OrderBy("id", "asc").Find(t.Context())
		require.NoError(t, err)
		require.Equal(t, "abcd", names(rows))
	}
}

func TestWriteKeysUseLiveQueryCallbacks(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	type readMode struct{}
	require.NoError(t, g.Callback().Query().Before("gorm:query").Register("test:visible_items", func(tx *gorm.DB) {
		if !tx.DryRun {
			switch tx.Statement.Context.Value(readMode{}) {
			case "filtered":
				tx.Where("grp = ?", "y")
			case "aggregate":
				tx.Select("COUNT(*) AS score")
			case "distinct":
				tx.Distinct("grp")
			}
		}
	}))
	q := r.WhereNotNull("id").OrderByAsc("id").Limit(1)
	filtered := context.WithValue(t.Context(), readMode{}, "filtered")
	selected, err := q.Find(filtered)
	require.NoError(t, err)
	require.Equal(t, "c", names(selected))
	require.NoError(t, q.Update(filtered, map[string]any{"score": 99}))
	changed, err := r.Where("score", 99).Find(t.Context())
	require.NoError(t, err)
	require.Equal(t, names(selected), names(changed))
	aggregate := context.WithValue(t.Context(), readMode{}, "aggregate")
	require.Error(t, q.Delete(aggregate))
	require.Error(t, q.Delete(context.WithValue(t.Context(), readMode{}, "distinct")))
	require.ErrorIs(t, r.Update(aggregate, 404, &Item{Name: "missing"}), ErrRecordNotFound)
	rows, err := r.OrderBy("id", "asc").Find(t.Context())
	require.NoError(t, err)
	require.Equal(t, "abcd", names(rows))
}

func TestWriteKeysRejectOpaqueSelectBeforeDML(t *testing.T) {
	r, g := newItemRepo(t, &gorm.Config{ClauseBuilders: map[string]clause.ClauseBuilder{
		"SELECT": func(c clause.Clause, b clause.Builder) { c.Build(b) },
	}})
	seedItems(t, g)
	ctx := t.Context()
	q := r.WhereNotNull("id").OrderByAsc("id").Limit(1)
	require.Error(t, q.Delete(ctx))
	rows, err := r.OrderBy("id", "asc").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "abcd", names(rows))

	r, g = newItemRepo(t)
	seedItems(t, g)
	q = r.WhereNotNull("id").Select("id /* unit */").Limit(1)
	require.Error(t, q.Delete(ctx))
	raw := r.WithTransaction(g.Raw("SELECT id FROM items")).WhereNotNull("id").Limit(1)
	require.ErrorContains(t, raw.Delete(ctx), "raw SQL")
	rows, err = r.OrderBy("id", "asc").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "abcd", names(rows))
}

func TestLimitedWriteProjectionErrorsPreserveRows(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	bad := r.WhereNotNull("id").Select("items.*, missing_metric").OrderByAsc("score").Limit(1)
	require.ErrorContains(t, bad.Delete(t.Context()), "missing_metric")

	// DryRun must compile an opaque projection without opening a metadata cursor.
	dry := r.WithTransaction(g.Session(&gorm.Session{DryRun: true}))
	require.NoError(t, dry.WhereNotNull("id").Select("items.*, missing_metric").OrderByAsc("score").Limit(1).Delete(t.Context()))

	type denied struct{}
	rejected := errors.New("model query rejected")
	require.NoError(t, g.Callback().Query().Before("gorm:query").Register("test:query_filter", func(tx *gorm.DB) {
		if tx.Statement.Context.Value(denied{}) != nil {
			tx.AddError(rejected)
		}
	}))
	ctx := context.WithValue(t.Context(), denied{}, true)
	chain := r.WhereNotNull("id").Select("score AS rank").OrderByAsc("rank").Limit(1)
	_, err := chain.Count(ctx)
	require.ErrorIs(t, err, rejected)
	require.ErrorIs(t, chain.Delete(ctx), rejected)
	require.ErrorIs(t, r.Update(ctx, 404, &Item{Name: "missing"}), rejected, "propagate an error from the zero-row recheck")
	rows, err := r.OrderBy("id", "asc").Find(t.Context())
	require.NoError(t, err)
	require.Equal(t, "abcd", names(rows))
}

func TestRepositoryModelTypeAtConstruction(t *testing.T) {
	p := setupTestDB(t)
	typed, err := NewGormRepository[*UserModel](p)
	require.NoError(t, err)
	require.NoError(t, p.DB(t.Context()).Create(&UserModel{Name: "one"}).Error)
	row, err := typed.FindByID(t.Context(), 1)
	require.NoError(t, err)
	require.Equal(t, "one", (*row).Name)
	rows, err := typed.FindAll(t.Context())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "one", rows[0].Name)

	_, err = NewGormRepository[any](p)
	require.Error(t, err)
	_, err = NewGormRepository[*any](p)
	require.Error(t, err)
	_, err = NewGormRepository[int](p)
	require.Error(t, err)
	_, err = NewGormRepository[[]UserModel](p)
	require.Error(t, err)
	_, err = NewGormRepository[**UserModel](p)
	require.Error(t, err)
	_, err = NewGormRepository[UserModel](nil)
	require.Error(t, err)
	type wrappedProvider struct{ db.Provider }
	var uninitialized *wrappedProvider
	_, err = NewGormRepository[UserModel](uninitialized)
	require.Error(t, err)
}

func TestLimitedUpdatePreservesSelectFieldsAndOrdinalOrder(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	require.NoError(t, g.Transaction(func(tx *gorm.DB) error {
		scoped := r.WithTransaction(tx.Select("score * ? AS rank, name", -1).Order("1 ASC"))
		q := scoped.WhereNotNull("id").Limit(1)
		rows, err := q.Find(ctx)
		require.NoError(t, err)
		require.Equal(t, "d", names(rows))
		// A parameterized Select is a GORM SELECT clause. A separate Omit on
		// the write still restricts which columns can be updated.
		scoped = r.WithTransaction(tx.Select("score * ? AS rank, name", -1).Order("1 ASC").Omit("score"))
		return scoped.WhereNotNull("id").Limit(1).Update(ctx, map[string]any{"name": "selected", "score": 0})
	}))
	rows, err := r.OrderBy("id", "asc").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "abcselected", names(rows))
	require.Equal(t, 40, rows[3].Score)
}

func TestLimitedDeleteWithImplicitProjectionAndOrdinalOrder(t *testing.T) {
	type Ranked struct {
		Score int
		ID    uint `gorm:"primaryKey"`
	}
	p := setupTestDB(t)
	ctx := t.Context()
	g := p.DB(ctx)
	require.NoError(t, g.AutoMigrate(&Ranked{}))
	r := mustRepository[Ranked](t, p)
	require.NoError(t, r.CreateBatch(ctx, []Ranked{{Score: 30}, {Score: 10}}))
	require.NoError(t, g.Transaction(func(tx *gorm.DB) error {
		q := r.WithTransaction(tx.Order("1 ASC")).WhereNotNull("id").Limit(1)
		rows, err := q.Find(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, 10, rows[0].Score)
		return q.Delete(ctx)
	}))
	left, err := r.FindAll(ctx)
	require.NoError(t, err)
	require.Len(t, left, 1)
	require.Equal(t, 30, left[0].Score)
}

func TestLimitedDeleteWithJoinedWildcard(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	require.NoError(t, g.Transaction(func(tx *gorm.DB) error {
		joined := tx.Joins("JOIN (SELECT id AS source_id, 5 - id AS __gala_key_0 FROM items) AS other ON other.source_id = items.id")
		q := r.WithTransaction(joined).WhereNotNull("items.id").
			Select("name", "other.*", "-score AS score").OrderByAsc("score").Limit(1)
		return q.Delete(ctx)
	}))
	left, err := r.OrderBy("id", "asc").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "abc", names(left))
}

func TestJoinedWritesRespectJoinedPredicates(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	require.NoError(t, g.Transaction(func(tx *gorm.DB) error {
		visible := r.WithTransaction(tx.Joins("JOIN items AS matching ON matching.id = items.id AND matching.grp = ?", "x"))
		_, err := visible.FindByID(ctx, 3)
		require.ErrorIs(t, err, ErrRecordNotFound)
		require.ErrorIs(t, visible.Update(ctx, 3, &Item{Score: 90}), ErrRecordNotFound)
		require.ErrorIs(t, visible.Delete(ctx, 3), ErrRecordNotFound)
		require.NoError(t, visible.Increment(ctx, 3, "score", 1))

		repeated := r.WithTransaction(tx.Joins("JOIN items AS other ON other.grp = items.grp").Offset(1).Limit(1))
		rows, err := repeated.Where("items.id", 1).Find(ctx)
		require.NoError(t, err)
		require.Equal(t, "a", names(rows))
		require.NoError(t, repeated.Update(ctx, 1, &Item{}))
		require.ErrorIs(t, r.WithTransaction(tx.Limit(0)).Update(ctx, 1, &Item{Score: 90}), ErrRecordNotFound)

		q := visible.Where("matching.grp", "x").OrderByDesc("items.id").Limit(1)
		rows, err = q.Find(ctx)
		require.NoError(t, err)
		require.Equal(t, "b", names(rows))
		require.NoError(t, q.Update(ctx, map[string]any{"score": 90}))
		var changed []Item
		require.NoError(t, tx.Where("score = ?", 90).Find(&changed).Error)
		require.Equal(t, "b", names(changed))
		require.NoError(t, q.Delete(ctx))
		return visible.DeleteBatch(ctx, []any{1, 3})
	}))
	left, err := r.OrderBy("id", "asc").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "cd", names(left))
	require.Equal(t, 30, left[0].Score)
}

func TestLimitedWritesAfterNestedScopes(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	require.NoError(t, g.Transaction(func(tx *gorm.DB) error {
		calls := 0
		scoped := tx.Scopes(func(q *gorm.DB) *gorm.DB {
			return q.Scopes(func(q *gorm.DB) *gorm.DB {
				calls++
				return q.Order("id DESC").Limit(1)
			})
		})
		q := r.WithTransaction(scoped).WhereNotNull("id")
		require.NoError(t, q.Update(ctx, map[string]any{"score": 55}))
		var changed []Item
		require.NoError(t, tx.Where("score = ?", 55).Find(&changed).Error)
		require.Equal(t, "d", names(changed))
		require.NoError(t, q.Delete(ctx))
		require.Equal(t, 2, calls)
		return nil
	}))
	left, err := r.OrderBy("id", "asc").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "abc", names(left))
}

func TestZeroLimitReplacesPositiveLimit(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	q := r.WhereNotNull("id").OrderByAsc("id").Limit(2).Offset(1).Limit(0)
	require.NoError(t, q.Delete(ctx))
	left, err := r.OrderBy("id", "asc").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "abcd", names(left))
	rows, err := q.Find(ctx)
	require.NoError(t, err)
	require.Empty(t, rows)
	rows, err = q.Limit(1).Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "b", names(rows))
}

func TestRepositoryWindowOverridesNestedScopes(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	require.NoError(t, g.Transaction(func(tx *gorm.DB) error {
		scoped := tx.Scopes(func(q *gorm.DB) *gorm.DB {
			return q.Scopes(func(q *gorm.DB) *gorm.DB { return q.Limit(2).Offset(1) })
		})
		q := r.WithTransaction(scoped).WhereNotNull("id").OrderByAsc("id").Limit(0)
		rows, err := q.Find(ctx)
		require.NoError(t, err)
		require.Empty(t, rows)
		_, err = q.First(ctx)
		require.ErrorIs(t, err, ErrRecordNotFound)
		values, err := q.Pluck(ctx, "id")
		require.NoError(t, err)
		require.Empty(t, values)
		count, err := q.Count(ctx)
		require.NoError(t, err)
		require.Zero(t, count)
		exists, err := q.Exists(ctx)
		require.NoError(t, err)
		require.False(t, exists)
		require.NoError(t, q.Update(ctx, map[string]any{"name": "unexpected"}))
		require.NoError(t, q.Delete(ctx))

		rows, err = q.Limit(1).Find(ctx)
		require.NoError(t, err)
		require.Equal(t, "b", names(rows), "inherit the scope's offset")
		rows, err = q.Limit(1).Offset(0).Find(ctx)
		require.NoError(t, err)
		require.Equal(t, "a", names(rows))
		return nil
	}))
	rows, err := r.OrderBy("id", "asc").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "abcd", names(rows))
}

func TestRepo_UpdateDelete(t *testing.T) {
	r, db := newItemRepo(t)
	ctx := context.Background()
	seedItems(t, db)

	if err := r.Update(ctx, 1, &Item{Name: "a2"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got, _ := r.FindByID(ctx, 1); got.Name != "a2" {
		t.Fatalf("after Update name = %q", got.Name)
	}
	if err := r.Update(ctx, 999, &Item{Name: "zz"}); !errors.Is(err, ErrRecordNotFound) {
		t.Fatalf("Update missing = %v, want ErrRecordNotFound", err)
	}

	if err := r.Delete(ctx, 1); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := r.Delete(ctx, 1); !errors.Is(err, ErrRecordNotFound) {
		t.Fatalf("Delete again = %v, want ErrRecordNotFound", err)
	}
}

func TestRepo_WhereQueries(t *testing.T) {
	r, db := newItemRepo(t)
	ctx := context.Background()
	seedItems(t, db)

	cases := []struct {
		name string
		q    Query[Item]
		want string
	}{
		{"Where", r.Where("grp", "x"), "ab"},
		{"WhereIn", r.WhereIn("name", []any{"a", "d"}), "ad"},
		{"WhereNotIn", r.WhereNotIn("name", []any{"a", "d"}), "bc"},
		{"WhereBetween", r.WhereBetween("score", 15, 35), "bc"},
		{"WhereNull", r.WhereNull("note"), "bd"},
		{"WhereNotNull", r.WhereNotNull("note"), "ac"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rows, err := c.q.OrderByAsc("id").Find(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if names(rows) != c.want {
				t.Fatalf("got %q, want %q", names(rows), c.want)
			}
		})
	}
}

func TestRepo_RepositoryLevelBuilders(t *testing.T) {
	r, db := newItemRepo(t)
	ctx := context.Background()
	seedItems(t, db)

	rows, err := r.OrderBy("score", "DESC").Limit(2).Offset(1).Find(ctx)
	if err != nil || names(rows) != "cb" {
		t.Fatalf("OrderBy/Limit/Offset = %q, %v, want cb", names(rows), err)
	}
	rows, err = r.Limit(1).Find(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("Limit = %d, %v", len(rows), err)
	}
	if _, err := r.With("NoSuchRelation").Find(ctx); err == nil {
		t.Fatal("With(unknown relation) should fail")
	}
}

func TestRepo_QueryChain(t *testing.T) {
	r, db := newItemRepo(t)
	ctx := context.Background()
	seedItems(t, db)

	rows, err := r.Where("grp", "y").OrderByDesc("score").Find(ctx)
	if err != nil || names(rows) != "dc" {
		t.Fatalf("OrderByDesc = %q, %v", names(rows), err)
	}
	rows, err = r.Where("grp", "x").WhereNotNull("note").Find(ctx)
	if err != nil || names(rows) != "a" {
		t.Fatalf("chained = %q, %v", names(rows), err)
	}
	rows, err = r.Where("grp", "x").Limit(1).Offset(1).OrderByAsc("id").Find(ctx)
	if err != nil || names(rows) != "b" {
		t.Fatalf("Limit/Offset = %q, %v", names(rows), err)
	}
	rows, err = r.Where("grp", "x").Select("name").Distinct().OrderByAsc("name").Find(ctx)
	if err != nil || names(rows) != "ab" {
		t.Fatalf("Select/Distinct = %q, %v", names(rows), err)
	}
	if _, err := r.Where("grp", "x").With("NoSuchRelation").Find(ctx); err == nil {
		t.Fatal("With(unknown relation) should fail")
	}
}

func TestRepo_GroupByHaving(t *testing.T) {
	r, db := newItemRepo(t)
	ctx := context.Background()
	seedItems(t, db)

	type agg struct {
		Grp string
		N   int
	}
	var out []agg
	q := r.WhereNotNull("name").GroupBy("grp").Having("COUNT(*) >= ?", 2).Select("grp", "COUNT(*) AS n")
	g := q.(*GormQuery[Item])
	if err := g.db(ctx).Model(&Item{}).Order("`grp`").Scan(&out).Error; err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 || out[0].N != 2 {
		t.Fatalf("GroupBy/Having = %+v", out)
	}

	// 多字段分组走 fields[1:] 分支。
	if _, err := r.WhereNotNull("name").GroupBy("grp", "name").Find(ctx); err != nil {
		t.Fatalf("GroupBy(2 fields): %v", err)
	}
}

func TestRepo_OrWhere(t *testing.T) {
	r, db := newItemRepo(t)
	ctx := context.Background()
	seedItems(t, db)

	rows, err := r.Where("name", "a").OrWhere("name", "d").OrderByAsc("id").Find(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if names(rows) != "ad" {
		t.Fatalf("Where(a).OrWhere(d) = %q, want ad", names(rows))
	}
}

func TestRepo_Terminals(t *testing.T) {
	r, db := newItemRepo(t)
	ctx := context.Background()

	if ok, err := r.Exists(ctx); err != nil || ok {
		t.Fatalf("Exists on empty = %v, %v", ok, err)
	}
	if ok, err := r.DoesNotExist(ctx); err != nil || !ok {
		t.Fatalf("DoesNotExist on empty = %v, %v", ok, err)
	}
	if _, err := r.Where("name", "x").First(ctx); !errors.Is(err, ErrRecordNotFound) {
		t.Fatalf("Query.First on empty = %v", err)
	}
	if _, err := r.Where("name", "x").FirstOrFail(ctx); !errors.Is(err, ErrRecordNotFound) {
		t.Fatalf("Query.FirstOrFail on empty = %v, want ErrRecordNotFound", err)
	}

	seedItems(t, db)

	if n, err := r.Count(ctx); err != nil || n != 4 {
		t.Fatalf("Count = %d, %v", n, err)
	}
	if ok, _ := r.Exists(ctx); !ok {
		t.Fatal("Exists = false")
	}
	if ok, _ := r.DoesNotExist(ctx); ok {
		t.Fatal("DoesNotExist = true")
	}

	q := r.Where("grp", "x")
	if n, err := q.Count(ctx); err != nil || n != 2 {
		t.Fatalf("Query.Count = %d, %v", n, err)
	}
	if ok, err := q.Exists(ctx); err != nil || !ok {
		t.Fatalf("Query.Exists = %v, %v", ok, err)
	}
	if ok, err := q.DoesNotExist(ctx); err != nil || ok {
		t.Fatalf("Query.DoesNotExist = %v, %v", ok, err)
	}
	if got, err := q.OrderByAsc("id").First(ctx); err != nil || got.Name != "a" {
		t.Fatalf("Query.First = %+v, %v", got, err)
	}
	if got, err := q.OrderByAsc("id").FirstOrFail(ctx); err != nil || got.Name != "a" {
		t.Fatalf("Query.FirstOrFail = %+v, %v", got, err)
	}
	vals, err := q.OrderByAsc("id").Pluck(ctx, "name")
	if err != nil || len(vals) != 2 {
		t.Fatalf("Query.Pluck = %v, %v", vals, err)
	}
}

func TestRepo_Pluck(t *testing.T) {
	r, db := newItemRepo(t)
	ctx := context.Background()
	seedItems(t, db)

	vals, err := r.Pluck(ctx, "name")
	if err != nil || len(vals) != 4 {
		t.Fatalf("Pluck = %v, %v", vals, err)
	}
	strs, err := r.PluckString(ctx, "name")
	if err != nil || len(strs) != 4 || strs[0] != "a" {
		t.Fatalf("PluckString = %v, %v", strs, err)
	}
	ints, err := r.PluckInt(ctx, "score")
	if err != nil || len(ints) != 4 || ints[3] != 40 {
		t.Fatalf("PluckInt = %v, %v", ints, err)
	}
}

func TestRepo_QueryUpdateDelete(t *testing.T) {
	r, db := newItemRepo(t)
	ctx := context.Background()
	seedItems(t, db)

	if err := r.Where("grp", "x").Update(ctx, map[string]any{"score": 99}); err != nil {
		t.Fatalf("Query.Update: %v", err)
	}
	if n, _ := r.Where("score", 99).Count(ctx); n != 2 {
		t.Fatalf("after Update, score=99 rows = %d, want 2", n)
	}
	if err := r.Where("grp", "y").Delete(ctx); err != nil {
		t.Fatalf("Query.Delete: %v", err)
	}
	if n, _ := r.Count(ctx); n != 2 {
		t.Fatalf("after Delete count = %d, want 2", n)
	}
}

func TestRepo_Batch(t *testing.T) {
	r, _ := newItemRepo(t)
	ctx := context.Background()

	rows := make([]Item, 250)
	for i := range rows {
		rows[i] = Item{Name: fmt.Sprintf("n%03d", i), Score: i}
	}
	if err := r.CreateBatch(ctx, rows); err != nil {
		t.Fatalf("CreateBatch: %v", err)
	}
	if n, _ := r.Count(ctx); n != 250 {
		t.Fatalf("count = %d, want 250", n)
	}

	if err := r.UpdateBatch(ctx, []any{1, 2}, []Item{{Name: "u1"}, {Name: "u2"}}); err != nil {
		t.Fatalf("UpdateBatch: %v", err)
	}
	if got, _ := r.FindByID(ctx, 2); got.Name != "u2" {
		t.Fatalf("after UpdateBatch name = %q", got.Name)
	}
	if err := r.UpdateBatch(ctx, []any{1}, []Item{{}, {}}); err == nil {
		t.Fatal("UpdateBatch with mismatched lengths should fail")
	}

	if err := r.DeleteBatch(ctx, []any{1, 2, 3}); err != nil {
		t.Fatalf("DeleteBatch: %v", err)
	}
	if n, _ := r.Count(ctx); n != 247 {
		t.Fatalf("after DeleteBatch count = %d, want 247", n)
	}
}

func TestRepoEmptyDeleteBatchSkipsSQL(t *testing.T) {
	var statements []string
	r, database := newItemRepo(t, &gorm.Config{Logger: captureLogger{&statements}})
	seedItems(t, database)
	statements = nil
	require.NoError(t, r.DeleteBatch(t.Context(), nil))
	require.NoError(t, r.UpdateBatch(t.Context(), nil, nil))
	require.Empty(t, statements)
}

func TestRepoQueryIsImmutableAndEmptyWhereNotIn(t *testing.T) {
	r, database := newItemRepo(t)
	seedItems(t, database)
	ctx := t.Context()

	// Empty WhereNotIn must match all rows instead of emitting NOT IN (NULL).
	all, err := r.WhereNotIn("name", nil).OrderByAsc("id").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "abcd", names(all))

	// Branching a base query must not mutate it.
	base := r.Where("grp", "x")
	first, err := base.Where("name", "a").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "a", names(first))
	second, err := base.Where("name", "b").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "b", names(second))
	combined, err := base.OrderByAsc("id").Find(ctx)
	require.NoError(t, err)
	require.Equal(t, "ab", names(combined))
}

func TestRepoDuplicateKeyMapsToErrDuplicateRecord(t *testing.T) {
	p := setupTestDB(t)
	r := mustRepository[UserModel](t, p)
	ctx := t.Context()
	require.NoError(t, r.Create(ctx, &UserModel{Name: "alice", Email: "a@example.com"}))
	err := r.Create(ctx, &UserModel{Name: "alice", Email: "b@example.com"})
	require.ErrorIs(t, err, ErrDuplicateRecord)
	require.ErrorIs(t, err, gorm.ErrDuplicatedKey)
}

func TestRepoPointerModelCreateBatchOver100(t *testing.T) {
	p := setupTestDB(t)
	r, err := NewGormRepository[*UserModel](p)
	require.NoError(t, err)
	rows := make([]*UserModel, 105)
	for i := range rows {
		rows[i] = &UserModel{Name: fmt.Sprintf("u%03d", i), Email: fmt.Sprintf("u%03d@example.com", i)}
	}
	require.NoError(t, r.CreateBatch(t.Context(), rows))
	n, err := r.Count(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 105, n)
}

func TestRepo_IncrementDecrement(t *testing.T) {
	r, db := newItemRepo(t)
	ctx := context.Background()
	seedItems(t, db)

	if err := r.Increment(ctx, 1, "score", 5); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.FindByID(ctx, 1); got.Score != 15 {
		t.Fatalf("after Increment score = %d, want 15", got.Score)
	}
	if err := r.Decrement(ctx, 1, "score", 3); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.FindByID(ctx, 1); got.Score != 12 {
		t.Fatalf("after Decrement score = %d, want 12", got.Score)
	}
}

func TestRepo_WithTransaction(t *testing.T) {
	r, db := newItemRepo(t)
	ctx := context.Background()

	tx := db.Begin()
	txRepo := r.WithTransaction(tx)
	if err := txRepo.Create(ctx, &Item{Name: "in-tx"}); err != nil {
		t.Fatal(err)
	}
	if n, _ := txRepo.Count(ctx); n != 1 {
		t.Fatalf("count inside tx = %d, want 1", n)
	}
	tx.Rollback()
	if n, _ := r.Count(ctx); n != 0 {
		t.Fatalf("count after rollback = %d, want 0", n)
	}
}

// UpdateBatch 在 WithTransaction 的事务里调用时必须仍能成功（嵌套走 savepoint）。
func TestRepo_UpdateBatchInsideTransaction(t *testing.T) {
	r, db := newItemRepo(t)
	ctx := context.Background()
	seedItems(t, db)

	tx := db.Begin()
	defer tx.Rollback()
	if err := r.WithTransaction(tx).UpdateBatch(ctx, []any{1}, []Item{{Name: "nested"}}); err != nil {
		t.Fatalf("UpdateBatch inside a transaction: %v", err)
	}
}

// 仓库级入口（Where/WhereIn/...）与 Query 上的同名方法各自独立实现，需要分别覆盖。
func TestRepo_RepositoryLevelWhere(t *testing.T) {
	r, db := newItemRepo(t)
	ctx := context.Background()
	seedItems(t, db)

	cases := []struct {
		name string
		q    Query[Item]
		want string
	}{
		{"Where", r.Where("grp", "x"), "ab"},
		{"WhereIn", r.WhereIn("name", []any{"a", "d"}), "ad"},
		{"WhereNotIn", r.WhereNotIn("name", []any{"a", "d"}), "bc"},
		{"WhereBetween", r.WhereBetween("score", 15, 35), "bc"},
		{"WhereNull", r.WhereNull("note"), "bd"},
		{"WhereNotNull", r.WhereNotNull("note"), "ac"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rows, err := c.q.OrderByAsc("id").Find(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if names(rows) != c.want {
				t.Fatalf("got %q, want %q", names(rows), c.want)
			}
		})
	}

	rows, err := r.Offset(3).OrderBy("id", "ASC").Find(ctx)
	if err != nil || names(rows) != "d" {
		t.Fatalf("Offset(3) = %q, %v, want d", names(rows), err)
	}
}

// 表不存在时，非 NotFound 的数据库错误必须原样透出，而不是被映射成 ErrRecordNotFound。
func TestRepo_PropagatesNonNotFoundErrors(t *testing.T) {
	type Ghost struct {
		ID   uint
		Name string
	}
	p := setupTestDB(t)
	r := mustRepository[Ghost](t, p)
	ctx := context.Background()

	notNotFound := func(name string, err error) {
		t.Helper()
		if err == nil || errors.Is(err, ErrRecordNotFound) {
			t.Fatalf("%s = %v, want a raw database error", name, err)
		}
	}

	_, err := r.FindByID(ctx, 1)
	notNotFound("FindByID", err)
	_, err = r.FindOrFail(ctx, 1)
	notNotFound("FindOrFail", err)
	_, err = r.First(ctx)
	notNotFound("First", err)
	_, err = r.FirstOrFail(ctx)
	notNotFound("FirstOrFail", err)
	notNotFound("Update", r.Update(ctx, 1, &Ghost{Name: "x"}))
	notNotFound("Delete", r.Delete(ctx, 1))
	notNotFound("UpdateBatch", r.UpdateBatch(ctx, []any{1}, []Ghost{{Name: "x"}}))

	_, err = r.Where("id", 1).First(ctx)
	notNotFound("Query.First", err)
	_, err = r.Where("id", 1).FirstOrFail(ctx)
	notNotFound("Query.FirstOrFail", err)
	_, _, err = r.Where("id", 1).Paginate(1, 10).Execute(ctx)
	notNotFound("Paginate.Execute", err)
}

// GormQuery 自己的链式 Where* 与仓库级入口是两份实现，从仓库级入口起链再调用一遍。
func TestRepo_ChainedWhere(t *testing.T) {
	r, db := newItemRepo(t)
	ctx := context.Background()
	seedItems(t, db)

	cases := []struct {
		name string
		q    Query[Item]
		want string
	}{
		{"Where", r.Limit(10).Where("grp", "x"), "ab"},
		{"WhereIn", r.Limit(10).WhereIn("name", []any{"a", "d"}), "ad"},
		{"WhereNotIn", r.Limit(10).WhereNotIn("name", []any{"a", "d"}), "bc"},
		{"WhereBetween", r.Limit(10).WhereBetween("score", 15, 35), "bc"},
		{"WhereNull", r.Limit(10).WhereNull("note"), "bd"},
		{"WhereNotNull", r.Limit(10).WhereNotNull("note"), "ac"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rows, err := c.q.OrderByAsc("id").Find(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if names(rows) != c.want {
				t.Fatalf("got %q, want %q", names(rows), c.want)
			}
		})
	}
}

// Count 成功、取页失败：用不存在的排序列让第二条查询报错，错误必须透出。
func TestRepo_PaginateRowsQueryError(t *testing.T) {
	r, db := newItemRepo(t)
	seedItems(t, db)

	meta, rows, err := r.OrderBy("no_such_column", "ASC").Paginate(1, 10).Execute(context.Background())
	if err == nil {
		t.Fatal("Execute should fail when the page query fails")
	}
	if meta != nil || rows != nil {
		t.Fatalf("meta = %v, rows = %v, want nil on error", meta, rows)
	}
}

// ---- 字段名注入：字段名始终作为一个带引号的标识符进入 SQL，永远不会被当作 SQL 片段 ----

var hostile = []string{
	"name; DROP TABLE items",
	"note IS NULL OR 1=1 OR note",
	"name FROM items --",
	"score = 999, name",
	"name) OR 1=1 --",
	"name` OR 1=1 OR `name",
	"name\" OR 1=1 OR \"name",
}

// 每个接收字段名的入口：恶意字段名只会被当成一个不存在的列，查询失败，
// 生成的 SQL 里它整体在一对引号之内，数据不被修改，也不会多返回行。
func TestRepo_HostileFieldNamesAreQuoted(t *testing.T) {
	var sqls []string
	r, db := newItemRepo(t, &gorm.Config{Logger: captureLogger{&sqls}})
	ctx := context.Background()
	seedItems(t, db)

	for _, f := range hostile {
		t.Run(fmt.Sprintf("%q", f), func(t *testing.T) {
			checks := map[string]func() error{
				"Where":        func() error { _, err := r.Where(f, 1).Find(ctx); return err },
				"WhereIn":      func() error { _, err := r.WhereIn(f, []any{1}).Find(ctx); return err },
				"WhereNotIn":   func() error { _, err := r.WhereNotIn(f, []any{1}).Find(ctx); return err },
				"WhereBetween": func() error { _, err := r.WhereBetween(f, 1, 2).Find(ctx); return err },
				"WhereNull":    func() error { _, err := r.WhereNull(f).Find(ctx); return err },
				"WhereNotNull": func() error { _, err := r.WhereNotNull(f).Find(ctx); return err },
				"OrWhere":      func() error { _, err := r.Where("name", "a").OrWhere(f, 1).Find(ctx); return err },
				"OrderBy":      func() error { _, err := r.OrderBy(f, "ASC").Find(ctx); return err },
				"OrderByDesc":  func() error { _, err := r.Where("name", "a").OrderByDesc(f).Find(ctx); return err },
				"GroupBy":      func() error { _, err := r.Where("name", "a").GroupBy(f).Find(ctx); return err },
				"Pluck":        func() error { _, err := r.Pluck(ctx, f); return err },
				"PluckString":  func() error { _, err := r.PluckString(ctx, f); return err },
				"PluckInt":     func() error { _, err := r.PluckInt(ctx, f); return err },
				"QueryPluck":   func() error { _, err := r.Where("name", "a").Pluck(ctx, f); return err },
				"Increment":    func() error { return r.Increment(ctx, 1, f, 1) },
				"Decrement":    func() error { return r.Decrement(ctx, 1, f, 1) },
			}
			for name, fn := range checks {
				sqls = nil
				if err := fn(); err == nil {
					t.Errorf("%s(%q) succeeded, want an unknown-column error", name, f)
				}
				for _, q := range sqls {
					if strings.Contains(strings.ToUpper(q), "DROP TABLE") && !strings.Contains(q, "`name; DROP TABLE items`") {
						t.Errorf("%s: field escaped its quotes: %s", name, q)
					}
					if strings.Contains(q, " OR 1=1") && !strings.Contains(q, "`") {
						t.Errorf("%s: unquoted payload: %s", name, q)
					}
				}
			}
		})
	}

	// 没有任何副作用：表还在，数据原封不动。
	if n, err := r.Count(ctx); err != nil || n != 4 {
		t.Fatalf("count = %d, %v, want 4", n, err)
	}
	if got, _ := r.FindByID(ctx, 1); got.Score != 10 || got.Name != "a" {
		t.Fatalf("row 1 modified: %+v", got)
	}
}

// 主键参数不能被当作原始 SQL：id 为字符串时 gorm 的 First(&x, id) 会拼进 WHERE。
func TestRepo_PrimaryKeyIsNeverRawSQL(t *testing.T) {
	r, db := newItemRepo(t)
	ctx := context.Background()
	seedItems(t, db)

	if got, err := r.FindByID(ctx, "0 OR 1=1"); err == nil {
		t.Fatalf("FindByID(injection) returned %+v, want not found", got)
	}
	if err := r.Delete(ctx, "0 OR 1=1"); !errors.Is(err, ErrRecordNotFound) {
		t.Fatalf("Delete(injection) = %v, want ErrRecordNotFound", err)
	}
	if n, _ := r.Count(ctx); n != 4 {
		t.Fatalf("count = %d, want 4 (nothing deleted)", n)
	}
}

func TestRepo_ValidIdentifiersAndDirection(t *testing.T) {
	var sqls []string
	r, db := newItemRepo(t, &gorm.Config{Logger: captureLogger{&sqls}})
	ctx := context.Background()
	seedItems(t, db)

	rows, err := r.Where("items.grp", "x").OrderBy("items.score", "desc").Find(ctx)
	if err != nil || names(rows) != "ba" {
		t.Fatalf("qualified + lower-case direction = %q, %v", names(rows), err)
	}
	// 方向只认 DESC，其余（包括注入尝试）一律正序，字符串本身从不进入 SQL。
	for _, d := range []string{"", "ASC; DROP TABLE items", "sideways", "ASC, name"} {
		sqls = nil
		rows, err := r.OrderBy("score", d).Find(ctx)
		if err != nil || names(rows) != "abcd" {
			t.Errorf("OrderBy direction %q = %q, %v, want ascending abcd", d, names(rows), err)
		}
		for _, q := range sqls {
			if d != "" && strings.Contains(q, d) {
				t.Errorf("direction %q leaked into SQL: %s", d, q)
			}
		}
	}
}

// 一条失败的链不会污染仓库：下一次查询照常工作。
func TestRepo_FailedChainDoesNotPoisonRepo(t *testing.T) {
	r, db := newItemRepo(t)
	ctx := context.Background()
	seedItems(t, db)

	if _, err := r.Where("bad field", 1).Where("name", "a").Limit(1).Find(ctx); err == nil {
		t.Fatal("query on an unknown column should fail")
	}
	rows, err := r.Where("name", "a").Find(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("repo poisoned by a failed chain: %d rows, %v", len(rows), err)
	}
	if n, err := r.Count(ctx); err != nil || n != 4 {
		t.Fatalf("Count after failed chain = %d, %v", n, err)
	}
}

func TestRepo_GroupByNoFields(t *testing.T) {
	r, db := newItemRepo(t)
	seedItems(t, db)
	rows, err := r.Where("grp", "x").GroupBy().OrderByAsc("id").Find(context.Background())
	if err != nil || names(rows) != "ab" {
		t.Fatalf("GroupBy() with no fields = %q, %v, want a no-op", names(rows), err)
	}
}

// Exists 只取一行，不数全部匹配行。
func TestRepo_ExistsSelectsOneRow(t *testing.T) {
	var sqls []string
	r, db := newItemRepo(t, &gorm.Config{Logger: captureLogger{&sqls}})
	ctx := context.Background()
	sqls = nil

	if ok, err := r.Exists(ctx); err != nil || ok {
		t.Fatalf("Exists on empty = %v, %v", ok, err)
	}
	seedItems(t, db.Session(&gorm.Session{Logger: logger.Discard}))
	if ok, err := r.Where("grp", "y").Exists(ctx); err != nil || !ok {
		t.Fatalf("Query.Exists = %v, %v", ok, err)
	}
	if ok, err := r.Where("grp", "nobody").Exists(ctx); err != nil || ok {
		t.Fatalf("Query.Exists(no match) = %v, %v", ok, err)
	}
	for _, q := range sqls {
		if strings.Contains(strings.ToLower(q), "count(") {
			t.Errorf("Exists must not COUNT: %s", q)
		}
		if !strings.Contains(strings.ToLower(q), "limit 1") {
			t.Errorf("Exists must LIMIT 1: %s", q)
		}
	}
	if len(sqls) == 0 {
		t.Fatal("no SQL captured")
	}
}

// GroupBy 与 Pluck 改用 clause 之后，合法列名、限定列名、多字段分组、Distinct 仍然正常。
func TestRepo_GroupByAndPluckWithClauses(t *testing.T) {
	r, db := newItemRepo(t)
	ctx := context.Background()
	seedItems(t, db)

	type agg struct {
		Grp string
		N   int
	}
	var out []agg
	q := r.WhereNotNull("name").GroupBy("items.grp").Having("COUNT(*) >= ?", 2).Select("grp", "COUNT(*) AS n")
	if err := q.(*GormQuery[Item]).db(ctx).Model(&Item{}).Order("grp").Scan(&out).Error; err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 || out[0].N != 2 || out[1].Grp != "y" {
		t.Fatalf("GroupBy(qualified)+Having = %+v", out)
	}

	vals, err := r.Where("grp", "x").Select("grp").Distinct().Pluck(ctx, "grp")
	if err != nil || len(vals) != 1 {
		t.Fatalf("Distinct Pluck = %v, %v, want one value", vals, err)
	}
	strs, err := r.PluckString(ctx, "items.name")
	if err != nil || len(strs) != 4 {
		t.Fatalf("PluckString(qualified) = %v, %v", strs, err)
	}
}

func TestFindByIDPreservesSharedConditions(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	first := clause.Or(clause.Eq{Column: "grp", Value: "x"})
	second := clause.Eq{Column: "grp", Value: "y"}
	group := clause.AndConditions{Exprs: []clause.Expression{first, second}}
	require.NoError(t, g.Transaction(func(tx *gorm.DB) error {
		scoped := r.WithTransaction(tx.Where(group))
		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, id := range []uint{1, 2, 3, 4} {
			wg.Go(func() {
				<-start
				row, err := scoped.FindByID(ctx, id)
				if err != nil || row == nil || row.ID != id {
					t.Errorf("FindByID(%d) = %+v, %v", id, row, err)
				}
			})
		}
		close(start)
		wg.Wait()
		return nil
	}))
	require.Equal(t, []clause.Expression{first, second}, group.Exprs)
}

func TestConcurrentFindPreservesTransactionConditions(t *testing.T) {
	r, g := newItemRepo(t)
	seedItems(t, g)
	ctx := t.Context()
	first := clause.Or(clause.Eq{Column: "grp", Value: "x"})
	second := clause.Eq{Column: "grp", Value: "y"}
	for _, nested := range []bool{false, true} {
		exprs := []clause.Expression{first, second}
		where := clause.Where{Exprs: exprs}
		if nested {
			where.Exprs = []clause.Expression{clause.AndConditions{Exprs: exprs}}
		}
		require.NoError(t, g.Transaction(func(tx *gorm.DB) error {
			q := r.WithTransaction(tx.Clauses(where)).OrderBy("id", "asc")
			start := make(chan struct{})
			var wg sync.WaitGroup
			for range 4 {
				wg.Go(func() {
					<-start
					rows, err := q.Find(ctx)
					if err != nil || names(rows) != "abcd" {
						t.Errorf("Find() = %q, %v", names(rows), err)
					}
				})
			}
			close(start)
			wg.Wait()
			return nil
		}))
		require.Equal(t, []clause.Expression{first, second}, exprs)
	}
}
