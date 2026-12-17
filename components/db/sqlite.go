package db

import (
	"context"
	"errors"
	"reflect"
	"time"

	"github.com/apus-run/gala/components/retry"
	"github.com/apus-run/gala/components/retry/strategy"
	"gorm.io/gorm"
)

// Retry a busy SQLite BEGIN only. Neither the callback nor COMMIT is
// replayable. The lock budget must not shorten the transaction context.
func sqliteTransaction(ctx context.Context, session *gorm.DB, fn func(*gorm.DB) error) error {
	until := time.Now().Add(3 * time.Second)
	started := false
	shouldRetry := func(err error) bool {
		return !started && time.Now().Before(until) && sqliteBusy(err)
	}
	wait := strategy.NewFixedIntervalRetryStrategy(5*time.Millisecond, 0)
	return retry.RetryWhen(ctx, wait, shouldRetry, func() error {
		return session.Transaction(func(tx *gorm.DB) error {
			started = true
			return fn(tx)
		})
	})
}

func sqliteBusy(err error) bool {
	const busy = 5 // SQLITE_BUSY, the low byte of an extended result code.
	for ; err != nil; err = errors.Unwrap(err) {
		if e, ok := err.(interface{ Code() int }); ok {
			return e.Code()&0xff == busy
		}
		// mattn/go-sqlite3 exposes Code as a field. Importing its error
		// type here would register the driver in every Gala DB application.
		v := reflect.Indirect(reflect.ValueOf(err))
		if v.Kind() == reflect.Struct && v.Type().PkgPath() == "github.com/mattn/go-sqlite3" && v.Type().Name() == "Error" {
			code := v.FieldByName("Code")
			return code.CanInt() && code.Int() == busy
		}
	}
	return false
}
