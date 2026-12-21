package bdb

import (
	"database/sql"
	"errors"
	"reflect"
)

var (
	// ErrNotFound indicates no matching row was found.
	ErrNotFound = errors.New("bdb: record not found")
	// ErrDuplicateKey indicates a unique or primary key constraint violation.
	ErrDuplicateKey = errors.New("bdb: duplicate key violation")
	// ErrForeignKey indicates a foreign key constraint violation.
	ErrForeignKey = errors.New("bdb: foreign key violation")
	// ErrReadOnlyTx indicates a writable transaction was requested inside a read-only transaction.
	ErrReadOnlyTx = errors.New("bdb: cannot start writable tx inside read-only tx")
	// ErrTransactionEnded indicates a transaction context was reused after its callback returned.
	ErrTransactionEnded = errors.New("bdb: transaction has already ended")
	// ErrAfterCommit indicates the database transaction committed, but an AfterCommit hook failed.
	ErrAfterCommit = errors.New("bdb: after-commit callback failed")
	// ErrRetryable indicates a transient serialization failure, deadlock, or busy lock.
	ErrRetryable = errors.New("bdb: retryable database error")
)

// IsNotFound reports whether err represents a missing row (ErrNotFound or sql.ErrNoRows).
func IsNotFound(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, sql.ErrNoRows)
}

// IsDuplicateKey reports a unique or primary key violation anywhere in err.
func IsDuplicateKey(err error) bool {
	return errors.Is(err, ErrDuplicateKey) || matchesDriverError(err, ErrDuplicateKey)
}

// IsForeignKey reports a foreign key violation anywhere in err.
func IsForeignKey(err error) bool {
	return errors.Is(err, ErrForeignKey) || matchesDriverError(err, ErrForeignKey)
}

// IsRetryable reports transient database errors. A failed post-commit hook
// must never cause the transaction that already committed to be replayed.
func IsRetryable(err error) bool {
	if errors.Is(err, ErrAfterCommit) {
		return false
	}
	return errors.Is(err, ErrRetryable) || matchesDriverError(err, ErrRetryable)
}

// errors.As stops at the first error of a given driver type. Check every
// code, including siblings joined with a rollback or cleanup error.
func matchesDriverError(err, target error) bool {
	for err != nil {
		if errors.Is(driverErrorKind(err), target) {
			return true
		}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			for _, child := range joined.Unwrap() {
				if matchesDriverError(child, target) {
					return true
				}
			}
			return false
		}
		err = errors.Unwrap(err)
	}
	return false
}

const (
	sqlitePrimaryMask     = 0xff
	sqliteBusy            = 5
	sqliteLocked          = 6
	sqliteConstraint      = 19
	sqliteForeignKey      = 787
	sqlitePrimaryKey      = 1555
	sqliteUnique          = 2067
	mysqlDuplicate        = 1062
	mysqlDeadlock         = 1213
	mysqlLockTimeout      = 1205
	mysqlRowReferenced    = 1451
	mysqlMissingReference = 1452
)

func driverErrorKind(err error) error {
	switch e := err.(type) { //nolint:errorlint // matchesDriverError already visits each node of the error tree.
	case interface{ SQLState() string }:
		switch e.SQLState() {
		case "23505":
			return ErrDuplicateKey
		case "23503":
			return ErrForeignKey
		case "40001", "40P01":
			return ErrRetryable
		}
	case interface{ Code() int }:
		code := e.Code()
		switch code {
		case sqliteUnique, sqlitePrimaryKey:
			return ErrDuplicateKey
		case sqliteForeignKey:
			return ErrForeignKey
		}
		if low := code & sqlitePrimaryMask; low == sqliteBusy || low == sqliteLocked {
			return ErrRetryable
		}
	default:
		// go-sql-driver/mysql exposes Number as a field. Keep the driver
		// dependency in its own module.
		v := reflect.Indirect(reflect.ValueOf(err))
		if v.Kind() != reflect.Struct || v.Type().Name() != "MySQLError" {
			return nil
		}
		num := v.FieldByName("Number")
		if !num.CanUint() {
			return nil
		}
		switch num.Uint() {
		case mysqlDuplicate:
			return ErrDuplicateKey
		case mysqlRowReferenced, mysqlMissingReference:
			return ErrForeignKey
		case mysqlDeadlock, mysqlLockTimeout:
			return ErrRetryable
		}
	}
	return nil
}
