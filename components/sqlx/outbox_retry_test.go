package sqlx

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mattn/go-sqlite3"
)

// This example belongs to the application that owns both rows. Only its
// dispatcher talks to the broker, after the transaction has finished.
type settlementEvent struct{ operation, event string }

type pendingSettlement struct {
	operation string
	cause     error
}

func (p *pendingSettlement) Error() string {
	return "verify settlement " + p.operation + ": " + p.cause.Error()
}
func (p *pendingSettlement) Unwrap() error { return p.cause }

func saveSettlement(ctx context.Context, db *DB, id settlementEvent, write func(*Tx, settlementEvent) error,
	finish func(*Tx, bool) error, verify func(settlementEvent) (bool, error)) error {
	for attempt := 0; ; attempt++ {
		tx, err := db.BeginTxx(ctx, nil)
		if err != nil {
			return err
		}
		writeErr := write(tx, id)
		endErr := finish(tx, writeErr == nil)
		if endErr != nil {
			committed, err := verify(id)
			if committed && err == nil {
				return nil
			}
			return &pendingSettlement{id.operation, errors.Join(writeErr, endErr, err)}
		}
		var dbErr sqlite3.Error
		if attempt == 0 && errors.As(writeErr, &dbErr) && dbErr.Code == sqlite3.ErrBusy {
			continue
		}
		return writeErr
	}
}

func TestOutboxTransactionRetry(t *testing.T) {
	for _, scenario := range []string{"confirmed rollback", "real write contention", "rollback reply lost", "commit reply lost", "commit reply lost after dispatch"} {
		t.Run(scenario, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settlements.db")
			open := func() *DB {
				db, err := Connect("sqlite3", path+"?_busy_timeout=0")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.Close() })
				return db
			}
			writer, reader := open(), open()
			writer.MustExec("CREATE TABLE settlement(id TEXT PRIMARY KEY); CREATE TABLE outbox(event TEXT PRIMARY KEY, operation TEXT NOT NULL, sent INTEGER DEFAULT 0);")
			id := settlementEvent{"settlement-17", "event-42"}
			var ids []settlementEvent
			var txs []*Tx
			var competing *Tx
			if scenario == "real write contention" {
				competing = reader.MustBegin()
				defer competing.Rollback()
				competing.MustExec("INSERT INTO settlement VALUES ('competing')")
			}
			injectedBusy := sqlite3.Error{Code: sqlite3.ErrBusy}
			write := func(tx *Tx, id settlementEvent) error {
				ids = append(ids, id)
				txs = append(txs, tx)
				if _, err := tx.Exec("INSERT INTO settlement VALUES (?)", id.operation); err != nil {
					return err
				}
				if len(ids) == 1 && (scenario == "confirmed rollback" || scenario == "rollback reply lost") {
					return injectedBusy
				}
				_, err := tx.Exec("INSERT INTO outbox(event,operation) VALUES (?,?)", id.event, id.operation)
				return err
			}
			finish := func(tx *Tx, commit bool) error {
				var err error
				if commit {
					err = tx.Commit()
				} else {
					err = tx.Rollback()
				}
				if err != nil {
					return err
				}
				if !commit && competing != nil {
					return competing.Rollback()
				}
				switch scenario {
				case "commit reply lost after dispatch":
					reader.MustExec("UPDATE outbox SET sent=1 WHERE event=? AND operation=?", id.event, id.operation)
					return io.ErrUnexpectedEOF
				case "commit reply lost", "rollback reply lost":
					return io.ErrUnexpectedEOF
				default:
					return nil
				}
			}
			lookups := 0
			verify := func(id settlementEvent) (bool, error) {
				lookups++
				if scenario == "rollback reply lost" {
					return false, sql.ErrConnDone
				}
				var found bool
				err := reader.Get(&found, "SELECT EXISTS(SELECT 1 FROM outbox JOIN settlement ON settlement.id=outbox.operation WHERE event=? AND operation=?)", id.event, id.operation)
				return found, err
			}
			err := saveSettlement(t.Context(), writer, id, write, finish, verify)
			wantIDs := []settlementEvent{id}
			wantRows, wantLookups := 1, 1
			switch scenario {
			case "confirmed rollback", "real write contention":
				wantIDs = append(wantIDs, id)
				wantLookups = 0
				if len(txs) != 2 || txs[0] == txs[1] {
					t.Fatal("expected two distinct transactions")
				}
			case "rollback reply lost":
				var pending *pendingSettlement
				if !errors.As(err, &pending) || pending.operation != id.operation || !errors.Is(err, injectedBusy) || !errors.Is(err, io.ErrUnexpectedEOF) || !errors.Is(err, sql.ErrConnDone) {
					t.Fatalf("unresolved outcome %v", err)
				}
				wantRows = 0
			}
			if scenario != "rollback reply lost" && err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(ids, wantIDs) || lookups != wantLookups {
				t.Fatalf("attempt IDs %v, authoritative reads %d", ids, lookups)
			}
			wantSent := 0
			if scenario == "commit reply lost after dispatch" {
				wantSent = 1
			}
			for _, query := range []string{"SELECT count(*) FROM settlement", "SELECT count(*) FROM outbox", fmt.Sprintf("SELECT count(*) FROM outbox JOIN settlement ON settlement.id=outbox.operation WHERE event='event-42' AND operation='settlement-17' AND sent=%d", wantSent)} {
				var count int
				if err := reader.Get(&count, query); err != nil || count != wantRows {
					t.Fatalf("%s: count %d, err %v", query, count, err)
				}
			}
		})
	}
}
