package mocks_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/internal/dbtest"
	"github.com/apus-run/gala/components/db/mocks"
	"github.com/apus-run/gala/components/db/store"
)

func TestStoreUpdateRollsBackWhenProviderRejectsTransaction(t *testing.T) {
	ctx := t.Context()
	backend := dbtest.SplitProvider(t)
	mock := mocks.NewMockProvider(gomock.NewController(t))
	mock.EXPECT().DB(gomock.Any(), gomock.Any()).DoAndReturn(backend.DB).AnyTimes()
	rejected := errors.New("transaction rejected")
	mock.EXPECT().TX(ctx, gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, update func(context.Context) error, opts ...db.Option) error {
			return backend.TX(ctx, func(txCtx context.Context) error {
				dbtest.AssertRoute(t, txCtx, backend, "primary")
				if err := update(txCtx); err != nil {
					return err
				}
				dbtest.AssertRoute(t, txCtx, backend, "updated")
				return rejected
			}, opts...)
		},
	)
	mock.EXPECT().Close().DoAndReturn(backend.Close)
	t.Cleanup(func() { require.NoError(t, mock.Close()) })

	items := store.NewStore[dbtest.TxItem](mock)
	require.ErrorIs(t, items.Update(ctx, &dbtest.TxItem{ID: 1, Name: "updated"}), rejected)

	dbtest.AssertRoute(t, ctx, mock, "primary", db.WithMaster())
	dbtest.AssertRoute(t, ctx, backend, "replica")
}
