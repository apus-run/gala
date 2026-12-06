// Package dbtest provides SQLite primary and replica fixtures for database tests.
package dbtest

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/apus-run/gala/components/db"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/plugin/dbresolver"
)

// TxItem is the fixture row in the tx_items table on both databases.
type TxItem struct {
	ID   uint
	Name string
}

// SplitProvider opens a provider with an independently seeded replica.
// Reading ID 1 identifies the pool selected by DBResolver.
func SplitProvider(t *testing.T, opts ...gorm.Option) db.Provider {
	t.Helper()
	dir := t.TempDir()
	replica := sqlite.Open(filepath.Join(dir, "replica.db"))
	p, err := db.NewDB(sqlite.Open(filepath.Join(dir, "primary.db")+"?_foreign_keys=on"), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	rep, err := gorm.Open(replica)
	if err != nil {
		t.Fatal(err)
	}
	repPool, err := rep.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repPool.Close() })
	root, _ := db.Unwrap(p)
	for _, seed := range []struct {
		g    *gorm.DB
		name string
	}{{root, "primary"}, {rep, "replica"}} {
		if err := seed.g.AutoMigrate(&TxItem{}); err != nil {
			t.Fatal(err)
		}
		if err := seed.g.Create(&TxItem{ID: 1, Name: seed.name}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := root.Use(dbresolver.Register(dbresolver.Config{
		Replicas: []gorm.Dialector{sqlite.Dialector{Conn: repPool}},
	})); err != nil {
		t.Fatal(err)
	}
	return p
}

// AssertRoute reads ID 1 from the selected pool and checks its name.
func AssertRoute(t *testing.T, ctx context.Context, p db.Provider, want string, opts ...db.Option) {
	t.Helper()
	var row TxItem
	if err := p.DB(ctx, opts...).First(&row, 1).Error; err != nil {
		t.Fatal(err)
	}
	if row.Name != want {
		t.Fatalf("read returned %q, want %q", row.Name, want)
	}
}
