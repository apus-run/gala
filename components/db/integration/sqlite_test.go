package integration

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	pure "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/apus-run/gala/components/db"
)

func TestSQLiteBusyBegin(t *testing.T) {
	for _, tc := range []struct {
		name    string
		open    func(string) gorm.Dialector
		options string
	}{
		{"pure", pure.Open, "?_txlock=immediate&_pragma=busy_timeout(0)"},
		{"cgo", sqlite.Open, "?_txlock=immediate&_busy_timeout=0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := filepath.Join(t.TempDir(), "busy.db") + tc.options
			open := func() db.Provider {
				p, err := db.NewDB(tc.open(dsn), &gorm.Config{PrepareStmt: true})
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, p.Close()) })
				return p
			}
			holder, writer := open(), open()
			var busy error
			require.NoError(t, holder.TX(t.Context(), func(ctx context.Context) error {
				// Obtain a real error from this driver for the callback test below.
				tx := writer.DB(ctx).Begin()
				if tx.Error == nil {
					tx.Rollback()
					t.Fatal("second writer acquired a held lock")
				}
				busy = fmt.Errorf("write: %w", tx.Error)
				wait, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
				defer cancel()
				start := time.Now()
				err := writer.TX(wait, func(context.Context) error {
					t.Fatal("callback ran while writer was locked")
					return nil
				})
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Less(t, time.Since(start), time.Second)
				return nil
			}))

			// After BEGIN the same error must never cause a replay.
			calls := 0
			err := writer.TX(t.Context(), func(context.Context) error {
				calls++
				require.Equal(t, 1, calls)
				return busy
			})
			require.ErrorIs(t, err, busy)
			require.Equal(t, 1, calls)
		})
	}
}
