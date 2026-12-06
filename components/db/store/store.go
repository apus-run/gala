// Package store provides a generic data store implementation | Package store 提供通用的数据存取实现。
package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/internal/query"
	"github.com/apus-run/gala/components/db/page"
	"github.com/apus-run/gala/components/db/where"
)

// ErrInvalidColumn is returned when the column name is not a valid identifier | ErrInvalidColumn 表示列名不是合法的标识符。
var ErrInvalidColumn = errors.New("store: invalid column name")

// ErrMultipleRows is returned by [Store.Sole] when at least two rows match.
var ErrMultipleRows = errors.New("store: multiple rows match")

// ErrRawPagination is returned when a session, scope or query callback supplies raw SQL to ListSimple.
var ErrRawPagination = errors.New("store: ListSimple cannot paginate raw SQL")

// validColumn matches `name` or `table.name` | validColumn 匹配 `name` 或 `table.name`。
var validColumn = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)?$`)

// Store represents a generic data store.
//
// Under a ctx passed in by db.Provider.TX, Store automatically lands on that
// transaction.
// Store 表示一个通用的数据存取器。
//
// Store 在 db.Provider.TX 传入的 ctx 下自动落在该事务上。
type Store[T any] struct {
	storage db.Provider
}

// NewStore creates a new instance of Store with the provided db.Provider | NewStore 用给定的 db.Provider 创建一个新的 Store 实例。
func NewStore[T any](storage db.Provider) *Store[T] {
	return &Store[T]{
		storage: storage,
	}
}

// db retrieves the database session and applies the provided where conditions | db 取数据库会话并应用传入的 where 条件。
func (s *Store[T]) db(ctx context.Context, wheres ...where.Where) *gorm.DB {
	session := s.storage.DB(ctx)
	for _, whr := range wheres {
		if whr != nil {
			session = whr.Where(session)
		}
	}
	return session
}

// Create inserts a new object into the database | Create 往数据库插入一个新对象。
func (s *Store[T]) Create(ctx context.Context, obj *T) error {
	if err := s.db(ctx).Create(obj).Error; err != nil {
		return err
	}
	return nil
}

// CreateBatch inserts rows in batches of 100 and writes generated IDs back to rows.
// With default transactions enabled, a multi-batch insert commits on the model's writer.
// CreateBatch 每 100 行分批插入。默认事务配置下，所有批次一起提交或回滚。
func (s *Store[T]) CreateBatch(ctx context.Context, rows []T) error {
	return query.CreateBatch(ctx, s.storage, s.db(ctx), rows)
}

func modelStatement(session *gorm.DB, model any) (*gorm.Statement, error) {
	stmt := &gorm.Statement{DB: session}
	return stmt, stmt.Parse(model)
}

// Update writes all fields of one existing row, including zero-valued fields.
// Every primary key component must be set, or Update returns gorm.ErrPrimaryKeyRequired.
// An unchanged row succeeds. A missing row returns gorm.ErrRecordNotFound.
// Include tenant or ownership conditions in the write when they extend beyond the primary key.
// Update 按完整主键更新一行，普通字段的零值也会写入。主键各分量均须非零。
// 原值更新成功，目标行不存在时返回 gorm.ErrRecordNotFound。
// 租户或归属约束超出主键范围时，应在更新语句中显式带上相应条件。
func (s *Store[T]) Update(ctx context.Context, obj *T) error {
	session := s.db(ctx)
	record := reflect.ValueOf(obj)
	for record.Kind() == reflect.Pointer || record.Kind() == reflect.Interface {
		record = record.Elem()
	}
	if record.Kind() != reflect.Struct {
		return gorm.ErrInvalidValue
	}
	stmt, err := modelStatement(session, obj)
	if err != nil {
		return err
	}
	fields := stmt.Schema.PrimaryFields
	if len(fields) == 0 {
		return gorm.ErrPrimaryKeyRequired
	}
	key := make([]clause.Expression, 0, len(fields))
	for _, field := range fields {
		value, zero := field.ValueOf(ctx, record)
		if zero {
			return fmt.Errorf("store: %s: %w", field.DBName, gorm.ErrPrimaryKeyRequired)
		}
		key = append(key, clause.Eq{Column: clause.Column{Table: clause.CurrentTable, Name: field.DBName}, Value: value})
	}

	return query.WriteTransaction(ctx, s.storage, session, stmt, func(tx *gorm.DB) error {
		row := query.WithKey(tx.Model(obj), key...).Session(&gorm.Session{})
		res := row.Select("*").Updates(query.AfterScopes(func(stmt *gorm.Statement) {
			query.LimitWrite(obj)(stmt)
			// A scope may have supplied a different Model. Association and
			// update hooks must receive the object whose key Store validated.
			stmt.Model = obj
		}))
		if res.Error != nil || res.RowsAffected > 0 {
			return res.Error
		}
		// MySQL can report zero for an unchanged row. Decide before committing associations.
		exists, err := query.KeyExists[T](row)
		if err != nil {
			return err
		}
		if !exists {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
}

// UpdateFields updates the matching rows with the supplied fields, including zero values.
// An empty map issues no update. No matching rows is a success. GORM's global-update guard applies.
// UpdateFields 按条件更新指定字段，可显式写入零值。空字段集跳过写入。
func (s *Store[T]) UpdateFields(ctx context.Context, opts *where.Options, fields map[string]any) error {
	session := s.db(ctx, opts)
	if len(fields) == 0 {
		return session.Error
	}
	return session.Model(new(T)).Updates(query.AfterScopes(func(stmt *gorm.Statement) {
		opts.ApplyPagination(stmt.DB)
		query.LimitWrite(fields)(stmt)
	})).Error
}

// Patch pairs a model's single primary key with the struct values to update.
// GORM skips zero-valued struct fields by default. Use [Store.UpdateFields]
// to explicitly write a zero value.
type Patch[T any] struct {
	ID     any
	Values T
}

// PatchBatchByID applies patches in order in one transaction. A missing row
// returns gorm.ErrRecordNotFound and rolls back the batch. Inside an existing
// transaction the batch gets a savepoint. An empty batch succeeds.
// PatchBatchByID 按单列主键逐条更新，任一项失败则撤销整批。空批次直接返回成功。
func (s *Store[T]) PatchBatchByID(ctx context.Context, patches []Patch[T]) error {
	if len(patches) == 0 {
		return nil
	}
	return query.WriteBatch(ctx, s.storage, s.db(ctx), new(T), func(tx *gorm.DB) error {
		for i := range patches {
			patch := &patches[i]
			row := query.ByID(tx, new(T), gorm.ErrPrimaryKeyRequired, patch.ID)
			if err := query.PatchExisting(row, &patch.Values, gorm.ErrRecordNotFound); err != nil {
				return err
			}
		}
		return nil
	})
}

// Delete removes objects from the database based on the provided where options | Delete 按传入的 where 条件从数据库删除对象。
func (s *Store[T]) Delete(ctx context.Context, opts *where.Options) error {
	err := s.db(ctx, opts).Model(new(T)).Delete(query.AfterScopes(func(stmt *gorm.Statement) {
		opts.ApplyPagination(stmt.DB)
		query.LimitWrite(nil)(stmt)
	})).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return nil
}

// Get retrieves a single object from the database based on the provided where options.
// On a miss it returns gorm.ErrRecordNotFound; the caller checks with errors.Is.
//
// A nil opts means no conditions at all and returns the first row of the table.
// In multi-tenant scenarios you must pass where.T(ctx), or your own ownership
// condition; when building opts from a request, check first that it is not nil.
// Get 按传入的 where 条件从数据库取单个对象。
// 未命中时返回 gorm.ErrRecordNotFound，调用方用 errors.Is 判断。
//
// opts 为 nil 表示不加任何条件，返回表里的第一行。多租户场景下必须传 where.T(ctx)，
// 或自己的归属条件；从请求构造 opts 时先检查它不是 nil。
func (s *Store[T]) Get(ctx context.Context, opts *where.Options) (*T, error) {
	var obj T
	if err := query.First(s.db(ctx, opts), &obj); err != nil {
		return nil, err
	}
	return &obj, nil
}

// Sole returns the only matching row. It returns nil with [gorm.ErrRecordNotFound]
// for zero matches or [ErrMultipleRows] for two or more. It checks a GORM model
// query with a two-row limit, ignoring list pagination. Raw SQL supplied by a
// scope or query callback returns [errors.ErrUnsupported] before execution.
// Register [ListSimplePlugin] with GORM at startup to enable this method.
// Sole 按筛选条件查找唯一一行，忽略列表的 Limit 和 Offset。
func (s *Store[T]) Sole(ctx context.Context, opts *where.Options) (*T, error) {
	rows := make([]*T, 0, 2)
	built := false
	err := s.db(ctx, opts).Model(new(T)).Find(query.AfterScopes(func(stmt *gorm.Statement) {
		stmt.Dest = &rows
		if stmt.SQL.Len() != 0 {
			stmt.SQL.Reset()
			stmt.Vars = nil
			stmt.AddError(errors.ErrUnsupported)
			return
		}
		if !queryGuardInstalled(stmt.DB) {
			stmt.AddError(fmt.Errorf("store: install ListSimplePlugin on this GORM handle to use Sole: %w", errors.ErrUnsupported))
			return
		}
		approve := protectModelQuery(stmt, errors.ErrUnsupported)
		query.SetSelectBuilder(stmt, func(clauses []string) {
			query.Window{Limit: new(2), Offset: new(0)}.Apply(stmt)
			stmt.Build(clauses...)
			approve()
			built = true
		})
	})).Error
	if err != nil {
		return nil, err
	}
	if !built { // A query callback supplied its own SQL.
		return nil, errors.ErrUnsupported
	}
	switch len(rows) {
	case 0:
		return nil, gorm.ErrRecordNotFound
	case 1:
		return rows[0], nil
	default:
		return nil, ErrMultipleRows
	}
}

// List retrieves a list of objects from the database based on the provided where options.
//
// The count query and the page query are built separately from the same Options.
// where.Options.Where does not mutate its receiver, so filters and pagination are
// applied once per query. The default order is descending by each primary key
// column in declaration order. Models without a primary key can supply Orders.
//
// When no size is given (opts is nil or Limit<=0), only page.DefaultSize rows are
// fetched to avoid reading the whole table into memory at once; the returned
// count is still the total number of matches. Ask for more with where.P or
// where.L explicitly.
// List 按传入的 where 条件从数据库取一组对象。
//
// 计数查询与取页查询从同一份 Options 分别构造。where.Options.Where 不会改动接收者，
// 因此过滤与分页在每条查询里各应用一次。默认按主键各列的声明顺序降序排列。
// 无主键模型需要稳定分页时，可通过 Orders 指定顺序。
//
// 没有指定条数（opts 为 nil 或 Limit<=0）时只取 page.DefaultSize 条，避免一次把整张表
// 读进内存；返回的 count 仍是全量匹配数。需要更多时用 where.P 或 where.L 显式指定。
func (s *Store[T]) List(ctx context.Context, opts *where.Options) (count int64, rets []*T, err error) {
	if count, err = s.Count(ctx, opts); err != nil {
		return 0, nil, err
	}
	if count == 0 {
		return 0, []*T{}, nil
	}

	rets, err = s.listRows(ctx, opts, nil)
	if err != nil {
		return 0, nil, err
	}
	return count, rets, nil
}

// ListSimple reads one page with the filters and ordering of [Store.List].
// Register [ListSimplePlugin] with GORM at startup to enable this method.
// It reads up to one extra row to set HasMore, with a page size capped at [page.MaxLimit].
// A query callback that caps a full page can require a separate one-row read.
// The second read uses the first query's filters, order and database pool or transaction.
// Raw SQL supplied by a session, scope or callback returns [ErrRawPagination] before execution.
// ListSimple 复用 List 的筛选与排序，免去总数查询。每页最多 100 条，多取一行判断是否还有下一页。
func (s *Store[T]) ListSimple(ctx context.Context, opts *where.Options) (page.SimplePage[*T], error) {
	var window page.Pagination
	var probe pageProbe
	var built bool
	rows, err := s.listRows(ctx, opts, func(stmt *gorm.Statement, requested page.Pagination) {
		size := min(requested.Limit, page.MaxLimit)
		fetch := size
		if size > 0 {
			fetch++
		}
		query.Window{Limit: new(fetch)}.Apply(stmt)
		buildPageSelect(stmt, func(clauses []string) {
			final, _ := stmt.Clauses["LIMIT"].Expression.(clause.Limit)
			if final.Limit != nil && *final.Limit >= 0 {
				fetch = min(fetch, *final.Limit)
			}
			window = page.Pagination{Offset: max(0, final.Offset), Limit: min(size, fetch)}
			query.Window{Limit: &fetch}.Apply(stmt)
			if fetch > 0 && fetch <= size {
				i := slices.Index(clauses, "LIMIT")
				if i < 0 {
					stmt.AddError(errors.New("store: ListSimple requires a LIMIT clause"))
					return
				}
				// Build filters, joins, grouping and ordering once. The snapshot
				// includes their bound values and the pool selected by the resolver.
				stmt.Build(clauses[:i]...)
				stmt.WriteByte(' ')
				probe.stmt = stmt.DB.Session(&gorm.Session{Initialized: true}).Statement
				clauses = clauses[i:]
				probe.tail = clauses
			}
			stmt.Build(clauses...)
			built = true
		})
	})
	if err != nil {
		return page.SimplePage[*T]{}, err
	}
	if !built {
		return page.SimplePage[*T]{}, errors.New("store: ListSimple requires a GORM-built SELECT")
	}
	result := page.NewSimplePage(rows, window)
	if probe.stmt != nil && len(rows) == window.Limit {
		if window.Offset > math.MaxInt-window.Limit {
			return page.SimplePage[*T]{}, errors.New("store: ListSimple probe offset overflows int")
		}
		var next []*T
		if err := probe.find(&next, window.Offset+window.Limit); err != nil {
			return page.SimplePage[*T]{}, err
		}
		result.HasMore = len(next) != 0
	}
	return result, nil
}

type pageProbe struct {
	stmt *gorm.Statement
	tail []string
}

func (p pageProbe) find(dest any, offset int) error {
	window := query.Window{Limit: new(1), Offset: &offset}
	window.Apply(p.stmt)
	p.stmt.Build(p.tail...)
	if p.stmt.Error != nil {
		return p.stmt.Error
	}

	// Run the probe's normal GORM callbacks and hooks. Only the frozen
	// statement can reach the database, on the primary query's transaction or pool.
	q := p.stmt.DB.Session(&gorm.Session{Initialized: true})
	q.Statement.SQL.Reset()
	q.Statement.Vars = nil
	built := false
	err := q.Find(query.AfterScopes(func(stmt *gorm.Statement) {
		stmt.Dest = dest
		window.Apply(stmt)
		buildPageSelect(stmt, func(_ []string) {
			final, _ := stmt.Clauses["LIMIT"].Expression.(clause.Limit)
			if final.Offset != offset || (final.Limit != nil && *final.Limit == 0) {
				stmt.AddError(errors.New("store: ListSimple query callback prevents reading the next row"))
				return
			}
			stmt.ConnPool = p.stmt.ConnPool
			stmt.SQL.WriteString(p.stmt.SQL.String())
			stmt.Vars = p.stmt.Vars
			built = true
		})
	})).Error
	if err == nil && !built {
		return errors.New("store: ListSimple requires a GORM-built SELECT")
	}
	return err
}

func (s *Store[T]) listRows(ctx context.Context, opts *where.Options, prepare func(*gorm.Statement, page.Pagination)) ([]*T, error) {
	var rows []*T
	q := s.db(ctx, opts).Model(new(T))
	pageRows := query.AfterScopes(func(stmt *gorm.Statement) {
		stmt.Dest = &rows
		if prepare != nil && stmt.SQL.Len() > 0 {
			stmt.SQL.Reset()
			stmt.Vars = nil
			stmt.AddError(ErrRawPagination)
			return
		}
		if stmt.Clauses["ORDER BY"].Expression == nil && query.CanOrderByPrimaryKey(stmt) {
			if err := stmt.Parse(stmt.Model); err != nil {
				stmt.AddError(err)
				return
			}
			for _, field := range stmt.Schema.PrimaryFields {
				stmt.DB.Order(clause.OrderByColumn{Column: clause.Column{Table: clause.CurrentTable, Name: field.DBName}, Desc: true})
			}
		}
		opts.ApplyPagination(stmt.DB)
		window, _ := stmt.Clauses["LIMIT"].Expression.(clause.Limit)
		p := page.Pagination{Offset: max(0, window.Offset), Limit: page.DefaultSize}
		switch {
		case opts != nil && opts.Limit > 0:
			p.Limit = opts.Limit
		case (opts == nil || opts.Limit != 0) && window.Limit != nil && *window.Limit >= 0:
			p.Limit = min(p.Limit, *window.Limit)
		}

		if prepare != nil {
			prepare(stmt, p)
		} else {
			stmt.DB.Limit(p.Limit)
		}
	})
	err := q.Find(pageRows).Error
	return rows, err
}

// Count returns the number of objects in the database that match the provided where options.
// Pagination in opts is ignored: like List it returns the total number of
// matches, not the row count after LIMIT/OFFSET.
// Count 返回数据库中匹配传入 where 条件的对象数。
// opts 里的分页被忽略：和 List 一样返回全量匹配数，而不是 LIMIT/OFFSET 之后的行数。
func (s *Store[T]) Count(ctx context.Context, opts *where.Options) (int64, error) {
	return query.Count[*T](s.db(ctx, opts).Model(new(T)), true)
}

// Exists reports whether the filtered query window contains at least one row.
// It returns (false, nil) for an empty result and (false, err) on query failure.
// Explicit pagination takes precedence over the session's scopes. If a session
// or scope supplies a raw SELECT, additional query clauses return [errors.ErrUnsupported].
// Exists 判断筛选和分页后的结果中是否至少有一行。显式分页优先于会话 scope。
// 已构建的 Raw 查询带有额外筛选或分页条件时，返回 [errors.ErrUnsupported]。
func (s *Store[T]) Exists(ctx context.Context, opts *where.Options) (exists bool, err error) {
	// GORM's statement modifier has no error return. A scope ending in Debug
	// can leave stmt.DB pointing at an earlier handle, so abort Find before
	// its query callbacks and recover only this call's rejection.
	var rejected error
	defer func() {
		if rejected != nil {
			if p := recover(); p != rejected {
				panic(p)
			}
			exists, err = false, rejected
		}
	}()
	exists, err = query.Exists[*T](s.db(ctx, opts).Model(new(T)), func(stmt *gorm.Statement) {
		// WithContext can make Offset and Limit return a new statement.
		paged := opts.ApplyPagination(stmt.DB)
		if window, ok := paged.Statement.Clauses["LIMIT"]; ok {
			stmt.Clauses["LIMIT"] = window
		}
		if stmt.SQL.Len() != 0 && len(stmt.Clauses) != 0 {
			rejected = fmt.Errorf("store: cannot apply query clauses to raw SQL in Exists: %w", errors.ErrUnsupported)
			panic(rejected)
		}
	})
	return err == nil && exists, err
}

// Pluck retrieves a list of values for a specific column from the database based on the provided where options.
//
// column must be a single identifier, optionally prefixed by its table name.
// Pluck 按传入的 where 条件从数据库取某一列的值列表。
//
// column 必须是单个列名，可以带表名前缀。
func (s *Store[T]) Pluck(ctx context.Context, column string, opts *where.Options) (rets []any, err error) {
	return s.PluckAs[any](ctx, column, opts)
}

// PluckAs reads a single column into []V using the filters and ordering in opts.
// It accepts the same column names as [Store.Pluck]. V must be able to receive the column's values.
// PluckAs 按 opts 指定的条件和排序读取单列，直接扫描为 []V。
func (s *Store[T]) PluckAs[V any](ctx context.Context, column string, opts *where.Options) ([]V, error) {
	if !validColumn.MatchString(column) {
		return nil, ErrInvalidColumn
	}
	var values []V
	if err := query.Pluck(s.db(ctx, opts).Model(new(T)), column, &values); err != nil {
		return nil, err
	}
	return values, nil
}

// Value reads one column from the first matching row in query order.
// It accepts the same column names as [Store.PluckAs]. On error it returns
// the zero value of V. An empty result returns [gorm.ErrRecordNotFound].
// Value 按查询顺序读取首条匹配记录的指定列。出错时返回 V 的零值，未命中时返回 gorm.ErrRecordNotFound。
func (s *Store[T]) Value[V any](ctx context.Context, column string, opts *where.Options) (V, error) {
	var zero V
	if !validColumn.MatchString(column) {
		return zero, ErrInvalidColumn
	}
	// GORM's collection scan supports named scalar types such as type RunID string.
	var row [1]V
	if err := query.PluckFirst(s.db(ctx, opts).Model(new(T)), column, &row); err != nil {
		return zero, err
	}
	return row[0], nil
}
