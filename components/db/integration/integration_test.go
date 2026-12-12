// Package integration 在真实 MySQL / PostgreSQL 上验证 db 组件的行为。
//
// 启动数据库见 docker-compose.yml。未设置 DSN 环境变量时对应用例整体 skip，
// 所以没有 docker 的环境里 go test 仍然是绿的。
package integration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/plugin/dbresolver"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/page"
	"github.com/apus-run/gala/components/db/registry"
	"github.com/apus-run/gala/components/db/repo"
	"github.com/apus-run/gala/components/db/store"
	"github.com/apus-run/gala/components/db/where"
)

type backend struct {
	name   string
	envDSN string
	open   func(dsn string) gorm.Dialector
}

var backends = []backend{
	{"mysql", "GALA_DB_MYSQL_DSN", func(dsn string) gorm.Dialector { return mysql.Open(dsn) }},
	{"postgres", "GALA_DB_POSTGRES_DSN", func(dsn string) gorm.Dialector { return postgres.Open(dsn) }},
}

// Account 同时覆盖唯一键、外键、软删、乐观更新所需的列类型。
type Account struct {
	ID        uint   `gorm:"primaryKey"`
	Name      string `gorm:"size:64;uniqueIndex"`
	Balance   int
	DeletedAt gorm.DeletedAt `gorm:"index"`
}

type Entry struct {
	ID        uint `gorm:"primaryKey"`
	AccountID uint `gorm:"index"`
	Amount    int
	Account   Account `gorm:"foreignKey:AccountID"`
}

// forEach 对每个已配置的数据库各跑一遍子测试，每个子测试拿到干净的表。
func forEach(t *testing.T, fn func(t *testing.T, p db.Provider, b backend)) {
	t.Helper()
	ran := 0
	for _, b := range backends {
		dsn := os.Getenv(b.envDSN)
		if dsn == "" {
			t.Run(b.name, func(t *testing.T) { t.Skipf("set %s to run", b.envDSN) })
			continue
		}
		ran++
		t.Run(b.name, func(t *testing.T) {
			p, err := db.NewDB(b.open(dsn))
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.Close() })

			g := p.DB(context.Background())
			require.NoError(t, g.Migrator().DropTable(&Entry{}, &Account{}))
			models := registry.NewRegistry()
			models.Register(&Account{})
			models.Register(&Entry{})
			require.NoError(t, models.Migrate(g))
			fn(t, p, b)
		})
	}
	_ = ran
}

func mustRepository[T any](t *testing.T, p db.Provider) *repo.Repository[T] {
	t.Helper()
	r, err := repo.New[T](p)
	require.NoError(t, err)
	return r
}

func names(t *testing.T, p db.Provider) []string {
	t.Helper()
	var out []string
	require.NoError(t, p.DB(context.Background()).Model(&Account{}).Order("name").Pluck("name", &out).Error)
	return out
}

// 错误翻译：唯一键、外键冲突在两种数据库上都变成 gorm 统一错误。
func TestTranslateError(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := context.Background()
		require.NoError(t, p.DB(ctx).Create(&Account{Name: "dup"}).Error)

		err := p.DB(ctx).Create(&Account{Name: "dup"}).Error
		require.ErrorIs(t, err, gorm.ErrDuplicatedKey)

		err = p.DB(ctx).Create(&Entry{AccountID: 99999, Amount: 1}).Error
		require.ErrorIs(t, err, gorm.ErrForeignKeyViolated)

		var acc Account
		require.NoError(t, p.DB(ctx).First(&acc, "name = ?", "dup").Error)
		require.NoError(t, p.DB(ctx).Create(&Entry{AccountID: acc.ID, Amount: 1}).Error)
		err = p.DB(ctx).Unscoped().Delete(&acc).Error
		require.ErrorIs(t, err, gorm.ErrForeignKeyViolated, "删除被引用的行应触发外键错误")
	})
}

// 事务：回滚、提交、嵌套 savepoint（内层失败只回滚内层）、多层嵌套。
func TestTXRollbackCommitSavepoint(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := context.Background()
		boom := errors.New("boom")

		err := p.TX(ctx, func(ctx context.Context) error {
			require.NoError(t, p.DB(ctx).Create(&Account{Name: "rolled-back"}).Error)
			return boom
		})
		require.ErrorIs(t, err, boom)
		require.Empty(t, names(t, p))

		require.NoError(t, p.TX(ctx, func(ctx context.Context) error {
			return p.DB(ctx).Create(&Account{Name: "committed"}).Error
		}))
		require.Equal(t, []string{"committed"}, names(t, p))

		require.NoError(t, p.TX(ctx, func(ctx context.Context) error {
			require.NoError(t, p.DB(ctx).Create(&Account{Name: "outer"}).Error)

			inner := p.TX(ctx, func(ctx context.Context) error {
				require.NoError(t, p.DB(ctx).Create(&Account{Name: "inner"}).Error)
				return boom
			})
			require.ErrorIs(t, inner, boom)

			return p.TX(ctx, func(ctx context.Context) error { // 第二个同级 savepoint 仍可用
				return p.DB(ctx).Create(&Account{Name: "inner2"}).Error
			})
		}))
		require.Equal(t, []string{"committed", "inner2", "outer"}, names(t, p))

		// 三层嵌套：最内层失败，只回滚最内层；中间层的失败吞掉后外层照常提交。
		require.NoError(t, p.TX(ctx, func(ctx context.Context) error {
			_ = p.TX(ctx, func(ctx context.Context) error {
				require.NoError(t, p.DB(ctx).Create(&Account{Name: "mid"}).Error)
				_ = p.TX(ctx, func(ctx context.Context) error {
					require.NoError(t, p.DB(ctx).Create(&Account{Name: "deep"}).Error)
					return boom
				})
				return nil
			})
			return nil
		}))
		require.Contains(t, names(t, p), "mid")
		require.NotContains(t, names(t, p), "deep")
	})
}

func TestWithMasterReadsAfterCommit(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		root, ok := db.Unwrap(p)
		require.True(t, ok)
		writer, err := root.DB()
		require.NoError(t, err)
		// Two independent pools target the same test database; assert which one ran the SELECT.
		require.NoError(t, root.Use(dbresolver.Register(dbresolver.Config{
			Replicas: []gorm.Dialector{b.open(os.Getenv(b.envDSN))},
		})))
		reader, err := root.Clauses(dbresolver.Read).DB()
		require.NoError(t, err)
		require.NotSame(t, writer, reader)
		t.Cleanup(func() { _ = reader.Close() })

		ctx := t.Context()
		account := Account{Name: "committed"}
		require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
			return store.NewStore[Account](p).Create(txCtx, &account)
		}, db.WithMaster()))
		check := func(pool *sql.DB, opts ...db.Option) {
			t.Helper()
			var got Account
			q := p.DB(ctx, opts...).First(&got, account.ID)
			require.NoError(t, q.Error)
			require.Same(t, pool, q.Statement.ConnPool)
			require.Equal(t, account, got)
		}
		check(reader)
		check(writer, db.WithMaster())
		check(reader)
	})
}

// 唯一键冲突发生在事务内。Postgres 里出错的语句会让整个事务 aborted，
// 只有回滚到 savepoint 才能继续；MySQL 则不受影响。TX 嵌套时必须在两边都能恢复。
func TestTXConflictInsideNestedSavepoint(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := context.Background()
		require.NoError(t, p.DB(ctx).Create(&Account{Name: "taken"}).Error)

		err := p.TX(ctx, func(ctx context.Context) error {
			require.NoError(t, p.DB(ctx).Create(&Account{Name: "before"}).Error)

			conflict := p.TX(ctx, func(ctx context.Context) error {
				return p.DB(ctx).Create(&Account{Name: "taken"}).Error
			})
			require.ErrorIs(t, conflict, gorm.ErrDuplicatedKey)

			return p.DB(ctx).Create(&Account{Name: "after"}).Error // 外层事务必须仍然可用
		})
		require.NoError(t, err)
		require.Equal(t, []string{"after", "before", "taken"}, names(t, p))
	})
}

// panic 会回滚事务并继续向外抛。
func TestTXPanicRollsBack(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := context.Background()
		require.Panics(t, func() {
			_ = p.TX(ctx, func(ctx context.Context) error {
				_ = p.DB(ctx).Create(&Account{Name: "panicked"}).Error
				panic("oops")
			})
		})
		require.Empty(t, names(t, p))

		// 连接没有泄漏：回滚后还能正常使用。
		require.NoError(t, p.DB(ctx).Create(&Account{Name: "ok"}).Error)
	})
}

// 行锁：两个事务对同一行先 SELECT ... FOR UPDATE 再读改写，不会丢更新。
func TestSelectForUpdateSerializes(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := context.Background()
		acc := &Account{Name: "counter", Balance: 0}
		require.NoError(t, p.DB(ctx).Create(acc).Error)

		const workers, rounds = 8, 10
		var wg sync.WaitGroup
		var failed atomic.Int32
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range rounds {
					err := p.TX(ctx, func(ctx context.Context) error {
						var cur Account
						if err := p.DB(ctx, db.WithSelectForUpdate()).First(&cur, acc.ID).Error; err != nil {
							return err
						}
						return p.DB(ctx).Model(&cur).Update("balance", cur.Balance+1).Error
					})
					if err != nil {
						failed.Add(1)
					}
				}
			}()
		}
		wg.Wait()

		require.Zero(t, failed.Load())
		var got Account
		require.NoError(t, p.DB(ctx).First(&got, acc.ID).Error)
		require.Equal(t, workers*rounds, got.Balance, "有 FOR UPDATE 就不会丢更新")
	})
}

// 没有锁时，同样的读改写会丢更新：证明上面的断言不是巧合通过。
func TestWithoutLockLosesUpdates(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := context.Background()
		acc := &Account{Name: "racy"}
		require.NoError(t, p.DB(ctx).Create(acc).Error)

		const workers, rounds = 8, 10
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range rounds {
					_ = p.TX(ctx, func(ctx context.Context) error {
						var cur Account
						if err := p.DB(ctx).First(&cur, acc.ID).Error; err != nil {
							return err
						}
						time.Sleep(time.Millisecond)
						return p.DB(ctx).Model(&cur).Update("balance", cur.Balance+1).Error
					})
				}
			}()
		}
		wg.Wait()

		var got Account
		require.NoError(t, p.DB(ctx).First(&got, acc.ID).Error)
		require.Less(t, got.Balance, workers*rounds, "无锁读改写应该丢更新")
	})
}

// 软删：默认不可见，WithDeleted 可见；唯一键在软删后仍被占用。
func TestSoftDeleteAndWithDeleted(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := context.Background()
		acc := &Account{Name: "ghost"}
		require.NoError(t, p.DB(ctx).Create(acc).Error)
		require.NoError(t, p.DB(ctx).Delete(acc).Error)

		var visible, all int64
		require.NoError(t, p.DB(ctx).Model(&Account{}).Count(&visible).Error)
		require.NoError(t, p.DB(ctx, db.WithDeleted()).Model(&Account{}).Count(&all).Error)
		require.EqualValues(t, 0, visible)
		require.EqualValues(t, 1, all)

		err := p.DB(ctx).Create(&Account{Name: "ghost"}).Error
		require.ErrorIs(t, err, gorm.ErrDuplicatedKey)
	})
}

// store + where + page 在真实数据库上端到端：过滤、白名单排序、分页、LIKE 转义、事务。
func TestStoreListEndToEnd(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := context.Background()
		s := store.NewStore[Account](p)
		for i := range 25 {
			require.NoError(t, s.Create(ctx, &Account{Name: fmt.Sprintf("user-%02d", i), Balance: i}))
		}
		require.NoError(t, s.Create(ctx, &Account{Name: "100%_sure", Balance: 1000}))

		sortable := where.Sortable{"name": "name", "balance": "balance"}
		cols, err := sortable.Parse("-balance")
		require.NoError(t, err)

		params := page.Params{Page: 2, Size: 10}
		total, rows, err := s.List(ctx, where.P(params.Page, params.Size).S(cols...))
		require.NoError(t, err)
		require.EqualValues(t, 26, total)
		require.Len(t, rows, 10)
		require.Equal(t, 15, rows[0].Balance) // 第 1 页：1000, 24..16；第 2 页从 15 开始
		require.Equal(t, 6, rows[9].Balance)

		meta := page.NewMeta(params, total)
		require.Equal(t, 3, meta.TotalPages)
		require.True(t, meta.HasNext)
		require.True(t, meta.HasPrev)

		_, err = sortable.Parse("name;drop table accounts")
		require.ErrorIs(t, err, where.ErrInvalidSort)

		n, err := s.Count(ctx, where.F("balance", 7))
		require.NoError(t, err)
		require.EqualValues(t, 1, n)

		_, err = s.Get(ctx, where.F("name", "nobody"))
		require.ErrorIs(t, err, gorm.ErrRecordNotFound)

		err = p.TX(ctx, func(ctx context.Context) error {
			require.NoError(t, s.Create(ctx, &Account{Name: "in-tx"}))
			return errors.New("abort")
		})
		require.Error(t, err)
		_, err = s.Get(ctx, where.F("name", "in-tx"))
		require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	})
}

func TestStoreListSimpleEndToEnd(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, _ backend) {
		ctx := t.Context()
		s := store.NewStore[Account](p)
		_, err := s.ListSimple(ctx, nil)
		require.ErrorIs(t, err, store.ErrListSimplePluginRequired)
		require.NoError(t, p.DB(ctx).Use(store.ListSimplePlugin{}))
		const size = page.MaxLimit
		accounts := make([]Account, size+1)
		for i := range accounts {
			accounts[i].Name = fmt.Sprintf("user-%03d", i)
		}
		require.NoError(t, s.CreateBatch(ctx, accounts))

		first, err := s.ListSimple(ctx, where.P(1, size))
		require.NoError(t, err)
		require.Len(t, first.Items, size)
		require.True(t, first.HasMore)
		require.Equal(t, accounts[1].ID, first.Items[size-1].ID)

		last, err := s.ListSimple(ctx, where.P(2, size))
		require.NoError(t, err)
		require.Len(t, last.Items, 1)
		require.Equal(t, accounts[0].ID, last.Items[0].ID)
		require.False(t, last.HasMore)

		require.NoError(t, p.DB(ctx).Delete(&accounts[0]).Error)
		first, err = s.ListSimple(ctx, where.P(1, size))
		require.NoError(t, err)
		require.Len(t, first.Items, size)
		require.False(t, first.HasMore)
	})
}

type accountWithFindHook Account

func (accountWithFindHook) TableName() string { return "accounts" }

var errProbeAfterFind = errors.New("probe AfterFind failed")

func (a *accountWithFindHook) AfterFind(*gorm.DB) error {
	if a.Name == "probe" {
		return errProbeAfterFind
	}
	return nil
}

func TestStoreListSimpleQueryCallbacks(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, _ backend) {
		ctx := t.Context()
		g := p.DB(ctx)
		require.NoError(t, g.Use(store.ListSimplePlugin{}))
		s := store.NewStore[Account](p)
		rows := []Account{{Name: "first"}, {Name: "second"}, {Name: "probe"}}
		require.NoError(t, s.CreateBatch(ctx, rows))
		byID := clause.OrderByColumn{Column: clause.Column{Name: "id"}}
		opts := where.L(2).S(byID)

		err := p.TX(ctx, func(ctx context.Context) error {
			_, err := s.ListSimple(ctx, opts)
			return err
		}, db.WithTransaction(g.Raw("SELECT * FROM accounts")))
		require.ErrorIs(t, err, store.ErrRawPagination)

		require.NoError(t, g.Callback().Query().Before("gorm:query").Register("test:limit_two", func(q *gorm.DB) {
			q.Limit(2)
		}))
		first, err := s.ListSimple(ctx, opts)
		require.NoError(t, err)
		require.Len(t, first.Items, 2)
		require.True(t, first.HasMore)
		last, err := s.ListSimple(ctx, where.O(1).L(2).S(byID))
		require.NoError(t, err)
		require.Len(t, last.Items, 2)
		require.False(t, last.HasMore)

		hooked := store.NewStore[accountWithFindHook](p)
		total, items, err := hooked.List(ctx, opts)
		require.NoError(t, err)
		require.EqualValues(t, 3, total)
		require.Len(t, items, 2)
		_, err = hooked.ListSimple(ctx, opts)
		require.ErrorIs(t, err, errProbeAfterFind)

		require.NoError(t, g.Callback().Query().Before("test:limit_two").Register("test:raw_probe", func(q *gorm.DB) {
			if w, ok := q.Statement.Clauses["LIMIT"].Expression.(clause.Limit); ok && w.Limit != nil && *w.Limit == 1 {
				q.Raw("SELECT * FROM accounts ORDER BY id")
			}
		}))
		_, err = hooked.ListSimple(ctx, opts)
		require.ErrorIs(t, err, store.ErrRawPagination)
	})
}

func TestStoreListSimpleProbeKeepsTransactionAndSelection(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, _ backend) {
		ctx := t.Context()
		s := store.NewStore[Account](p)
		require.NoError(t, s.CreateBatch(ctx, []Account{{Name: "hidden"}, {Name: "b", Balance: 1}, {Name: "a", Balance: 1}}))
		g := p.DB(ctx)
		require.NoError(t, g.Use(store.ListSimplePlugin{}))
		require.NoError(t, g.Callback().Query().Before("gorm:query").Register("test:list_scope", func(q *gorm.DB) {
			w, _ := q.Statement.Clauses["LIMIT"].Expression.(clause.Limit)
			if q.DryRun || w.Limit == nil {
				return
			}
			if *w.Limit == 1 {
				q.Where("balance = ?", 0).Order(clause.OrderByColumn{Column: clause.Column{Name: "id"}, Reorder: true})
				return
			}
			q.Where("balance = ?", 1).Order(clause.OrderByColumn{Column: clause.Column{Name: "name"}, Reorder: true}).Limit(2)
		}))
		var pools []gorm.ConnPool
		var selection []string
		require.NoError(t, g.Callback().Query().After("gorm:query").Register("test:page_reads", func(q *gorm.DB) {
			pools = append(pools, q.Statement.ConnPool)
			query := q.Dialector.Explain(q.Statement.SQL.String(), q.Statement.Vars...)
			prefix, _, _ := strings.Cut(query, " LIMIT ")
			selection = append(selection, prefix)
		}))
		rollback := errors.New("rollback pagination fixture")
		err := p.TX(ctx, func(txCtx context.Context) error {
			tx := p.DB(txCtx).Statement.ConnPool
			for _, extra := range []bool{false, true} {
				if extra {
					require.NoError(t, s.Create(txCtx, &Account{Name: "z", Balance: 1}))
				}
				pools, selection = nil, nil
				got, err := s.ListSimple(txCtx, where.L(2))
				require.NoError(t, err)
				require.Len(t, got.Items, 2)
				require.Equal(t, "a", got.Items[0].Name)
				require.Equal(t, "b", got.Items[1].Name)
				require.Equal(t, extra, got.HasMore)
				require.Len(t, pools, 2)
				require.Same(t, tx, pools[0])
				require.Same(t, tx, pools[1])
				require.Equal(t, selection[0], selection[1])
			}
			return rollback
		})
		require.ErrorIs(t, err, rollback)
	})
}

func TestStoreListSimpleReadCommitted(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, _ backend) {
		ctx := t.Context()
		s := store.NewStore[Account](p)
		require.NoError(t, s.CreateBatch(ctx, []Account{{Name: "b"}, {Name: "c"}}))
		g := p.DB(ctx)
		require.NoError(t, g.Use(store.ListSimplePlugin{}))
		query := g.Callback().Query()
		require.NoError(t, query.Before("gorm:query").Register("test:cap_page", func(q *gorm.DB) {
			q.Limit(2)
		}))
		require.NoError(t, query.After("gorm:query").Register("test:insert_between_reads", func(q *gorm.DB) {
			if q.Error == nil && q.RowsAffected == 2 {
				// Use the outer context so the insert commits on another connection.
				q.AddError(s.Create(ctx, &Account{Name: "a"}))
			}
		}))

		tx := g.Begin(&sql.TxOptions{Isolation: sql.LevelReadCommitted})
		require.NoError(t, tx.Error)
		defer func() { require.NoError(t, tx.Rollback().Error) }()
		err := p.TX(ctx, func(txCtx context.Context) error {
			byName := clause.OrderByColumn{Column: clause.Column{Name: "name"}}
			got, err := s.ListSimple(txCtx, where.L(2).S(byName))
			require.NoError(t, err)
			require.Len(t, got.Items, 2)
			require.Equal(t, "b", got.Items[0].Name)
			require.Equal(t, "c", got.Items[1].Name)
			require.True(t, got.HasMore, "after a commits, OFFSET 2 sees c again")
			return nil
		}, db.WithTransaction(tx))
		require.NoError(t, err)
	})
}

// 两个 Provider（两个连接池）的事务互不串用。MySQL 与 Postgres 各自用同一个库开两个 Provider。
func TestTXIsolatedPerProvider(t *testing.T) {
	forEach(t, func(t *testing.T, a db.Provider, b backend) {
		ctx := context.Background()
		other, err := db.NewDB(b.open(os.Getenv(b.envDSN)))
		require.NoError(t, err)
		t.Cleanup(func() { _ = other.Close() })

		err = a.TX(ctx, func(ctx context.Context) error {
			require.NoError(t, a.DB(ctx).Create(&Account{Name: "via-a"}).Error)
			require.NoError(t, other.DB(ctx).Create(&Account{Name: "via-other"}).Error) // 自己的连接，自动提交
			return errors.New("rollback a")
		})
		require.Error(t, err)
		require.Equal(t, []string{"via-other"}, names(t, a))
	})
}

// 新建 Provider 时调用方传入的 Config 不被覆盖，同时错误翻译仍然开启。
func TestNewDBKeepsCallerConfig(t *testing.T) {
	forEach(t, func(t *testing.T, _ db.Provider, b backend) {
		cfg := &gorm.Config{SkipDefaultTransaction: true, NamingStrategy: nil}
		p, err := db.NewDB(b.open(os.Getenv(b.envDSN)), cfg)
		require.NoError(t, err)
		t.Cleanup(func() { _ = p.Close() })

		g, ok := db.Unwrap(p)
		require.True(t, ok)
		require.True(t, g.Config.SkipDefaultTransaction, "调用方的 Config 被覆盖了")
		require.True(t, g.Config.TranslateError)
	})
}

// Locking 子句生成的 SQL 与「更新为相同值」在两种库上都不报错。
func TestRawSQLClauses(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := context.Background()
		require.NoError(t, p.DB(ctx).Create(&Account{Name: "like-me", Balance: 5}).Error)

		// Locking 子句生成的 SQL 在两种库上都合法（只在事务内有意义）。
		require.NoError(t, p.TX(ctx, func(ctx context.Context) error {
			var acc Account
			return p.DB(ctx).Clauses(clause.Locking{Strength: "UPDATE"}).First(&acc, "name = ?", "like-me").Error
		}))

		// 更新为相同的值：MySQL 默认 RowsAffected=0，Postgres 为 1。这里只断言不报错。
		require.NoError(t, p.DB(ctx).Model(&Account{}).Where("name = ?", "like-me").Update("balance", 5).Error)

		var n int64
		require.NoError(t, p.DB(ctx).Model(&Account{}).Where("name LIKE ?", "%"+strings.ToLower("ME")).Count(&n).Error)
		require.EqualValues(t, 1, n)
	})
}

// repo.Update 用 RowsAffected==0 判断「记录不存在」。MySQL 默认返回「实际改变的行数」，
// 更新成相同的值时是 0；Postgres 返回「匹配的行数」。同一行为在两种库上必须一致。
func TestRepoUpdateSameValue(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := context.Background()
		r := mustRepository[Account](t, p)
		acc := &Account{Name: "same", Balance: 5}
		require.NoError(t, r.Create(ctx, acc))

		err := r.Update(ctx, acc.ID, &Account{Balance: 5})
		require.NoError(t, err, "记录存在，更新成相同的值不应报 not found")
		require.NoError(t, r.UpdateBatch(ctx, []any{acc.ID}, []Account{{Balance: 5}}))

		err = r.Update(ctx, 987654, &Account{Balance: 1})
		require.ErrorIs(t, err, repo.ErrRecordNotFound)
	})
}

func TestStoreMissingRowRollsBackAssociations(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		observer, err := db.NewDB(b.open(os.Getenv(b.envDSN)))
		require.NoError(t, err)
		t.Cleanup(func() { _ = observer.Close() })
		ctx := t.Context()
		s := store.NewStore[Entry](p)
		missing := func(ctx context.Context) error {
			return s.Update(ctx, &Entry{ID: 404, Account: Account{Name: "unreferenced"}})
		}
		require.ErrorIs(t, missing(ctx), gorm.ErrRecordNotFound)
		require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
			require.ErrorIs(t, missing(txCtx), gorm.ErrRecordNotFound)
			return nil
		}))
		withAggregate := p.DB(ctx).Scopes(func(q *gorm.DB) *gorm.DB {
			return q.Select("COALESCE(COUNT(*), ?) AS n", 0)
		})
		require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
			require.ErrorIs(t, missing(txCtx), gorm.ErrRecordNotFound)
			return nil
		}, db.WithTransaction(withAggregate)))
		require.Empty(t, names(t, observer))
	})
}

func TestRepoScopedKeysAndLimitedWrites(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, _ backend) {
		ctx := t.Context()
		r := mustRepository[Account](t, p)
		accounts := []Account{{Name: "one"}, {Name: "two"}, {Name: "three"}, {Name: "four"}}
		require.NoError(t, r.CreateBatch(ctx, accounts))
		require.NoError(t, p.DB(ctx).Transaction(func(tx *gorm.DB) error {
			scoped := r.WithTransaction(tx.Where("name = ?", "one").Or("name = ?", "two"))
			got, err := scoped.FindByID(ctx, accounts[1].ID)
			require.NoError(t, err)
			require.Equal(t, "two", got.Name)
			return scoped.Delete(ctx, got.ID)
		}))
		q := r.WhereNotNull("id").OrderByAsc("id").Limit(1).Offset(1)
		rows, err := q.Find(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, "three", rows[0].Name)
		require.NoError(t, q.Update(ctx, map[string]any{"balance": 7}))
		changed, err := r.Where("balance", 7).Find(ctx)
		require.NoError(t, err)
		require.Len(t, changed, 1)
		require.Equal(t, rows[0].ID, changed[0].ID)
		require.NoError(t, q.Delete(ctx))
		require.Equal(t, []string{"four", "one"}, names(t, p))
		tail := r.WhereNotNull("id").OrderByAsc("id").Offset(1)
		rows, err = tail.Find(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, "four", rows[0].Name)
		count, err := tail.Count(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 1, count)
		require.NoError(t, tail.Delete(ctx))
		require.Equal(t, []string{"one"}, names(t, p))
	})
}

func TestRepoWriteSelectionMatchesFind(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, _ backend) {
		ctx := t.Context()
		r := mustRepository[Account](t, p)
		accounts := []Account{{Name: "one", Balance: 10}, {Name: "two", Balance: 20}, {Name: "three", Balance: 30}}
		require.NoError(t, r.CreateBatch(ctx, accounts))

		empty := r.WhereNotNull("id").OrderByAsc("id").Limit(2).Limit(0)
		require.NoError(t, empty.Delete(ctx))
		require.Equal(t, []string{"one", "three", "two"}, names(t, p))

		projected := r.WhereNotNull("id").Select("name", "-balance AS balance").OrderByAsc("balance").Limit(1)
		rows, err := projected.Find(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, "three", rows[0].Name)
		require.NoError(t, projected.Delete(ctx))
		require.Equal(t, []string{"one", "two"}, names(t, p))

		require.NoError(t, p.DB(ctx).Transaction(func(tx *gorm.DB) error {
			window := tx.Scopes(func(q *gorm.DB) *gorm.DB {
				return q.Scopes(func(q *gorm.DB) *gorm.DB { return q.Order("id DESC").Limit(1) })
			})
			q := r.WithTransaction(window).WhereNotNull("id")
			require.NoError(t, q.Update(ctx, map[string]any{"balance": 7}))
			var changed []string
			require.NoError(t, tx.Model(&Account{}).Where("balance = ?", 7).Pluck("name", &changed).Error)
			require.Equal(t, []string{"two"}, changed)

			zero := r.WithTransaction(tx.Scopes(func(q *gorm.DB) *gorm.DB { return q.Limit(0) })).
				WhereNotNull("id").OrderByAsc("id").Offset(1)
			require.NoError(t, zero.Delete(ctx))
			rows, err := zero.Find(ctx)
			require.NoError(t, err)
			require.Empty(t, rows)
			offset := r.WithTransaction(tx.Scopes(func(q *gorm.DB) *gorm.DB { return q.Offset(1) }))
			rows, err = offset.OrderBy("id", "asc").Find(ctx)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, "two", rows[0].Name)

			joined := r.WithTransaction(tx.Joins("JOIN accounts AS other ON other.id = accounts.id"))
			projected := joined.WhereNotNull("other.id").Select("accounts.name", "other.name", "-accounts.balance AS sort_balance").
				OrderByAsc("sort_balance").Limit(1)
			rows, err = projected.Find(ctx)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, "one", rows[0].Name)
			require.NoError(t, projected.Delete(ctx))
			var left []string
			require.NoError(t, tx.Model(&Account{}).Pluck("name", &left).Error)
			require.Equal(t, []string{"two"}, left)
			return nil
		}))
	})
}

func TestRepoDeleteByOrdinalSelectsPrimaryKey(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, _ backend) {
		ctx := t.Context()
		r := mustRepository[Account](t, p)
		accounts := []Account{{ID: 10, Name: "zulu"}, {ID: 20, Name: "alpha"}}
		require.NoError(t, r.CreateBatch(ctx, accounts))

		// ORDER BY 2 selects by name. Unscoped makes this a physical delete.
		require.NoError(t, p.DB(ctx).Transaction(func(tx *gorm.DB) error {
			q := r.WithTransaction(tx.Unscoped().Order("2")).WhereNotNull("id").Select("id", "name").Limit(1)
			selected, err := q.Find(ctx)
			require.NoError(t, err)
			require.Len(t, selected, 1)
			require.Equal(t, accounts[1].ID, selected[0].ID)
			return q.Delete(ctx)
		}))

		var remaining []uint
		require.NoError(t, p.DB(ctx).Unscoped().Model(&Account{}).Pluck("id", &remaining).Error)
		require.Equal(t, []uint{accounts[0].ID}, remaining)
	})
}

func TestRepoLimitedWritesWithScopedModelAndAggregate(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, _ backend) {
		ctx := t.Context()
		r := mustRepository[Account](t, p)
		accounts := []Account{{Name: "first"}, {Name: "last"}}
		require.NoError(t, r.CreateBatch(ctx, accounts))
		aggregate := r.WhereNotNull("id").Select("MAX(id) AS id").Limit(1)
		rows, err := aggregate.Find(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, accounts[1].ID, rows[0].ID)
		require.Error(t, aggregate.Delete(ctx))
		require.Error(t, aggregate.Update(ctx, map[string]any{"balance": 99}))
		require.NoError(t, p.DB(ctx).Transaction(func(tx *gorm.DB) error {
			source := tx.Scopes(func(q *gorm.DB) *gorm.DB {
				return q.Model(&Account{ID: accounts[1].ID}).Limit(2)
			})
			base := r.WithTransaction(source).WhereNotNull("id").OrderByAsc("id")
			require.NoError(t, base.Limit(0).Delete(ctx))
			q := base.Limit(1)
			rows, err := q.Find(ctx)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, accounts[0].ID, rows[0].ID)
			both, err := base.Find(ctx)
			require.NoError(t, err)
			require.Len(t, both, 2)
			require.NoError(t, q.Update(ctx, map[string]any{"balance": 5}))
			var stored []Account
			require.NoError(t, tx.Order("id").Find(&stored).Error)
			require.Len(t, stored, 2)
			require.Equal(t, 5, stored[0].Balance)
			require.Zero(t, stored[1].Balance)
			return q.Delete(ctx)
		}))
		require.Equal(t, []string{"last"}, names(t, p))
	})
}

func TestJoinedStoreWritesUseVisibleAccounts(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, _ backend) {
		ctx := t.Context()
		accounts := []Account{{Name: "visible"}, {Name: "hidden"}}
		require.NoError(t, p.DB(ctx).Create(&accounts).Error)
		require.NoError(t, p.DB(ctx).Create(&Entry{AccountID: accounts[0].ID, Amount: 10}).Error)
		joined := p.DB(ctx).Joins("JOIN entries ON entries.account_id = accounts.id")
		s := store.NewStore[Account](p)
		require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
			got, err := s.Get(txCtx, nil)
			require.NoError(t, err)
			require.Equal(t, accounts[0].ID, got.ID)
			accounts[1].Balance = 50
			require.ErrorIs(t, s.Update(txCtx, &accounts[1]), gorm.ErrRecordNotFound)
			accounts[0].Balance = 20
			require.NoError(t, s.Update(txCtx, &accounts[0]))
			return s.Delete(txCtx, where.L(1).Q("entries.amount = ?", 10))
		}, db.WithTransaction(joined), db.WithMaster()))
		var all []Account
		require.NoError(t, p.DB(ctx).Unscoped().Order("id").Find(&all).Error)
		require.Len(t, all, 2)
		require.True(t, all[0].DeletedAt.Valid)
		require.Equal(t, 20, all[0].Balance)
		require.False(t, all[1].DeletedAt.Valid)
		require.Zero(t, all[1].Balance)
	})
}

func TestKeyedUpdatesRecheckTheSameWindow(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, _ backend) {
		ctx := t.Context()
		acc := Account{Name: "unchanged"}
		require.NoError(t, p.DB(ctx).Create(&acc).Error)
		require.NoError(t, p.DB(ctx).Create(&[]Entry{{AccountID: acc.ID}, {AccountID: acc.ID}}).Error)
		joined := p.DB(ctx).Joins("JOIN entries ON entries.account_id = accounts.id").Session(&gorm.Session{})
		r := mustRepository[Account](t, p)
		s := store.NewStore[Account](p)

		require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
			require.ErrorIs(t, r.Update(txCtx, acc.ID, &Account{Balance: 10}), repo.ErrRecordNotFound)
			require.ErrorIs(t, s.Update(txCtx, &Account{ID: acc.ID, Name: acc.Name, Balance: 10}), gorm.ErrRecordNotFound)
			return nil
		}, db.WithTransaction(joined.Limit(0))))

		require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
			rows, err := r.Where("accounts.id", acc.ID).Find(txCtx)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, acc.ID, rows[0].ID)
			// The key is still visible after skipping the first matching entry.
			require.NoError(t, r.Update(txCtx, acc.ID, &Account{}))
			return s.Update(txCtx, &acc)
		}, db.WithTransaction(joined.Offset(1).Limit(1))))
		var stored Account
		require.NoError(t, p.DB(ctx).First(&stored, acc.ID).Error)
		require.Zero(t, stored.Balance)
	})
}

func TestStoreUpdateSameValue(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, _ backend) {
		ctx := t.Context()
		s := store.NewStore[Account](p)
		acc := Account{Name: "unchanged", Balance: 5}
		require.NoError(t, s.Create(ctx, &acc))
		require.NoError(t, s.Update(ctx, &acc))
		require.ErrorIs(t, s.Update(ctx, &Account{ID: acc.ID + 1}), gorm.ErrRecordNotFound)

		rollback := errors.New("rollback")
		err := p.TX(ctx, func(inner context.Context) error {
			pending := Account{Name: "uncommitted"}
			require.NoError(t, s.Create(inner, &pending))
			require.NoError(t, s.Update(inner, &pending))
			return rollback
		})
		require.ErrorIs(t, err, rollback)
		require.Equal(t, []string{"unchanged"}, names(t, p))
	})
}

func TestRepoDistinctCountWithSoftDelete(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, _ backend) {
		ctx := t.Context()
		r := mustRepository[Account](t, p)
		accounts := []Account{{Name: "one", Balance: 7}, {Name: "two", Balance: 7}, {Name: "deleted", Balance: 9}}
		require.NoError(t, r.CreateBatch(ctx, accounts))
		require.NoError(t, r.Delete(ctx, accounts[2].ID))
		positions := r.WithTransaction(p.DB(ctx).Group("1, 2")).WhereNotNull("id")
		visible, err := positions.Find(ctx)
		require.NoError(t, err)
		require.Len(t, visible, 2)
		n, err := positions.Count(ctx)
		require.NoError(t, err)
		require.EqualValues(t, len(visible), n)
		last, err := positions.Offset(1).Exists(ctx)
		require.NoError(t, err)
		require.True(t, last)
		second, secondRows, err := positions.Paginate(2, 1).Execute(ctx)
		require.NoError(t, err)
		require.EqualValues(t, len(visible), second.Total)
		require.Len(t, secondRows, 1)
		expressions := r.WithTransaction(p.DB(ctx).Group("LOWER(name), balance")).
			WhereNotNull("id").Select("LOWER(name) AS name", "balance").Having("SUM(balance) > ?", 6)
		visible, err = expressions.Find(ctx)
		require.NoError(t, err)
		require.Len(t, visible, 2)
		n, err = expressions.Count(ctx)
		require.NoError(t, err)
		require.EqualValues(t, len(visible), n)
		grouped := r.WhereNotNull("name").GroupBy("balance")
		groups, err := grouped.Count(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 1, groups)
		first, err := grouped.Select("balance").First(ctx)
		require.NoError(t, err)
		require.Equal(t, 7, first.Balance)
		first, err = r.WhereNotNull("name").Select("name").First(ctx)
		require.NoError(t, err)
		require.Equal(t, "one", first.Name)
		_, err = r.WhereNotNull("name").Select("accounts.*, missing_metric").Count(ctx)
		require.Error(t, err)
		q := r.WhereNotNull("name").Select("balance", "balance + 1 AS next_balance").Distinct()
		total, err := q.Count(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 1, total)
		meta, rows, err := q.Paginate(1, 1).Execute(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, 7, rows[0].Balance)
		require.False(t, meta.HasNext)
		total, err = r.WhereNotNull("name").Select("deleted_at").Distinct().Count(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 1, total)
		meta, rows, err = r.WhereNotNull("name").Select("deleted_at").Paginate(1, 1).Execute(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.EqualValues(t, 2, meta.Total)
		distinct := r.WhereNotNull("name").Select("name").Distinct().Offset(1)
		exists, err := distinct.Exists(ctx)
		require.NoError(t, err)
		require.True(t, exists)
		empty, err := distinct.Offset(2).DoesNotExist(ctx)
		require.NoError(t, err)
		require.True(t, empty)
	})
}

func TestRepoResultRowsWithDuplicateColumnNames(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := t.Context()
		r := mustRepository[Account](t, p)
		require.NoError(t, r.CreateBatch(ctx, []Account{
			{Name: "one", Balance: 7}, {Name: "two", Balance: 7}, {Name: "three", Balance: 9},
		}))
		require.NoError(t, p.TX(ctx, func(ctx context.Context) error {
			calls := 0
			scoped := p.DB(ctx).Scopes(func(q *gorm.DB) *gorm.DB {
				calls++
				return q.Model(&Account{ID: 1}).Distinct().Order("2 DESC").Offset(1)
			})
			fullRows := r.WithTransaction(scoped).WhereNotNull("id")
			rows, err := fullRows.Find(ctx)
			require.NoError(t, err)
			require.Len(t, rows, 2)
			metadataQueries := 0
			require.NoError(t, p.DB(ctx).Callback().Row().Before("gorm:row").Register("test:metadata", func(*gorm.DB) {
				metadataQueries++
			}))
			total, err := fullRows.Count(ctx)
			require.NoError(t, err)
			require.EqualValues(t, len(rows), total)
			exists, err := fullRows.Exists(ctx)
			require.NoError(t, err)
			require.True(t, exists)
			require.Equal(t, 3, calls)
			require.Zero(t, metadataQueries, "a single table's columns are already unique")

			raw := r.WithTransaction(p.DB(ctx).Raw("SELECT name, name FROM accounts WHERE balance = ? ORDER BY id LIMIT ?", 7, 1))
			rawRows, err := raw.FindAll(ctx)
			require.NoError(t, err)
			require.Len(t, rawRows, 1)
			require.Equal(t, "one", rawRows[0].Name)
			total, err = raw.Count(ctx)
			require.NoError(t, err)
			require.EqualValues(t, len(rawRows), total)
			exists, err = raw.Exists(ctx)
			require.NoError(t, err)
			require.True(t, exists)

			tx := p.DB(ctx).Joins("JOIN accounts AS other ON other.balance = accounts.balance")
			joined := r.WithTransaction(tx)
			for _, tt := range []struct {
				name     string
				fields   []string
				distinct bool
				want     int
			}{
				{"qualified columns", []string{"accounts.balance", "other.balance"}, false, 5},
				{"distinct columns", []string{"accounts.balance", "other.balance"}, true, 2},
				{"comma in projection", []string{"accounts.balance, other.balance"}, true, 2},
				{"wildcard", []string{"accounts.*", "other.*"}, true, 5},
				{"duplicate aggregate aliases", []string{"COUNT(*) AS balance", "SUM(other.balance) AS balance"}, false, 1},
			} {
				t.Run(tt.name, func(t *testing.T) {
					q := joined.WhereNotNull("accounts.id").Select(tt.fields...)
					if tt.distinct {
						q = q.Distinct()
					}
					rows, err := q.Find(ctx)
					require.NoError(t, err)
					require.Len(t, rows, tt.want)
					count, err := q.Count(ctx)
					require.NoError(t, err)
					require.EqualValues(t, tt.want, count)
					meta, rows, err := q.Paginate(1, 1).Execute(ctx)
					require.NoError(t, err)
					require.Len(t, rows, 1)
					require.EqualValues(t, tt.want, meta.Total)
					exists, err := q.Offset(tt.want - 1).Exists(ctx)
					require.NoError(t, err)
					require.True(t, exists)
					exists, err = q.Offset(tt.want).Exists(ctx)
					require.NoError(t, err)
					require.False(t, exists)
				})
			}
			grouped := joined.WhereNotNull("accounts.id").GroupBy("accounts.balance", "other.balance").
				Select("accounts.balance", "other.balance", "COUNT(*) AS entries")
			if b.name == "mysql" {
				grouped = grouped.Having("entries > ?", 1)
			} else {
				grouped = grouped.Having("COUNT(*) > ?", 1)
			}
			total, err = grouped.Count(ctx)
			require.NoError(t, err)
			require.EqualValues(t, 1, total)
			projected, err := r.WhereNotNull("id").Select("balance").Distinct().OrderByDesc("balance").First(ctx)
			require.NoError(t, err)
			require.Equal(t, 9, projected.Balance)
			aggregate, err := r.WhereNotNull("id").Select("COUNT(*) AS balance").First(ctx)
			require.NoError(t, err)
			require.Equal(t, 3, aggregate.Balance)

			var account Account
			require.NoError(t, p.DB(ctx).First(&account).Error)
			require.NoError(t, p.DB(ctx).Create(&Entry{AccountID: account.ID, Amount: 5}).Error)
			entries := mustRepository[Entry](t, p)
			joinedEntries := entries.WithTransaction(p.DB(ctx).Joins("Account"))
			amounts, err := joinedEntries.PluckInt(ctx, "entries.amount")
			require.NoError(t, err)
			require.Equal(t, []int{5}, amounts)
			accountIDs, err := joinedEntries.PluckInt(ctx, "AccountID")
			require.NoError(t, err)
			require.Equal(t, []int{int(account.ID)}, accountIDs)
			withAccount := joinedEntries.WhereNotNull("entries.id").Select("entries.id", "entries.amount").Distinct()
			total, err = withAccount.Count(ctx)
			require.NoError(t, err)
			require.EqualValues(t, 1, total)
			empty, err := withAccount.Offset(1).DoesNotExist(ctx)
			require.NoError(t, err)
			require.True(t, empty)
			return nil
		}))
	})
}

// UpdateBatch 在 Provider.TX 的事务里嵌套 savepoint；批内失败整体回滚。
func TestRepoUpdateBatchTransactional(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := context.Background()
		r := mustRepository[Account](t, p)
		a, c := &Account{Name: "a", Balance: 1}, &Account{Name: "c", Balance: 3}
		require.NoError(t, r.Create(ctx, a))
		require.NoError(t, r.Create(ctx, c))

		// 第二条把 name 改成已存在的 "a"，唯一键冲突，整批回滚。
		err := r.UpdateBatch(ctx, []any{a.ID, c.ID}, []Account{{Balance: 10}, {Name: "a"}})
		require.ErrorIs(t, err, gorm.ErrDuplicatedKey)
		var got Account
		require.NoError(t, p.DB(ctx).First(&got, a.ID).Error)
		require.Equal(t, 1, got.Balance, "批内失败，第一条也必须回滚")
		err = r.UpdateBatch(ctx, []any{a.ID, 404}, []Account{{Balance: 10}, {Balance: 1}})
		require.ErrorIs(t, err, repo.ErrRecordNotFound)
		withAggregate := r.WithTransaction(p.DB(ctx).Scopes(func(q *gorm.DB) *gorm.DB {
			return q.Select("COALESCE(SUM(balance), ?) AS balance", 0).Having("COUNT(*) >= ?", 0)
		}))
		err = withAggregate.UpdateBatch(ctx, []any{a.ID, 404}, []Account{{Balance: 10}, {Balance: 1}})
		require.ErrorIs(t, err, repo.ErrRecordNotFound)
		require.NoError(t, p.DB(ctx).First(&got, a.ID).Error)
		require.Equal(t, 1, got.Balance)

		// 在外层事务里调用：内层失败只回滚内层，外层之后仍可用。
		require.NoError(t, p.TX(ctx, func(ctx context.Context) error {
			bad := r.UpdateBatch(ctx, []any{a.ID, c.ID}, []Account{{Balance: 10}, {Name: "a"}})
			require.ErrorIs(t, bad, gorm.ErrDuplicatedKey)
			return r.UpdateBatch(ctx, []any{a.ID}, []Account{{Balance: 20}})
		}))
		require.NoError(t, p.DB(ctx).First(&got, a.ID).Error)
		require.Equal(t, 20, got.Balance)
	})
}

// 分页、计数、聚合在两种库上结果一致。
func TestRepoPaginateAndAtomic(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := context.Background()
		r := mustRepository[Account](t, p)
		for i := range 25 {
			require.NoError(t, r.Create(ctx, &Account{Name: fmt.Sprintf("u%02d", i), Balance: i}))
		}

		meta, rows, err := r.OrderBy("id", "ASC").Paginate(3, 10).Execute(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 25, meta.Total)
		require.Len(t, rows, 5)
		require.False(t, meta.HasNext)

		var first Account
		require.NoError(t, p.DB(ctx).Order("id").First(&first).Error)
		require.NoError(t, r.Increment(ctx, first.ID, "balance", 100))
		require.NoError(t, r.Decrement(ctx, first.ID, "balance", 40))
		got, err := r.FindByID(ctx, first.ID)
		require.NoError(t, err)
		require.Equal(t, 60, got.Balance)

		n, err := r.WhereBetween("balance", 10, 20).Count(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 11, n)
	})
}

// ---- 审核问题的修复在真实数据库上的验证 ----

// 字段名注入：合法列名在两种库上都被正确加引号（MySQL 反引号，Postgres 双引号），
// 保留字列名也能用；恶意字段名只会被当成不存在的列。
type Ticket struct {
	ID    uint `gorm:"primaryKey"`
	Title string
	Order int `gorm:"column:order"` // SQL 保留字
	Note  *string
}

func ticketRepo(t *testing.T, p db.Provider) *repo.Repository[Ticket] {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, p.DB(ctx).Migrator().DropTable(&Ticket{}))
	require.NoError(t, p.DB(ctx).AutoMigrate(&Ticket{}))
	note := "n"
	require.NoError(t, p.DB(ctx).Create(&[]Ticket{
		{Title: "t1", Order: 1, Note: &note}, {Title: "t2", Order: 2}, {Title: "t3", Order: 3, Note: &note},
	}).Error)
	return mustRepository[Ticket](t, p)
}

func TestRepoFieldNamesAreQuoted(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := context.Background()
		r := ticketRepo(t, p)

		rows, err := r.Where("order", 2).Find(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 1)

		rows, err = r.WhereIn("order", []any{1, 3}).OrderByDesc("order").Find(ctx)
		require.NoError(t, err)
		require.Equal(t, []int{3, 1}, []int{rows[0].Order, rows[1].Order})

		rows, err = r.WhereBetween("order", 2, 3).OrderByAsc("order").Find(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 2)

		rows, err = r.WhereNull("note").Find(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, "t2", rows[0].Title)

		rows, err = r.WhereNotNull("note").OrderByAsc("id").Find(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 2)

		require.NoError(t, r.Increment(ctx, 1, "order", 10))
		got, err := r.FindByID(ctx, 1)
		require.NoError(t, err)
		require.Equal(t, 11, got.Order)
		require.NoError(t, r.Decrement(ctx, 1, "order", 4))
		got, _ = r.FindByID(ctx, 1)
		require.Equal(t, 7, got.Order)

		vals, err := r.PluckInt(ctx, "order")
		require.NoError(t, err)
		require.Len(t, vals, 3)

		// 恶意字段名，包括试图闭合引号的写法：MySQL 会把反引号双写，Postgres 直接拒绝。
		for _, f := range []string{
			"title; DROP TABLE tickets",
			"note IS NULL OR 1=1 OR note",
			"order = 999, title",
			"title FROM tickets --",
			"title) OR 1=1 --",
			"title` OR 1=1 OR `title",
			`title" OR 1=1 OR "title`,
		} {
			_, err = r.WhereNull(f).Find(ctx)
			require.Error(t, err, f)
			require.Error(t, r.Increment(ctx, 1, f, 1), f)
			_, err = r.Pluck(ctx, f)
			require.Error(t, err, f)
			_, err = r.Where("title", "t1").GroupBy(f).Find(ctx)
			require.Error(t, err, f)
		}
		n, err := r.Count(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 3, n)
	})
}

// 主键参数永远不是原始 SQL：两种库对「字符串 vs 整数主键」的反应不同
// （MySQL 报截断错误，Postgres 报类型错误），共同点是：不成功、不命中、不删数据。
func TestRepoPrimaryKeyInjection(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := context.Background()
		r := ticketRepo(t, p)

		_, err := r.FindByID(ctx, "0 OR 1=1")
		require.Error(t, err)
		require.Error(t, r.Delete(ctx, "0 OR 1=1"))
		n, err := r.Count(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 3, n)

		got, err := r.FindByID(ctx, 2)
		require.NoError(t, err)
		require.Equal(t, "t2", got.Title)
		require.NoError(t, r.Delete(ctx, 2))
	})
}

func TestRepoExists(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := context.Background()
		r := ticketRepo(t, p)

		ok, err := r.Exists(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		ok, err = r.Where("title", "t2").Exists(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		ok, err = r.Where("title", "nobody").Exists(ctx)
		require.NoError(t, err)
		require.False(t, ok)
		ok, err = r.WhereNull("note").Exists(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		dne, err := r.Where("title", "nobody").DoesNotExist(ctx)
		require.NoError(t, err)
		require.True(t, dne)
	})
}

// GroupBy 多字段与无字段在两种库上都能执行（Postgres 对 GROUP BY 更严格）。
func TestRepoGroupBy(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := context.Background()
		r := ticketRepo(t, p)

		type agg struct {
			Title string
			N     int
		}
		var out []agg
		require.NoError(t, p.DB(ctx).Model(&Ticket{}).Select("title", "COUNT(*) AS n").
			Clauses(clause.GroupBy{Columns: []clause.Column{{Name: "title"}}}).Having("COUNT(*) >= ?", 1).Order("title").Scan(&out).Error)
		require.Len(t, out, 3)

		rows, err := r.Where("title", "t1").GroupBy().Find(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		rows, err = r.WhereNotNull("title").Select("title").GroupBy("title").Find(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 3)
	})
}

// store.Count 忽略分页，store.List 默认只取一页；两种库上语义一致。
func TestStoreCountAndListDefaults(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := context.Background()
		s := store.NewStore[Account](p)
		for i := range page.DefaultSize + 5 {
			require.NoError(t, s.Create(ctx, &Account{Name: fmt.Sprintf("acc-%03d", i), Balance: i + 1}))
		}
		total := int64(page.DefaultSize + 5)

		for _, opts := range []*where.Options{where.P(2, 10), where.L(3), where.O(40)} {
			n, err := s.Count(ctx, opts)
			require.NoError(t, err)
			require.Equal(t, total, n)
		}

		count, rows, err := s.List(ctx, nil)
		require.NoError(t, err)
		require.Equal(t, total, count)
		require.Len(t, rows, page.DefaultSize)

		// 分页偏移超出末页：两种库都返回空页而不是报错。
		count, rows, err = s.List(ctx, where.P(99, 10))
		require.NoError(t, err)
		require.Equal(t, total, count)
		require.Empty(t, rows)

		order := clause.OrderByColumn{Column: clause.Column{Name: "id"}}
		values, err := s.Pluck(ctx, "balance", where.O(int(total)-2).S(order))
		require.NoError(t, err)
		require.Len(t, values, 2)
		require.EqualValues(t, total-1, values[0])
		require.EqualValues(t, total, values[1])

		r := mustRepository[Account](t, p)
		source := p.DB(ctx).Order("id").Offset(int(total) - 2)
		tail, err := r.WithTransaction(source).FindAll(ctx)
		require.NoError(t, err)
		require.Len(t, tail, 2)
		require.EqualValues(t, total-1, tail[0].Balance)
		require.EqualValues(t, total, tail[1].Balance)
	})
}

// 租户过滤：正确使用时只返回本租户的行；F 参数不成对时既不 panic、也不静默丢条件，
// 而是返回错误且不执行。
func TestTenantIsolation(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, b backend) {
		ctx := context.Background()
		type k struct{}
		where.RegisterTenant("name", func(ctx context.Context) string { return ctx.Value(k{}).(string) })
		t.Cleanup(func() { where.RegisterTenant("", nil) })

		s := store.NewStore[Account](p)
		require.NoError(t, s.Create(ctx, &Account{Name: "tenant-a", Balance: 1}))
		require.NoError(t, s.Create(ctx, &Account{Name: "tenant-b", Balance: 2}))

		ctxA := context.WithValue(ctx, k{}, "tenant-a")
		_, rows, err := s.List(ctx, where.T(ctxA))
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, 1, rows[0].Balance)

		// 取不到租户（值为空）时必须报错，不能生成 name = '' 的过滤条件
		ctxNone := context.WithValue(ctx, k{}, "")
		_, rows, err = s.List(ctx, where.T(ctxNone))
		require.ErrorIs(t, err, where.ErrEmptyTenant)
		require.Empty(t, rows)

		require.NotPanics(t, func() { _ = where.F("name") })
		_, rows, err = s.List(ctx, where.F("name"))
		require.ErrorIs(t, err, where.ErrInvalidFilter)
		require.Empty(t, rows)
		require.ErrorIs(t, s.Delete(ctx, where.F("name")), where.ErrInvalidFilter)
		n, err := s.Count(ctx, nil)
		require.NoError(t, err)
		require.EqualValues(t, 2, n, "rejected Delete must not touch any tenant's data")
	})
}
