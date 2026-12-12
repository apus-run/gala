package dbtest_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/internal/dbtest"
)

func TestSplitProviderIsolatesPrimaryAndReplica(t *testing.T) {
	p := dbtest.SplitProvider(t)
	ctx := t.Context()
	dbtest.AssertRoute(t, ctx, p, "replica")
	dbtest.AssertRoute(t, ctx, p, "primary", db.WithMaster())

	tracked := db.TrackWrites(ctx)
	require.NoError(t, p.TX(tracked, func(tx context.Context) error {
		dbtest.AssertRoute(t, tx, p, "primary")
		return p.DB(tx).Model(&dbtest.TxItem{}).Where("id = ?", 1).Update("name", "committed").Error
	}))
	dbtest.AssertRoute(t, tracked, p, "committed")
	dbtest.AssertRoute(t, ctx, p, "replica")
	dbtest.AssertRoute(t, ctx, p, "committed", db.WithMaster())
}
