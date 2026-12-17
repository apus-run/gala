package integration

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/repo"
	"github.com/apus-run/gala/components/db/store"
	"github.com/apus-run/gala/components/db/where"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
	"gorm.io/plugin/dbresolver"
)

func TestRepositoryReadsAfterWrite(t *testing.T) {
	p := splitProvider(t)
	r := mustRepository[txItem](t, p)
	query := r.WhereBetween("id", 1, 2).OrderByDesc("id")
	firstPage := query.Paginate(1, 1)

	check := func(ctx context.Context, wantName string, wantID uint, wantTotal int64) {
		t.Helper()
		row, err := r.FindByID(ctx, wantID)
		if err != nil || row.Name != wantName {
			t.Fatalf("FindByID(%d) = %+v, %v, want %q", wantID, row, err, wantName)
		}
		row, err = query.First(ctx)
		if err != nil || row.ID != wantID || row.Name != wantName {
			t.Fatalf("First = %+v, %v, want %d %q", row, err, wantID, wantName)
		}
		meta, rows, err := firstPage.Execute(ctx)
		if err != nil || meta.Total != wantTotal || len(rows) != 1 || rows[0].ID != wantID {
			t.Fatalf("page = %+v, %+v, %v, want total %d and row %d", meta, rows, err, wantTotal, wantID)
		}
	}
	ctx := t.Context()
	checkWriter := func(wantName string) {
		t.Helper()
		require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
			check(txCtx, wantName, 2, 2)
			return nil
		}, db.WithMaster()))
	}
	check(ctx, "replica", 1, 1)
	if err := r.Create(ctx, &txItem{ID: 2, Name: "created"}); err != nil {
		t.Fatal(err)
	}
	checkWriter("created")

	// Reusing the query outside the writer transaction reads the replica.
	check(ctx, "replica", 1, 1)
	if err := r.UpdateBatch(ctx, []any{2}, []txItem{{Name: "updated batch"}}); err != nil {
		t.Fatal(err)
	}
	checkWriter("updated batch")
}

func TestRepositoryUsesOuterTransaction(t *testing.T) {
	p := splitProvider(t)
	r := mustRepository[txItem](t, p)
	query := r.Where("id", 1)
	ctx := t.Context()
	rollback := errors.New("rollback outer transaction")
	batch := make([]txItem, 101) // Exercise the savepoint around multiple insert batches.
	for i := range batch {
		batch[i] = txItem{ID: uint(i + 3), Name: "batch"}
	}
	err := p.TX(ctx, func(txCtx context.Context) error {
		if err := r.Create(txCtx, &txItem{ID: 2, Name: "single"}); err != nil {
			return err
		}
		if err := r.CreateBatch(txCtx, batch); err != nil {
			return err
		}
		if err := r.UpdateBatch(txCtx, []any{3}, []txItem{{Name: "updated"}}); err != nil {
			return err
		}
		if err := r.DeleteBatch(txCtx, []any{2}); err != nil {
			return err
		}
		if err := query.Update(txCtx, map[string]any{"name": "in transaction"}); err != nil {
			return err
		}
		row, err := query.First(txCtx)
		if err != nil || row.Name != "in transaction" {
			t.Fatalf("transaction read = %+v, %v", row, err)
		}
		row, err = r.FindByID(txCtx, 3)
		if err != nil || row.Name != "updated" {
			t.Fatalf("batch read = %+v, %v", row, err)
		}
		if _, err := r.FindByID(txCtx, 2); !errors.Is(err, repo.ErrRecordNotFound) {
			t.Fatalf("read after batch delete = %v, want ErrRecordNotFound", err)
		}
		return rollback
	}, db.WithMaster())
	require.ErrorIs(t, err, rollback)
	var rows []txItem
	if err := p.DB(ctx, db.WithMaster()).Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].Name != "primary" {
		t.Fatalf("primary after rollback = %+v, %v", rows, err)
	}
}

func TestRepositoryCreateBatchTransaction(t *testing.T) {
	const size = 101 // Cross CreateBatch's 100-row transaction boundary.
	for _, tc := range []struct {
		name        string
		skipDefault bool
		failLast    bool
		wantRows    int64
	}{
		{"commit both batches", false, false, size},
		{"roll back both batches", false, true, 0},
		{"first batch autocommitted", true, true, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := splitProvider(t, &gorm.Config{SkipDefaultTransaction: tc.skipDefault})
			r := mustRepository[txItem](t, p)
			ctx := t.Context()
			items := make([]txItem, size)
			for i := range items {
				items[i] = txItem{ID: uint(i + 2), Name: "batch"}
			}
			var wantErr error
			if tc.failLast {
				items[size-1].ID = 1 // Already exists on the primary.
				wantErr = gorm.ErrDuplicatedKey
			}
			require.ErrorIs(t, r.CreateBatch(ctx, items), wantErr)
			var count int64
			if err := p.DB(ctx, db.WithMaster()).Model(&txItem{}).Where("name = ?", "batch").Count(&count).Error; err != nil || count != tc.wantRows {
				t.Fatalf("rows on primary = %d, %v, want %d", count, err, tc.wantRows)
			}
		})
	}
}

func TestRepositoryEmptyDeleteBatch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		allowGlobal bool
	}{
		{"default", false},
		{"global updates enabled", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := splitProvider(t, &gorm.Config{AllowGlobalUpdate: tc.allowGlobal})
			r := mustRepository[txItem](t, p)
			ctx := t.Context()
			for _, ids := range [][]any{nil, {}} {
				if err := r.DeleteBatch(ctx, ids); err != nil {
					t.Fatal(err)
				}
			}
			assertRoute(t, ctx, p, "primary", db.WithMaster())
		})
	}
}

func TestRepositoryBatchUsesModelWriter(t *testing.T) {
	dir := t.TempDir()
	naming := schema.NamingStrategy{TablePrefix: "ledger_"}
	dialector := sqlite.Open(filepath.Join(dir, "default.db"))
	config := &gorm.Config{NamingStrategy: naming}
	p, err := db.NewDB(dialector, config)
	require.NoError(t, err)
	ctx := t.Context()
	t.Cleanup(func() { _ = p.Close() })
	writer, err := gorm.Open(sqlite.Open(filepath.Join(dir, "writer.db")), &gorm.Config{NamingStrategy: naming})
	require.NoError(t, err)
	pool, err := writer.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	require.NoError(t, writer.AutoMigrate(&txItem{}))
	root, _ := db.Unwrap(p)
	require.NoError(t, root.Use(dbresolver.Register(dbresolver.Config{
		Sources: []gorm.Dialector{sqlite.Dialector{Conn: pool}},
	}, &txItem{})))

	// Only the writer has the table named by the configured naming strategy.
	r := mustRepository[txItem](t, p)
	require.NoError(t, r.CreateBatch(ctx, make([]txItem, 101)))
	require.NoError(t, store.NewStore[txItem](p).Update(ctx, &txItem{ID: 1, Name: "stored"}))
	require.NoError(t, r.UpdateBatch(ctx, []any{1}, []txItem{{Name: "updated"}}))
	q := r.WhereNotNull("name").Select("name").Distinct()
	meta, _, err := q.Paginate(1, 1).Execute(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, meta.Total)
	var count int64
	var first txItem
	require.NoError(t, writer.Model(&txItem{}).Count(&count).Error)
	require.EqualValues(t, 101, count)
	require.NoError(t, writer.First(&first, 1).Error)
	require.Equal(t, "updated", first.Name)
}

func TestRepositoryUpdateRechecksWriter(t *testing.T) {
	p := splitProvider(t)
	r := mustRepository[txItem](t, p)
	if err := r.Delete(t.Context(), 1); err != nil { // Replica still contains row 1.
		t.Fatal(err)
	}
	if err := r.Create(t.Context(), &txItem{ID: 2}); err != nil { // Only on writer.
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := r.Update(ctx, 1, &txItem{Name: "missing"}); !errors.Is(err, repo.ErrRecordNotFound) {
		t.Fatalf("missing writer row = %v", err)
	}
	if err := r.Update(ctx, 2, &txItem{}); err != nil {
		t.Fatalf("unchanged writer row = %v", err)
	}
}

type sessionScopeKey struct{}

type namedWriterProvider struct{ db.Provider }

func (p namedWriterProvider) DB(ctx context.Context, opts ...db.Option) *gorm.DB {
	session := p.Provider.DB(ctx, opts...)
	if apply, ok := ctx.Value(sessionScopeKey{}).(func(*gorm.DB) *gorm.DB); ok {
		return apply(session).Session(&gorm.Session{})
	}
	return session
}

func (p namedWriterProvider) TX(ctx context.Context, fn func(context.Context) error, opts ...db.Option) error {
	return p.Provider.TX(ctx, fn, append([]db.Option{db.WithTransaction(p.DB(ctx))}, opts...)...)
}

func TestModelWritesPreserveNamedWriter(t *testing.T) {
	p := splitProvider(t)
	root, _ := db.Unwrap(p)
	// Reuse the two independently seeded databases as model and named writers.
	east, err := root.Clauses(dbresolver.Read).DB()
	require.NoError(t, err)
	resolver := root.Plugins[new(dbresolver.DBResolver).Name()].(*dbresolver.DBResolver)
	resolver.Register(dbresolver.Config{}, &txItem{}).
		Register(dbresolver.Config{Sources: []gorm.Dialector{sqlite.Dialector{Conn: east}}}, "east")

	named := namedWriterProvider{p}
	ctx := context.WithValue(t.Context(), sessionScopeKey{}, func(q *gorm.DB) *gorm.DB {
		return q.Clauses(dbresolver.Use("east"))
	})
	s := store.NewStore[txItem](named)
	r := mustRepository[txItem](t, named)
	before, err := s.Get(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, "replica", before.Name)
	require.NoError(t, s.Update(ctx, &txItem{ID: 1, Name: "stored"}))
	assertRoute(t, ctx, named, "stored", db.WithMaster())
	assertRoute(t, ctx, p, "primary", db.WithMaster())

	require.NoError(t, r.UpdateBatch(ctx, []any{1}, []txItem{{Name: "batch"}}))
	assertRoute(t, ctx, named, "batch", db.WithMaster())
	assertRoute(t, ctx, p, "primary", db.WithMaster())

	rollback := errors.New("roll back named writer")
	require.ErrorIs(t, named.TX(ctx, func(txCtx context.Context) error {
		require.NoError(t, r.UpdateBatch(txCtx, []any{1}, []txItem{{Name: "in transaction"}}))
		assertRoute(t, txCtx, named, "in transaction")
		return rollback
	}), rollback)
	assertRoute(t, ctx, named, "batch", db.WithMaster())
}

type inventoryItem struct {
	Code  string `gorm:"primaryKey"`
	Stock int
}

func TestModelWritesResolveTableAndNestedScopeBeforeBegin(t *testing.T) {
	for _, route := range []string{"regional_items", "archive_items", "deferred"} {
		t.Run(route, func(t *testing.T) {
			p := splitProvider(t)
			root, _ := db.Unwrap(p)
			eastPool, err := root.Clauses(dbresolver.Read).DB()
			require.NoError(t, err)
			westPool, err := root.DB()
			require.NoError(t, err)
			east, err := gorm.Open(sqlite.Dialector{Conn: eastPool})
			require.NoError(t, err)
			west, err := gorm.Open(sqlite.Dialector{Conn: westPool})
			require.NoError(t, err)
			resolver := root.Plugins[new(dbresolver.DBResolver).Name()].(*dbresolver.DBResolver)
			eastConfig := dbresolver.Config{Sources: []gorm.Dialector{sqlite.Dialector{Conn: eastPool}}}
			if route == "archive_items" {
				resolver.Register(eastConfig, &txItem{})
			} else {
				resolver.Register(dbresolver.Config{}, &txItem{}).Register(eastConfig, route)
			}
			table, westName, eastName := "tx_items", "primary", "replica"
			apply := func(q *gorm.DB) *gorm.DB {
				return q.Scopes(func(q *gorm.DB) *gorm.DB {
					return q.Scopes(func(q *gorm.DB) *gorm.DB {
						if !q.DryRun {
							q = q.Clauses(dbresolver.Use(route))
						}
						return q
					})
				})
			}
			if route != "deferred" {
				table, westName, eastName = route, "west", "east"
				for _, seed := range []struct {
					g    *gorm.DB
					name string
				}{{west, westName}, {east, eastName}} {
					require.NoError(t, seed.g.Table(table).AutoMigrate(&txItem{}))
					require.NoError(t, seed.g.Table(table).Create(&txItem{ID: 1, Name: seed.name}).Error)
				}
				apply = func(q *gorm.DB) *gorm.DB { return q.Table(table) }
			}
			check := func(q *gorm.DB, want string) {
				t.Helper()
				var row txItem
				require.NoError(t, q.Table(table).First(&row, 1).Error)
				require.Equal(t, want, row.Name)
			}
			ctx := context.WithValue(t.Context(), sessionScopeKey{}, apply)
			named := namedWriterProvider{p}
			s := store.NewStore[txItem](named)
			read, err := s.Get(ctx, nil)
			require.NoError(t, err)
			require.Equal(t, eastName, read.Name)
			require.NoError(t, s.Update(ctx, &txItem{ID: 1, Name: "stored"}))
			check(west, westName)
			check(east, "stored")
			r := mustRepository[txItem](t, named)
			require.NoError(t, r.UpdateBatch(ctx, []any{1}, []txItem{{Name: "batch"}}))
			check(west, westName)
			check(east, "batch")

			rollback := errors.New("roll back routed transaction")
			outer := root.Clauses(dbresolver.Use(route))
			if route == "archive_items" {
				outer = root.Model(&txItem{}).Table(table)
			}
			err = p.TX(ctx, func(txCtx context.Context) error {
				require.NoError(t, s.Update(txCtx, &txItem{ID: 1, Name: "inside"}))
				check(p.DB(txCtx), "inside")
				return rollback
			}, db.WithTransaction(outer), db.WithMaster())
			require.ErrorIs(t, err, rollback)
			check(east, "batch")
			check(west, westName)
		})
	}
}

func TestStoreRechecksPhysicalRowBeforeCommittingAssociations(t *testing.T) {
	type Customer struct {
		ID   uint
		Name string
	}
	type Order struct {
		ID         uint
		CustomerID uint
		Customer   Customer
	}
	p := splitProvider(t)
	writer := p.DB(t.Context(), db.WithMaster())
	require.NoError(t, writer.AutoMigrate(&Customer{}, &Order{}))
	ctx := t.Context()
	ctx = context.WithValue(ctx, sessionScopeKey{}, func(q *gorm.DB) *gorm.DB {
		return q.Scopes(func(s *gorm.DB) *gorm.DB { return s.Select("COALESCE(COUNT(*), ?) AS n", 0) })
	})
	s := store.NewStore[Order](namedWriterProvider{p})
	err := s.Update(ctx, &Order{ID: 404, Customer: Customer{Name: "orphan"}})
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	var customers int64
	require.NoError(t, writer.Model(&Customer{}).Count(&customers).Error)
	require.Zero(t, customers)

	order := &Order{Customer: Customer{Name: "original"}}
	require.NoError(t, writer.Create(order).Error)
	ctx = context.WithValue(ctx, sessionScopeKey{}, func(q *gorm.DB) *gorm.DB {
		return q.Scopes(func(s *gorm.DB) *gorm.DB { return s.Model(&Order{ID: 404}) })
	})
	order.Customer = Customer{Name: "replacement"}
	require.NoError(t, s.Update(ctx, order))
	var got Order
	require.NoError(t, writer.Preload("Customer").First(&got, order.ID).Error)
	require.Equal(t, "replacement", got.Customer.Name)
}

func TestStoreUpdateRechecksWriter(t *testing.T) {
	p := splitProvider(t)
	ctx := t.Context()
	require.NoError(t, p.DB(ctx).Delete(&txItem{}, 1).Error)
	assertRoute(t, ctx, p, "replica")
	s := store.NewStore[txItem](p)
	require.ErrorIs(t, s.Update(ctx, &txItem{ID: 1, Name: "missing"}), gorm.ErrRecordNotFound)
}

func TestStoreDeletePreservesInheritedWindow(t *testing.T) {
	for _, tc := range []struct {
		name     string
		limit    int
		selected []uint
		left     []uint
	}{
		{"one row", 1, []uint{3}, []uint{1, 2}},
		{"zero rows", 0, []uint{}, []uint{1, 2, 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := splitProvider(t)
			ctx := t.Context()
			writer := p.DB(ctx, db.WithMaster())
			require.NoError(t, writer.Create(&[]txItem{{ID: 2, Name: "prune"}, {ID: 3, Name: "prune"}}).Error)
			selected := []uint{}
			session := writer.Order("id DESC").Limit(tc.limit)
			require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
				filter := where.F("name", "prune")
				read := filter.Where(p.DB(txCtx)).Model(&txItem{})
				require.NoError(t, read.Pluck("id", &selected).Error)
				return store.NewStore[txItem](p).Delete(txCtx, filter)
			}, db.WithTransaction(session)))
			var left []uint
			require.NoError(t, writer.Model(&txItem{}).Order("id").Pluck("id", &left).Error)
			assert.Equal(t, tc.selected, selected)
			assert.Equal(t, tc.left, left)
		})
	}
}

func TestFailedModelWritesRollBack(t *testing.T) {
	type Supplier struct {
		ID   uint
		Name string
	}
	type Order struct {
		ID         uint
		SupplierID uint
		Supplier   Supplier
	}
	for _, tc := range []struct {
		name          string
		disableNested bool
	}{{"default", false}, {"nested transactions disabled", true}} {
		t.Run(tc.name, func(t *testing.T) {
			p := splitProvider(t, &gorm.Config{DisableNestedTransaction: tc.disableNested})
			ctx := t.Context()
			writer := p.DB(ctx, db.WithMaster())
			require.NoError(t, writer.AutoMigrate(&Supplier{}, &Order{}))
			s := store.NewStore[Order](p)
			r := mustRepository[txItem](t, p)
			updateMissing := func(ctx context.Context) error {
				return s.Update(ctx, &Order{ID: 404, Supplier: Supplier{Name: "new"}})
			}
			require.ErrorIs(t, updateMissing(ctx), gorm.ErrRecordNotFound)
			require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
				require.ErrorIs(t, updateMissing(txCtx), gorm.ErrRecordNotFound)
				err := r.UpdateBatch(txCtx, []any{1, 404}, []txItem{{Name: "changed"}, {Name: "missing"}})
				require.ErrorIs(t, err, repo.ErrRecordNotFound)
				err = store.NewStore[txItem](p).PatchBatchByID(txCtx, []store.Patch[txItem]{
					{ID: 1, Values: txItem{Name: "changed"}},
					{ID: 404, Values: txItem{Name: "missing"}},
				})
				require.ErrorIs(t, err, gorm.ErrRecordNotFound)
				return nil
			}, db.WithMaster()))
			var count int64
			require.NoError(t, writer.Model(&Supplier{}).Count(&count).Error)
			require.Zero(t, count)
			assertRoute(t, ctx, p, "primary", db.WithMaster())

			order := &Order{Supplier: Supplier{Name: "original"}}
			require.NoError(t, s.Create(t.Context(), order))
			order.Supplier = Supplier{Name: "replacement"}
			require.NoError(t, s.Update(ctx, order))
			var got Order
			require.NoError(t, writer.Preload("Supplier").First(&got, order.ID).Error)
			require.Equal(t, "replacement", got.Supplier.Name)
		})
	}
}

func TestRepositoryWritesUseModelPrimaryKey(t *testing.T) {
	p := splitProvider(t)
	ctx := t.Context()
	if err := p.DB(ctx, db.WithMaster()).AutoMigrate(&inventoryItem{}); err != nil {
		t.Fatal(err)
	}
	r := mustRepository[inventoryItem](t, p)
	items := []inventoryItem{{Code: "first", Stock: 2}, {Code: "second", Stock: 3}}
	if err := r.CreateBatch(ctx, items); err != nil {
		t.Fatal(err)
	}
	if err := r.Update(ctx, "first", &inventoryItem{Stock: 11}); err != nil {
		t.Fatal(err)
	}
	if err := r.UpdateBatch(ctx, []any{"second"}, []inventoryItem{{Stock: 7}}); err != nil {
		t.Fatal(err)
	}
	if err := r.Increment(ctx, "first", "stock", 4); err != nil {
		t.Fatal(err)
	}
	if err := r.Decrement(ctx, "second", "stock", 2); err != nil {
		t.Fatal(err)
	}
	require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
		for code, want := range map[string]int{"first": 15, "second": 5} {
			got, err := r.FindByID(txCtx, code)
			require.NoError(t, err)
			require.Equal(t, want, got.Stock, "stock for %q", code)
		}
		return nil
	}, db.WithMaster()))
	if err := r.DeleteBatch(ctx, []any{"second"}); err != nil {
		t.Fatal(err)
	}
	err := p.TX(ctx, func(txCtx context.Context) error {
		_, err := r.FindByID(txCtx, "second")
		return err
	}, db.WithMaster())
	require.ErrorIs(t, err, repo.ErrRecordNotFound)
}

func TestModelWritesReportInvalidDefinitions(t *testing.T) {
	// A JSON-like field needs an explicit GORM serializer or a database type.
	type Event struct {
		ID         uint
		Attributes map[string]string
	}
	p := splitProvider(t)
	ctx := t.Context()
	s := store.NewStore[Event](p)
	r := mustRepository[Event](t, p)
	event := Event{ID: 1}
	require.ErrorIs(t, s.Update(ctx, &event), schema.ErrUnsupportedDataType)
	require.ErrorIs(t, r.Update(ctx, 1, &event), schema.ErrUnsupportedDataType)
	require.ErrorIs(t, r.UpdateBatch(ctx, []any{1}, []Event{event}), schema.ErrUnsupportedDataType)
	require.ErrorIs(t, r.WhereNotNull("id").Limit(1).Delete(ctx), schema.ErrUnsupportedDataType)

	type Keyless struct{ Name string }
	require.ErrorIs(t, store.NewStore[Keyless](p).Update(ctx, &Keyless{Name: "event"}), gorm.ErrPrimaryKeyRequired)
}

type itemDetails struct{ Name string }

type itemWithDetails struct {
	ID      uint
	Details *itemDetails `gorm:"embedded"`
}

func (itemWithDetails) TableName() string { return "tx_items" }

func TestRepositoryConcurrentTXWrites(t *testing.T) {
	rollback := errors.New("rollback concurrent writes")
	for _, tc := range []struct {
		name   string
		nested bool
		end    error
	}{
		{name: "commit"},
		{name: "rollback", end: rollback},
		{name: "commit inside savepoint", nested: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := splitProvider(t)
			query := mustRepository[itemWithDetails](t, p).Where("id", 1)
			ctx := t.Context()
			const workers = 8
			runWrites := func(txCtx context.Context) error {
				var wg sync.WaitGroup
				var errs [workers]error
				start := make(chan struct{})
				for i := range errs {
					wg.Go(func() {
						<-start
						if err := p.DB(txCtx).Exec("INSERT INTO tx_items (id, name) VALUES (?, ?)", i+2, "worker").Error; err != nil {
							errs[i] = err
							return
						}
						errs[i] = query.Update(txCtx, map[string]any{"name": "updated"})
					})
				}
				close(start)
				wg.Wait()
				if err := errors.Join(errs[:]...); err != nil {
					return err
				}
				return tc.end
			}
			err := p.TX(ctx, func(outer context.Context) error {
				if tc.nested {
					return p.TX(outer, runWrites)
				}
				return runWrites(outer)
			}, db.WithMaster())
			require.ErrorIs(t, err, tc.end)
			var count int64
			want := int64(0)
			wantName := "primary"
			if tc.end == nil {
				want = workers
				wantName = "updated"
			}
			assertRoute(t, ctx, p, wantName, db.WithMaster())
			if err := p.DB(ctx, db.WithMaster()).Model(&txItem{}).Where("name = ?", "worker").Count(&count).Error; err != nil || count != want {
				t.Fatalf("committed rows = %d, %v, want %d", count, err, want)
			}
		})
	}
}

func TestRepositoryNestedBatchSavepoint(t *testing.T) {
	for _, tc := range []struct {
		name       string
		outerWrite bool
		rollback   bool
		wantName   string
	}{
		{"inner rollback alone", false, true, "primary"},
		{"outer write survives inner rollback", true, true, "outer"},
		{"inner write survives outer commit", false, false, "batch"},
	} {
		for _, prepare := range []bool{false, true} {
			name := tc.name
			if prepare {
				name += "/prepared"
			}
			t.Run(name, func(t *testing.T) {
				p := splitProvider(t, &gorm.Config{PrepareStmt: prepare})
				if err := p.DB(t.Context()).Create(&txItem{ID: 2}).Error; err != nil {
					t.Fatal(err)
				}
				ctx := t.Context()
				err := p.TX(ctx, func(ctx context.Context) error {
					tx := p.DB(ctx)
					if tc.outerWrite {
						if err := tx.Model(&txItem{ID: 1}).Update("name", "outer").Error; err != nil {
							return err
						}
					}
					// UpdateBatch opens a savepoint. Its first update
					// succeeds before the second tries to reuse an existing key.
					batch := mustRepository[txItem](t, p)
					items := []txItem{{Name: "batch"}, {Name: "batch"}}
					if tc.rollback {
						items[1].ID = 2
					}
					err := batch.UpdateBatch(ctx, []any{1, 1}, items)
					if tc.rollback && errors.Is(err, gorm.ErrDuplicatedKey) {
						return nil // Catch the batch error and commit the outer TX.
					}
					if tc.rollback && err == nil {
						t.Fatal("batch unexpectedly succeeded")
					}
					return err
				}, db.WithMaster())
				require.NoError(t, err)
				assertRoute(t, ctx, p, tc.wantName, db.WithMaster())
			})
		}
	}
}

type txItem struct {
	ID   uint
	Name string
}

// splitProvider opens a provider with an independently seeded replica.
// Reading ID 1 identifies the pool selected by DBResolver.
func splitProvider(t *testing.T, opts ...gorm.Option) db.Provider {
	t.Helper()
	dir := t.TempDir()
	p, err := db.NewDB(sqlite.Open(filepath.Join(dir, "primary.db")+"?_foreign_keys=on"), opts...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	primary, ok := db.Unwrap(p)
	require.True(t, ok)
	replica, err := gorm.Open(sqlite.Open(filepath.Join(dir, "replica.db")))
	require.NoError(t, err)
	pool, err := replica.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })

	for name, conn := range map[string]*gorm.DB{"primary": primary, "replica": replica} {
		require.NoError(t, conn.AutoMigrate(&txItem{}))
		require.NoError(t, conn.Create(&txItem{ID: 1, Name: name}).Error)
	}
	require.NoError(t, primary.Use(dbresolver.Register(dbresolver.Config{
		Replicas: []gorm.Dialector{sqlite.Dialector{Conn: pool}},
	})))
	return p
}

// assertRoute reads ID 1 from the selected pool and checks its name.
func assertRoute(t *testing.T, ctx context.Context, p db.Provider, want string, opts ...db.Option) {
	t.Helper()
	var row txItem
	require.NoError(t, p.DB(ctx, opts...).First(&row, 1).Error)
	require.Equal(t, want, row.Name)
}
