// Package repo provides a generic GORM repository: CRUD, chained queries,
// bulk and atomic field operations behind one [Repository] interface |
// repo 提供泛型 GORM 仓储：以 [Repository] 接口收拢 CRUD、链式查询、批量与原子字段操作.
//
// # Notes | 说明
//
// GormRepository[T] implements [Repository]. Query methods return
// [Query] for chaining Where / OrderBy / Limit. Each operation resolves its
// session from the provider using the execution context, including inside TX.
// 仓储可以跨请求复用。链式查询在 Find、Count 等终结方法执行时按 ctx 取句柄，
// 从而使用当前读路由或 Provider.TX 的事务。查不到记录时返回 [ErrRecordNotFound]。
//
// # Example | 示例
//
//	r, err := repo.NewGormRepository[User](provider)
//	if err != nil {
//		return err
//	}
//	users, err := r.Where("age", 18).OrderBy("id", "desc").Limit(10).Find(ctx)
package repo

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/internal/query"
)

// GormRepository is a GORM-based implementation of Repository | GormRepository 是 Repository 的 GORM 实现。
type GormRepository[T any] struct {
	provider  db.Provider
	modelType reflect.Type
	opts      []db.Option // Set by WithTransaction for an explicitly supplied transaction.
}

// NewGormRepository builds a repository for a struct T or a pointer to a struct.
// Use T = User for reads returning *User. The provider resolves each session
// from the operation's context. Construction does not open a database session.
// T 可以是结构体或其指针。通常使用 User，单条查询返回 *User。
func NewGormRepository[T any](provider db.Provider) (Repository[T], error) {
	modelType := reflect.TypeFor[T]()
	if modelType.Kind() == reflect.Pointer {
		modelType = modelType.Elem()
	}
	if modelType.Kind() != reflect.Struct {
		return nil, fmt.Errorf("db/repo: model type %s must be a struct or a pointer to a struct", reflect.TypeFor[T]())
	}
	p := reflect.ValueOf(provider)
	if !p.IsValid() || (p.Kind() == reflect.Pointer && p.IsNil()) {
		return nil, errors.New("db/repo: a provider is required")
	}
	return &GormRepository[T]{provider: provider, modelType: modelType}, nil
}

func (r *GormRepository[T]) db(ctx context.Context) *gorm.DB {
	return r.provider.DB(ctx, r.opts...)
}

// GORM may populate embedded pointers and write fields back into Statement.Model.
func (r *GormRepository[T]) newModel() any {
	return reflect.New(r.modelType).Interface()
}

func (r *GormRepository[T]) byID(session *gorm.DB, ids ...any) *gorm.DB {
	return query.ByID(session, r.newModel(), ErrInvalidID, ids...)
}

// FindByID finds a record by its primary key | FindByID 按主键查找一条记录。
func (r *GormRepository[T]) FindByID(ctx context.Context, id any) (*T, error) {
	var result T
	// Use a primary-key equality condition instead of First(&result, id):
	// when id is a string, gorm would treat it as raw SQL.
	// 用主键等值条件而不是 First(&result, id)：id 为 string 时 gorm 会把它当原始 SQL。
	err := query.First(r.byID(r.db(ctx), id), &result)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrRecordNotFound
		}
		return nil, err
	}
	return &result, nil
}

// FindOrFail finds a record or returns an error | FindOrFail 查找记录，找不到时返回错误。
func (r *GormRepository[T]) FindOrFail(ctx context.Context, id any) (*T, error) {
	result, err := r.FindByID(ctx, id)
	if err != nil {
		if errors.Is(err, ErrRecordNotFound) {
			return nil, fmt.Errorf("%w: %s with id %v", ErrRecordNotFound, r.modelType.Name(), id)
		}
		return nil, err
	}
	return result, nil
}

// First gets the first result | First 取第一条结果。
func (r *GormRepository[T]) First(ctx context.Context) (*T, error) {
	return r.query().First(ctx)
}

// FirstOrFail gets the first result or returns an error | FirstOrFail 取第一条结果，取不到时返回错误。
func (r *GormRepository[T]) FirstOrFail(ctx context.Context) (*T, error) {
	result, err := r.First(ctx)
	if err != nil {
		if errors.Is(err, ErrRecordNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrRecordNotFound, r.modelType.Name())
		}
		return nil, err
	}
	return result, nil
}

// FindAll gets all records | FindAll 取全部记录。
func (r *GormRepository[T]) FindAll(ctx context.Context) ([]T, error) {
	var results []T
	err := r.db(ctx).Find(query.SelectRows(&results)).Error
	return results, err
}

func mapDuplicateErr(err error) error {
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return fmt.Errorf("%w: %w", ErrDuplicateRecord, err)
	}
	return err
}

// Create inserts a new record | Create 插入一条新记录。
func (r *GormRepository[T]) Create(ctx context.Context, data *T) error {
	return mapDuplicateErr(r.db(ctx).Create(data).Error)
}

// Update updates an existing record | Update 更新一条已存在的记录。
func (r *GormRepository[T]) Update(ctx context.Context, id any, data *T) error {
	return r.update(r.db(ctx), id, data)
}

func (r *GormRepository[T]) update(session *gorm.DB, id any, data *T) error {
	return mapDuplicateErr(query.PatchExisting(r.byID(session, id), data, ErrRecordNotFound))
}

// Delete deletes a record by ID | Delete 按 ID 删除一条记录。
func (r *GormRepository[T]) Delete(ctx context.Context, id any) error {
	result := r.byID(r.db(ctx), id).Delete(query.LimitWrite(nil))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrRecordNotFound
	}
	return nil
}

func (r *GormRepository[T]) query() *GormQuery[T] {
	return &GormQuery[T]{repo: r}
}

// Where creates a new query with a WHERE condition | Where 创建一个带 WHERE 条件的新查询。
func (r *GormRepository[T]) Where(field string, value any) Query[T] {
	return r.query().Where(field, value)
}

// WhereIn creates a new query with a WHERE IN condition | WhereIn 创建一个带 WHERE IN 条件的新查询。
func (r *GormRepository[T]) WhereIn(field string, values []any) Query[T] {
	return r.query().WhereIn(field, values)
}

// WhereNotIn creates a new query with a WHERE NOT IN condition | WhereNotIn 创建一个带 WHERE NOT IN 条件的新查询。
func (r *GormRepository[T]) WhereNotIn(field string, values []any) Query[T] {
	return r.query().WhereNotIn(field, values)
}

// WhereBetween creates a new query with a WHERE BETWEEN condition | WhereBetween 创建一个带 WHERE BETWEEN 条件的新查询。
func (r *GormRepository[T]) WhereBetween(field string, start, end any) Query[T] {
	return r.query().WhereBetween(field, start, end)
}

// WhereNull creates a new query with a WHERE NULL condition | WhereNull 创建一个带 WHERE NULL 条件的新查询。
func (r *GormRepository[T]) WhereNull(field string) Query[T] {
	return r.query().WhereNull(field)
}

// WhereNotNull creates a new query with a WHERE NOT NULL condition | WhereNotNull 创建一个带 WHERE NOT NULL 条件的新查询。
func (r *GormRepository[T]) WhereNotNull(field string) Query[T] {
	return r.query().WhereNotNull(field)
}

// With eager loads related data | With 预加载关联数据。
func (r *GormRepository[T]) With(relation string) Query[T] {
	return r.query().With(relation)
}

// OrderBy adds ordering to the query, see GormQuery.OrderBy | OrderBy 为查询添加排序，见 GormQuery.OrderBy。
func (r *GormRepository[T]) OrderBy(field string, direction string) Query[T] {
	return r.query().OrderBy(field, direction)
}

// Limit adds a limit to the query | Limit 为查询添加 limit。
func (r *GormRepository[T]) Limit(limit int) Query[T] {
	return r.query().Limit(limit)
}

// Offset adds an offset to the query | Offset 为查询添加 offset。
func (r *GormRepository[T]) Offset(offset int) Query[T] {
	return r.query().Offset(offset)
}

// Exists checks if any records match. It fetches a single row instead of
// counting all matching rows.
// Exists 检查是否有匹配记录。只取一行，不数全部匹配行。
func (r *GormRepository[T]) Exists(ctx context.Context) (bool, error) {
	return r.query().Exists(ctx)
}

// DoesNotExist checks if no records match | DoesNotExist 检查是否没有匹配记录。
func (r *GormRepository[T]) DoesNotExist(ctx context.Context) (bool, error) {
	exists, err := r.Exists(ctx)
	return !exists, err
}

// Count counts the number of records | Count 统计记录条数。
func (r *GormRepository[T]) Count(ctx context.Context) (int64, error) {
	return r.query().Count(ctx)
}

// Pluck extracts values from a single column | Pluck 取单列的值。
func (r *GormRepository[T]) Pluck(ctx context.Context, field string) ([]any, error) {
	return r.query().Pluck(ctx, field)
}

// PluckString extracts string values from a single column | PluckString 取单列的字符串值。
func (r *GormRepository[T]) PluckString(ctx context.Context, field string) ([]string, error) {
	var results []string
	err := r.query().pluck(ctx, field, &results)
	return results, err
}

// PluckInt extracts int values from a single column | PluckInt 取单列的整数值。
func (r *GormRepository[T]) PluckInt(ctx context.Context, field string) ([]int, error) {
	var results []int
	err := r.query().pluck(ctx, field, &results)
	return results, err
}

// CreateBatch inserts multiple records | CreateBatch 插入多条记录。
func (r *GormRepository[T]) CreateBatch(ctx context.Context, data []T) error {
	return mapDuplicateErr(query.CreateBatch(ctx, r.provider, r.db(ctx), data))
}

// UpdateBatch updates multiple records. An empty list succeeds without executing SQL.
// UpdateBatch 更新多条记录。空列表直接返回成功。
func (r *GormRepository[T]) UpdateBatch(ctx context.Context, ids []any, data []T) error {
	if len(ids) != len(data) {
		return errors.New("db/repo: ids and data must have the same length")
	}
	if len(ids) == 0 {
		return nil
	}

	// Transaction nests as a savepoint inside an existing transaction and
	// rolls back on panic too.
	// Transaction 在已有事务里嵌套为 savepoint，panic 时也会回滚。
	return query.WriteBatch(ctx, r.provider, r.db(ctx), r.newModel(), func(tx *gorm.DB) error {
		for i, id := range ids {
			if err := r.update(tx, id, &data[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteBatch deletes the given primary keys. An empty list succeeds without executing SQL.
// DeleteBatch 按主键批量删除。空列表直接返回成功。
func (r *GormRepository[T]) DeleteBatch(ctx context.Context, ids []any) error {
	if len(ids) == 0 {
		return nil
	}
	return r.byID(r.db(ctx), ids...).Delete(query.LimitWrite(nil)).Error
}

// Increment increases a field value. A missing or invisible ID is a no-op returning nil.
// Increment 增加某个字段的值；目标 ID 不存在或不可见时静默返回 nil。
func (r *GormRepository[T]) Increment(ctx context.Context, id any, field string, value int) error {
	data := map[string]any{field: gorm.Expr("? + ?", clause.Column{Name: field}, value)}
	return r.byID(r.db(ctx), id).UpdateColumns(query.LimitWrite(data)).Error
}

// Decrement decreases a field value. A missing or invisible ID is a no-op returning nil.
// Decrement 减少某个字段的值；目标 ID 不存在或不可见时静默返回 nil。
func (r *GormRepository[T]) Decrement(ctx context.Context, id any, field string, value int) error {
	data := map[string]any{field: gorm.Expr("? - ?", clause.Column{Name: field}, value)}
	return r.byID(r.db(ctx), id).UpdateColumns(query.LimitWrite(data)).Error
}

// WithTransaction creates a new repository instance with a transaction | WithTransaction 创建一个绑定事务的新仓储实例。
func (r *GormRepository[T]) WithTransaction(tx *gorm.DB) Repository[T] {
	return &GormRepository[T]{
		provider:  r.provider,
		modelType: r.modelType,
		opts:      []db.Option{db.WithTransaction(tx)},
	}
}
