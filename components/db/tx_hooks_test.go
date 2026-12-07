package db

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestAfterCommit_OutsideTransaction(t *testing.T) {
	called := false
	err := AfterCommit(t.Context(), func(ctx context.Context) error {
		called = true
		return nil
	})
	require.NoError(t, err)
	require.True(t, called)

	want := errors.New("boom")
	err = AfterCommit(t.Context(), func(context.Context) error { return want })
	require.Same(t, want, err)
	require.NoError(t, AfterCommit(t.Context(), nil))
}

func TestAfterCommit_OrderAndOutsideContext(t *testing.T) {
	p := openTxDB(t)
	type valKey struct{}
	ctx := context.WithValue(t.Context(), valKey{}, "keep")

	var events []string
	err := p.TX(ctx, func(txCtx context.Context) error {
		require.NoError(t, p.DB(txCtx).Create(&txItem{Name: "committed"}).Error)
		require.NoError(t, AfterCommit(txCtx, func(cbCtx context.Context) error {
			events = append(events, "first")
			require.Equal(t, "keep", cbCtx.Value(valKey{}))
			// Hook receives Outside(ctx), so queries run outside the ended tx and see committed rows.
			var count int64
			require.NoError(t, p.DB(cbCtx).Model(&txItem{}).Count(&count).Error)
			require.Equal(t, int64(1), count)
			return nil
		}))
		require.NoError(t, AfterCommit(txCtx, func(cbCtx context.Context) error {
			events = append(events, "second")
			// Starting a new transaction inside AfterCommit works cleanly.
			return p.TX(cbCtx, func(innerCtx context.Context) error {
				return p.DB(innerCtx).Create(&txItem{Name: "from-hook"}).Error
			})
		}))
		// Hooks must not run before commit.
		require.Empty(t, events)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{"first", "second"}, events)

	var names []string
	require.NoError(t, p.DB(ctx).Order("id").Model(&txItem{}).Pluck("name", &names).Error)
	require.Equal(t, []string{"committed", "from-hook"}, names)
}

func TestAfterCommit_RollbackDiscardsHooks(t *testing.T) {
	p := openTxDB(t)
	called := false
	rollbackErr := errors.New("abort")

	err := p.TX(t.Context(), func(txCtx context.Context) error {
		require.NoError(t, p.DB(txCtx).Create(&txItem{Name: "rolled-back"}).Error)
		require.NoError(t, AfterCommit(txCtx, func(context.Context) error {
			called = true
			return nil
		}))
		return rollbackErr
	})
	require.ErrorIs(t, err, rollbackErr)
	require.False(t, called)
}

func TestAfterCommit_PanicDiscardsHooks(t *testing.T) {
	p := openTxDB(t)
	called := false

	require.PanicsWithValue(t, "unexpected", func() {
		_ = p.TX(t.Context(), func(txCtx context.Context) error {
			require.NoError(t, p.DB(txCtx).Create(&txItem{Name: "panicked"}).Error)
			require.NoError(t, AfterCommit(txCtx, func(context.Context) error {
				called = true
				return nil
			}))
			panic("unexpected")
		})
	})
	require.False(t, called)

	var count int64
	require.NoError(t, p.DB(t.Context()).Model(&txItem{}).Count(&count).Error)
	require.Zero(t, count)
}

func TestAfterCommit_NestedSavepoints(t *testing.T) {
	p := openTxDB(t)
	ctx := t.Context()

	t.Run("inner commit bubbles to outer, inner rollback discarded", func(t *testing.T) {
		var ran []string
		err := p.TX(ctx, func(outerCtx context.Context) error {
			require.NoError(t, AfterCommit(outerCtx, func(context.Context) error {
				ran = append(ran, "outer-1")
				return nil
			}))

			// Inner savepoint succeeds -> hooks wait for outer commit.
			require.NoError(t, p.TX(outerCtx, func(innerCtx context.Context) error {
				return AfterCommit(innerCtx, func(context.Context) error {
					ran = append(ran, "inner-ok")
					return nil
				})
			}))
			require.Empty(t, ran, "inner savepoint hooks must not fire before outer commit")

			// Inner savepoint fails -> hooks discarded.
			_ = p.TX(outerCtx, func(innerCtx context.Context) error {
				require.NoError(t, AfterCommit(innerCtx, func(context.Context) error {
					ran = append(ran, "inner-fail")
					return nil
				}))
				return errors.New("savepoint rollback")
			})

			require.NoError(t, AfterCommit(outerCtx, func(context.Context) error {
				ran = append(ran, "outer-2")
				return nil
			}))
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, []string{"outer-1", "inner-ok", "outer-2"}, ran)
	})

	t.Run("outer rollback discards committed inner hooks", func(t *testing.T) {
		called := false
		err := p.TX(ctx, func(outerCtx context.Context) error {
			require.NoError(t, p.TX(outerCtx, func(innerCtx context.Context) error {
				return AfterCommit(innerCtx, func(context.Context) error {
					called = true
					return nil
				})
			}))
			return errors.New("outer fails")
		})
		require.Error(t, err)
		require.False(t, called)
	})
}

func TestAfterCommit_CallbackErrorsJoined(t *testing.T) {
	p := openTxDB(t)
	errA := errors.New("hook A failed")
	errB := errors.New("hook B failed")
	var ran []string

	err := p.TX(t.Context(), func(txCtx context.Context) error {
		require.NoError(t, p.DB(txCtx).Create(&txItem{Name: "durable"}).Error)
		require.NoError(t, AfterCommit(txCtx, func(context.Context) error {
			ran = append(ran, "A")
			return errA
		}))
		require.NoError(t, AfterCommit(txCtx, func(context.Context) error {
			ran = append(ran, "B")
			return errB
		}))
		return nil
	})
	require.Equal(t, []string{"A", "B"}, ran)
	require.ErrorIs(t, err, ErrAfterCommit)
	require.ErrorIs(t, err, errA)
	require.ErrorIs(t, err, errB)
	require.ErrorContains(t, err, ErrAfterCommit.Error())
	require.ErrorContains(t, err, errA.Error())
	require.ErrorContains(t, err, errB.Error())

	// Database write must still be committed.
	var count int64
	require.NoError(t, p.DB(t.Context()).Model(&txItem{}).Count(&count).Error)
	require.Equal(t, int64(1), count)
}

func TestOutside_StripsTransaction(t *testing.T) {
	// Use a file-backed sqlite DB with WAL so a read outside TX can run concurrently
	// on a separate connection and observe snapshot isolation (0 uncommitted rows).
	path := filepath.Join(t.TempDir(), "outside.db") + "?_journal_mode=WAL&_busy_timeout=5000"
	p, err := NewDB(sqlite.Open(path))
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	require.NoError(t, p.DB(t.Context()).AutoMigrate(&txItem{}))

	type valKey struct{}
	ctx := context.WithValue(t.Context(), valKey{}, "v")

	err = p.TX(ctx, func(txCtx context.Context) error {
		require.NoError(t, p.DB(txCtx).Create(&txItem{Name: "inside"}).Error)

		var inTxCount int64
		require.NoError(t, p.DB(txCtx).Model(&txItem{}).Count(&inTxCount).Error)
		require.Equal(t, int64(1), inTxCount)

		outCtx := Outside(txCtx)
		require.Equal(t, "v", outCtx.Value(valKey{}))

		// Outside(txCtx) queries on a separate connection outside the transaction.
		var outTxCount int64
		require.NoError(t, p.DB(outCtx).Model(&txItem{}).Count(&outTxCount).Error)
		require.Zero(t, outTxCount)

		// AfterCommit on Outside(txCtx) runs immediately rather than waiting for TX.
		ranImmediately := false
		require.NoError(t, AfterCommit(outCtx, func(context.Context) error {
			ranImmediately = true
			return nil
		}))
		require.True(t, ranImmediately)

		return errors.New("rollback tx")
	})
	require.Error(t, err)

	var finalCount int64
	require.NoError(t, p.DB(ctx).Model(&txItem{}).Count(&finalCount).Error)
	require.Zero(t, finalCount)
}

func TestEndedTransactionContext(t *testing.T) {
	p := openTxDB(t)
	var staleCtx context.Context

	require.NoError(t, p.TX(t.Context(), func(txCtx context.Context) error {
		staleCtx = txCtx
		return nil
	}))

	// Querying on an ended tx context fails with ErrTransactionEnded.
	var count int64
	err := p.DB(staleCtx).Model(&txItem{}).Count(&count).Error
	require.ErrorIs(t, err, ErrTransactionEnded)

	// Registering AfterCommit on an ended tx context fails with ErrTransactionEnded.
	err = AfterCommit(staleCtx, func(context.Context) error { return nil })
	require.ErrorIs(t, err, ErrTransactionEnded)

	// Starting a nested TX on an ended tx context fails with ErrTransactionEnded.
	err = p.TX(staleCtx, func(context.Context) error { return nil })
	require.ErrorIs(t, err, ErrTransactionEnded)
}

func TestAsCommitted_RollbackTestIsolation(t *testing.T) {
	p := openTxDB(t)
	raw, ok := Unwrap(p)
	require.True(t, ok)

	testTx := raw.Begin()
	require.NoError(t, testTx.Error)
	t.Cleanup(func() { _ = testTx.Rollback().Error })

	testDB := AsCommitted(testTx)
	ctx := t.Context()

	var observedCount int64
	err := testDB.TX(ctx, func(txCtx context.Context) error {
		require.NoError(t, testDB.DB(txCtx).Create(&txItem{Name: "in-test-tx"}).Error)
		return AfterCommit(txCtx, func(cbCtx context.Context) error {
			// Outside(ctx) inside AsCommitted still queries against testTx, seeing the uncommitted row.
			return testDB.DB(cbCtx).Model(&txItem{}).Count(&observedCount).Error
		})
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), observedCount)

	// Rolled-back inner TX discards its hooks and rows.
	discarded := false
	err = testDB.TX(ctx, func(txCtx context.Context) error {
		require.NoError(t, testDB.DB(txCtx).Create(&txItem{Name: "inner-rolled-back"}).Error)
		require.NoError(t, AfterCommit(txCtx, func(context.Context) error {
			discarded = true
			return nil
		}))
		return errors.New("fail inner")
	})
	require.Error(t, err)
	require.False(t, discarded)

	var inTestCount int64
	require.NoError(t, testDB.DB(ctx).Model(&txItem{}).Count(&inTestCount).Error)
	require.Equal(t, int64(1), inTestCount)

	// Close on AsCommitted is a no-op and must not close the underlying pool.
	require.NoError(t, testDB.Close())

	// Roll back the test transaction and verify the real database has zero rows.
	require.NoError(t, testTx.Rollback().Error)
	var realCount int64
	require.NoError(t, p.DB(ctx).Model(&txItem{}).Count(&realCount).Error)
	require.Zero(t, realCount)
}

func TestAfterCommit_ExternalTransaction(t *testing.T) {
	p := openTxDB(t)
	external := p.DB(t.Context()).Begin()
	require.NoError(t, external.Error)
	defer external.Rollback()

	called := false
	err := p.TX(t.Context(), func(ctx context.Context) error {
		return p.TX(ctx, func(nested context.Context) error {
			return AfterCommit(nested, func(context.Context) error {
				called = true
				return nil
			})
		})
	}, WithTransaction(external))
	require.ErrorIs(t, err, ErrUnmanagedTransaction)
	require.False(t, called)
}

func TestAfterCommit_InterleavedRegistrations(t *testing.T) {
	p := openTxDB(t)
	var calls []string
	type key struct{}
	require.NoError(t, p.TX(t.Context(), func(outer context.Context) error {
		register := func(ctx context.Context, label string) error {
			return AfterCommit(context.WithValue(ctx, key{}, label), func(ctx context.Context) error {
				calls = append(calls, ctx.Value(key{}).(string))
				return nil
			})
		}
		return p.TX(outer, func(inner context.Context) error {
			require.NoError(t, register(inner, "first"))
			return register(outer, "second")
		})
	}))
	require.Equal(t, []string{"first", "second"}, calls)
}

func TestAfterCommit_IndependentProviderError(t *testing.T) {
	outer := openTxDB(t)
	inner, err := NewDB(sqlite.Open(filepath.Join(t.TempDir(), "independent.db")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = inner.Close() })
	err = outer.TX(t.Context(), func(ctx context.Context) error {
		require.NoError(t, outer.DB(ctx).Create(&txItem{Name: "rolled back"}).Error)
		return inner.TX(ctx, func(ctx context.Context) error {
			return AfterCommit(ctx, func(context.Context) error { return errors.New("notify failed") })
		})
	})
	var committed *AfterCommitError
	require.ErrorAs(t, err, &committed)
	require.Same(t, inner, committed.Prov)
	var n int64
	require.NoError(t, outer.DB(t.Context()).Model(&txItem{}).Count(&n).Error)
	require.Zero(t, n)
}

func TestGORMNestedSavepointHooks(t *testing.T) {
	p := openTxDB(t)
	var calls []string
	register := func(ctx context.Context, name string) error {
		return AfterCommit(ctx, func(context.Context) error {
			calls = append(calls, name)
			return nil
		})
	}
	require.NoError(t, p.TX(t.Context(), func(ctx context.Context) error {
		q := p.DB(ctx)
		require.NoError(t, q.Transaction(func(tx *gorm.DB) error {
			return register(tx.Statement.Context, "first")
		}))
		require.PanicsWithValue(t, "abort", func() {
			_ = q.Transaction(func(tx *gorm.DB) error {
				// A successful child still belongs to this enclosing savepoint.
				require.NoError(t, p.TX(tx.Statement.Context, func(child context.Context) error {
					return register(child, "discard")
				}))
				panic("abort")
			})
		})
		require.Empty(t, calls)
		return register(ctx, "last")
	}))
	require.Equal(t, []string{"first", "last"}, calls)
}

func TestMissingTransactionContext(t *testing.T) {
	var absent context.Context
	require.Equal(t, context.Background(), Outside(absent))
	tracked := TrackWrites(absent)
	require.Same(t, tracked, Outside(tracked))
	require.NoError(t, AfterCommit(absent, func(ctx context.Context) error {
		require.Equal(t, context.Background(), ctx)
		return nil
	}))

	p := openTxDB(t)
	require.NoError(t, p.TX(absent, func(ctx context.Context) error {
		return p.DB(ctx).Create(&txItem{Name: "committed"}).Error
	}))
	var got txItem
	require.NoError(t, p.DB(absent).First(&got).Error)
	require.Equal(t, "committed", got.Name)
}

func TestTXWithIndependentConnectionCommitsItsOwnHooks(t *testing.T) {
	p := openTxDB(t)
	other := openTxDB(t, "_other")
	rollback := errors.New("abort outer transaction")
	called := false
	err := p.TX(t.Context(), func(outer context.Context) error {
		require.NoError(t, p.TX(outer, func(inner context.Context) error {
			require.NoError(t, p.DB(inner).Create(&txItem{Name: "independent"}).Error)
			return AfterCommit(inner, func(context.Context) error {
				called = true
				return nil
			})
		}, WithTransaction(other.DB(t.Context()))))
		require.True(t, called)
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	var got txItem
	require.NoError(t, other.DB(t.Context()).First(&got).Error)
	require.Equal(t, "independent", got.Name)
}
