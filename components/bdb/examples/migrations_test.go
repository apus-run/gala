package examples_test

import (
	"io/fs"
	"testing"

	"github.com/apus-run/gala/components/bdb"
	"github.com/apus-run/gala/components/bdb/driver/sqlite"
	ledger "github.com/apus-run/gala/components/bdb/examples/ledger/migrations"
	order "github.com/apus-run/gala/components/bdb/examples/order/migrations"
	"github.com/apus-run/gala/components/bdb/migrate"
)

func TestExampleMigrationRoundTrip(t *testing.T) {
	t.Parallel()
	for name, files := range map[string]fs.FS{"ledger": ledger.FS, "order": order.FS} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			p, err := bdb.NewDB(ctx, sqlite.New(), ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			m, err := migrate.New(p, files)
			if err != nil {
				t.Fatal(err)
			}
			group, err := m.Up(ctx)
			if err != nil || group.IsZero() {
				t.Fatalf("initial migration: %v, %v", group, err)
			}
			if _, err := m.Down(ctx); err != nil {
				t.Fatal(err)
			}
			if retry, err := m.Up(ctx); err != nil || len(retry.Migrations) != len(group.Migrations) {
				t.Fatalf("reapply migration: %v, %v", retry, err)
			}
		})
	}
}
