package repo

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/apus-run/gala/components/db/internal/query"
	"github.com/apus-run/gala/components/db/page"
)

// Query builds a chain of filters for a repository.
// Builder methods return a new query without mutating the receiver, so a base
// query can be safely branched or executed concurrently.
// 链式构造方法不会修改接收者，基础查询可以安全派生或并发执行。
type Query[T any] struct {
	repo   *Repository[T]
	steps  []func(*gorm.DB) *gorm.DB
	window query.Window
}

func (q *Query[T]) clone() *Query[T] {
	return &Query[T]{
		repo:   q.repo,
		steps:  slices.Clone(q.steps),
		window: q.window,
	}
}

// Keep the chain's operations until the terminal method supplies its context.
func (q *Query[T]) add(step func(*gorm.DB) *gorm.DB) *Query[T] {
	c := q.clone()
	c.steps = append(c.steps, step)
	return c
}

func (q *Query[T]) db(ctx context.Context) *gorm.DB {
	session := q.repo.db(ctx)
	for _, step := range q.steps {
		session = step(session)
	}
	return q.window.Bind(session)
}

// WhereExpr adds one parenthesized predicate with AND. A nil predicate fails with gorm.ErrInvalidData.
// WhereExpr 向已有筛选条件添加 GORM 表达式。
func (q *Query[T]) WhereExpr(expr clause.Expression) *Query[T] {
	return q.add(func(db *gorm.DB) *gorm.DB {
		if missingPredicate(expr) {
			tx := db.Session(&gorm.Session{})
			tx.AddError(gorm.ErrInvalidData)
			return tx
		}
		return db.Where(predicate{expr})
	})
}

// GORM joins a single clause.Or term to the preceding predicate with OR.
// Build the group directly so even a slice-backed expression stays one term.
type predicate struct{ expr clause.Expression }

func (p predicate) Build(b clause.Builder) {
	b.WriteByte('(')
	p.expr.Build(b)
	b.WriteByte(')')
}

// Dynamic filters can contain empty groups, e.g. clause.Or(clause.And()).
func missingPredicate(expr clause.Expression) bool {
	v := reflect.ValueOf(expr)
	switch v.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Pointer:
		if v.IsNil() {
			return true
		}
		v = v.Elem()
	case reflect.Func, reflect.Slice, reflect.Map, reflect.Chan:
		return v.IsNil()
	}
	var children []clause.Expression
	switch group := v.Interface().(type) {
	case clause.AndConditions:
		children = group.Exprs
	case clause.OrConditions:
		children = group.Exprs
	case clause.NotConditions:
		children = group.Exprs
	case clause.Where:
		children = group.Exprs
	default:
		return false
	}
	return len(children) == 0 || slices.ContainsFunc(children, missingPredicate)
}

// Where adds a WHERE condition using clause.Eq | Where 用 clause.Eq 添加 WHERE 条件。
func (q *Query[T]) Where(field string, value any) *Query[T] {
	return q.WhereExpr(clause.Eq{Column: field, Value: value})
}

// WhereIn adds a WHERE IN condition using clause.IN | WhereIn 用 clause.IN 添加 WHERE IN 条件。
func (q *Query[T]) WhereIn(field string, values []any) *Query[T] {
	return q.WhereExpr(clause.IN{Column: field, Values: values})
}

// WhereNotIn adds a WHERE NOT IN condition using clause.Not and clause.IN.
// An empty values slice is a no-op instead of emitting NOT IN (NULL).
// WhereNotIn 用 clause.Not 和 clause.IN 添加 WHERE NOT IN 条件；空列表为空操作。
func (q *Query[T]) WhereNotIn(field string, values []any) *Query[T] {
	if len(values) == 0 {
		return q
	}
	return q.WhereExpr(clause.Not(clause.IN{Column: field, Values: values}))
}

// WhereBetween adds a WHERE BETWEEN condition using clause.And with Gte and Lte | WhereBetween 用 clause.And 组合 Gte 和 Lte 添加 WHERE BETWEEN 条件。
func (q *Query[T]) WhereBetween(field string, start, end any) *Query[T] {
	return q.WhereExpr(clause.And(
		clause.Gte{Column: clause.Column{Name: field}, Value: start},
		clause.Lte{Column: clause.Column{Name: field}, Value: end},
	))
}

// WhereNull adds a WHERE IS NULL condition using clause.IsNull | WhereNull 用 clause.IsNull 添加 WHERE IS NULL 条件。
func (q *Query[T]) WhereNull(field string) *Query[T] {
	return q.WhereExpr(clause.Eq{Column: field, Value: nil})
}

// WhereNotNull adds a WHERE IS NOT NULL condition using clause.Neq | WhereNotNull 用 clause.Neq 添加 WHERE IS NOT NULL 条件。
func (q *Query[T]) WhereNotNull(field string) *Query[T] {
	return q.WhereExpr(clause.Neq{Column: field, Value: nil})
}

// OrWhere adds an OR condition using clause.Or and clause.Eq | OrWhere 用 clause.Or 和 clause.Eq 添加 OR 条件。
func (q *Query[T]) OrWhere(field string, value any) *Query[T] {
	return q.add(func(db *gorm.DB) *gorm.DB {
		return db.Or(clause.Eq{Column: field, Value: value})
	})
}

// With preloads a relationship | With 预加载关联。
func (q *Query[T]) With(relation string) *Query[T] {
	return q.add(func(db *gorm.DB) *gorm.DB { return db.Preload(relation) })
}

// OrderBy adds ordering. direction "DESC" (case-insensitive) sorts descending
// and everything else ascending; gorm quotes the column name. Sort fields
// coming from a request should still go through the where.Sortable whitelist.
// OrderBy 添加排序。direction 为 "DESC"（不区分大小写）时倒序，其余一律正序；
// 列名由 gorm 加引号。请求带来的排序字段仍应走 where.Sortable 白名单。
func (q *Query[T]) OrderBy(field string, direction string) *Query[T] {
	order := clause.OrderByColumn{Column: clause.Column{Name: field}, Desc: strings.EqualFold(direction, "DESC")}
	return q.add(func(db *gorm.DB) *gorm.DB { return db.Order(order) })
}

// OrderByDesc adds descending order, see OrderBy | OrderByDesc 添加倒序，见 OrderBy。
func (q *Query[T]) OrderByDesc(field string) *Query[T] {
	return q.OrderBy(field, "DESC")
}

// OrderByAsc adds ascending order, see OrderBy | OrderByAsc 添加正序，见 OrderBy。
func (q *Query[T]) OrderByAsc(field string) *Query[T] {
	return q.OrderBy(field, "ASC")
}

// Limit sets the maximum number of rows, including zero.
func (q *Query[T]) Limit(limit int) *Query[T] {
	c := q.clone()
	c.window.Limit = &limit
	return c
}

// Offset sets the number of rows to skip. Zero starts at the first row.
func (q *Query[T]) Offset(offset int) *Query[T] {
	c := q.clone()
	offset = max(0, offset)
	c.window.Offset = &offset
	return c
}

// GroupBy adds grouping. With no fields it is a no-op. db.Group(string) is
// not used: a field containing spaces or symbols would be treated by gorm
// as raw SQL.
// GroupBy 添加分组。不传字段时是空操作。
// 不用 db.Group(string)：字段含空格或符号时 gorm 会把它当原始 SQL。
func (q *Query[T]) GroupBy(fields ...string) *Query[T] {
	if len(fields) == 0 {
		return q
	}
	c := q.clone()
	for _, field := range fields {
		group := clause.GroupBy{Columns: []clause.Column{{Name: field}}}
		c.steps = append(c.steps, func(db *gorm.DB) *gorm.DB { return db.Clauses(group) })
	}
	return c
}

// Having adds a HAVING clause. condition is a raw SQL fragment and must be a
// compile-time constant; values go in through the value placeholder.
// Having 添加 HAVING 子句。condition 是原始 SQL 片段，只能是编译期常量，
// 值通过 value 占位符传入。
func (q *Query[T]) Having(condition string, value any) *Query[T] {
	return q.add(func(db *gorm.DB) *gorm.DB { return db.Having(condition, value) })
}

// Select specifies the projection using compile-time SQL fragments. Reads can
// select aggregates. Joined or limited writes require a row-preserving projection.
// Select 可以用 COUNT(*) AS n 等表达式读取聚合结果。联表或限量写入的投影须能对应到原始记录。
func (q *Query[T]) Select(fields ...string) *Query[T] {
	return q.add(func(db *gorm.DB) *gorm.DB { return db.Select(fields) })
}

// Distinct adds DISTINCT | Distinct 添加 DISTINCT。
func (q *Query[T]) Distinct() *Query[T] {
	return q.add(func(db *gorm.DB) *gorm.DB { return db.Distinct() })
}

// Find executes the query and returns results | Find 执行查询并返回结果。
func (q *Query[T]) Find(ctx context.Context) ([]T, error) {
	var results []T
	err := q.db(ctx).Find(query.SelectRows(&results)).Error
	if err != nil {
		return nil, err
	}
	return results, nil
}

// First gets the first result | First 取第一条结果。
func (q *Query[T]) First(ctx context.Context) (*T, error) {
	var result T
	err := query.First(q.db(ctx), &result)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrRecordNotFound
		}
		return nil, err
	}
	return &result, nil
}

// FirstOrFail gets the first result or returns an error | FirstOrFail 取第一条结果，取不到时返回错误。
func (q *Query[T]) FirstOrFail(ctx context.Context) (*T, error) {
	result, err := q.First(ctx)
	if err != nil {
		if errors.Is(err, ErrRecordNotFound) {
			return nil, fmt.Errorf("%w: no records found", ErrRecordNotFound)
		}
		return nil, err
	}
	return result, nil
}

// Exists checks if records exist. It fetches a single row instead of counting
// all matching rows.
// Exists 检查记录是否存在。只取一行，不数全部匹配行。
func (q *Query[T]) Exists(ctx context.Context) (bool, error) {
	return query.Exists[T](q.db(ctx))
}

// DoesNotExist checks if no records exist | DoesNotExist 检查是否没有记录。
func (q *Query[T]) DoesNotExist(ctx context.Context) (bool, error) {
	exists, err := q.Exists(ctx)
	return !exists, err
}

// Count counts matching records | Count 统计匹配的记录条数。
func (q *Query[T]) Count(ctx context.Context) (int64, error) {
	return query.Count[T](q.db(ctx), false)
}

// Pluck extracts values from a column | Pluck 取单列的值。
func (q *Query[T]) Pluck(ctx context.Context, field string) ([]any, error) {
	var results []any
	err := q.pluck(ctx, field, &results)
	return results, err
}

func (q *Query[T]) pluck(ctx context.Context, field string, dest any) error {
	return query.Pluck(q.db(ctx).Model(q.repo.newModel()), field, dest)
}

// Delete deletes matching records | Delete 删除匹配的记录。
func (q *Query[T]) Delete(ctx context.Context) error {
	return q.db(ctx).Model(q.repo.newModel()).Delete(query.LimitWrite(nil)).Error
}

// Update updates matching records | Update 更新匹配的记录。
func (q *Query[T]) Update(ctx context.Context, data map[string]any) error {
	return mapDuplicateErr(q.db(ctx).Model(q.repo.newModel()).Updates(query.LimitWrite(data)).Error)
}

// Paginate creates a paginated result | Paginate 创建一个分页结果。
func (q *Query[T]) Paginate(pageNumber, perPage int) *PaginatedResult[T] {
	return &PaginatedResult[T]{
		query:  q,
		params: page.Params{Page: pageNumber, Size: perPage},
	}
}

// PaginatedResult holds a query and its page parameters until Execute.
type PaginatedResult[T any] struct {
	query  *Query[T]
	params page.Params
}

// Execute executes the paginated query | Execute 执行分页查询。
func (p *PaginatedResult[T]) Execute(ctx context.Context) (*PaginationMeta, []T, error) {
	total, err := query.Count[T](p.query.db(ctx), true)
	if err != nil {
		return nil, nil, err
	}

	meta := page.NewMeta(p.params, total)
	if total == 0 {
		return &meta, make([]T, 0), nil
	}

	results := make([]T, 0)
	pagination := p.params.Pagination()
	pageRows := query.AfterScopes(func(stmt *gorm.Statement) {
		stmt.Dest = &results
		query.Window{Limit: &pagination.Limit, Offset: &pagination.Offset}.Apply(stmt)
	})
	if err := p.query.db(ctx).Find(pageRows).Error; err != nil {
		return nil, nil, err
	}

	return &meta, results, nil
}
