//go:generate sqlc generate -f ../../sqlc.yaml

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/apus-run/gala/components/bdb"
	"github.com/apus-run/gala/components/bdb/driver/sqlite"
	"github.com/apus-run/gala/components/bdb/examples/order/migrations"
	"github.com/apus-run/gala/components/bdb/migrate"
)

const usageError = 2

func main() {
	action := flag.String("action", "migrate-check", "action to run: migrate-check | sqlc | all")
	configPath := flag.String("config", filepath.Join("components", "bdb", "examples", "order", "sqlc.yaml"), "path to sqlc.yaml")
	flag.Parse()

	ctx := context.Background()

	switch *action {
	case "migrate-check":
		verifyMigrations(ctx)
	case "sqlc":
		runSQLC(ctx, *configPath)
	case "all":
		verifyMigrations(ctx)
		runSQLC(ctx, *configPath)
	default:
		fmt.Fprintf(os.Stderr, "unsupported -action=%q (expected migrate-check | sqlc | all)\n", *action)
		os.Exit(usageError)
	}
}

func verifyMigrations(ctx context.Context) {
	tmpDir, err := os.MkdirTemp("", "bdb-order-gen-*")
	if err != nil {
		fatalf("create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	provider, err := bdb.NewDB(ctx, sqlite.New(), "file:"+filepath.Join(tmpDir, "migrate_check.db"))
	if err != nil {
		fatalf("init bdb: %v", err)
	}
	defer provider.Close()

	mg, err := migrate.New(provider, migrations.FS)
	if err != nil {
		fatalf("init migrator: %v", err)
	}
	group, err := mg.Up(ctx)
	if err != nil {
		fatalf("migrate up: %v", err)
	}
	status, err := mg.Status(ctx)
	if err != nil {
		fatalf("migrate status: %v", err)
	}
	fmt.Printf("[order/cmd/gen] migrations verified: applied=%d total=%d unapplied=%d\n",
		len(group.Migrations), len(status), len(status.Unapplied()))
}

func runSQLC(ctx context.Context, configPath string) {
	sqlcBin, err := exec.LookPath("sqlc")
	if err != nil {
		fatalf("sqlc not found in PATH (install via: go install github.com/sqlc-dev/sqlc/cmd/sqlc@latest)")
	}
	cmd := exec.CommandContext(ctx, sqlcBin, "generate", "-f", configPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fatalf("sqlc generate failed: %v", err)
	}
	fmt.Printf("[order/cmd/gen] sqlc generate completed (%s)\n", configPath)
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[order/cmd/gen] "+format+"\n", args...)
	os.Exit(1)
}
