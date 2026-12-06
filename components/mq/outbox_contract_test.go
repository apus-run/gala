package mq_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apus-run/gala/components/mq"
)

// The business database and the broker's acknowledgement log are independent
// files. Only this contract test needs the sqlite3 command line client.
func sqliteCommand(t *testing.T, db string, args ...string) *exec.Cmd {
	t.Helper()
	bin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("install sqlite3 to run the outbox crash contract")
	}
	return exec.CommandContext(t.Context(), bin, append([]string{"-batch", "-bail", db}, args...)...)
}

func sqlRun(t *testing.T, db, sql string) string {
	t.Helper()
	out, err := sqliteCommand(t, db, sql).CombinedOutput()
	if err != nil {
		t.Fatalf("sqlite3: %s: %v", out, err)
	}
	return strings.TrimSpace(string(out))
}

func sqlString(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

// Kill the connection-owning process once its transaction is durably committed,
// while its input is still open and it cannot execute the next instruction.
func crashAtCheckpoint(t *testing.T, db, sql string) {
	t.Helper()
	cmd := sqliteCommand(t, db)
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	if _, err = io.WriteString(input, sql+"\n.print checkpoint\n"); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(output).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "checkpoint" {
		t.Fatalf("checkpoint %q, err %v", line, err)
	}
}

func TestOutboxCrashBeforeSendAndBeforeMark(t *testing.T) {
	dir := t.TempDir()
	business := filepath.Join(dir, "business.db")
	broker := filepath.Join(dir, "broker.db")
	ledger := filepath.Join(dir, "downstream.db")
	sqlRun(t, business, `CREATE TABLE settlements(id TEXT PRIMARY KEY);
CREATE TABLE outbox(event_id TEXT PRIMARY KEY, topic TEXT, body TEXT, props TEXT, sent INTEGER DEFAULT 0);`)
	sqlRun(t, broker, `CREATE TABLE deliveries(id INTEGER PRIMARY KEY, topic TEXT, body TEXT, props TEXT);`)
	sqlRun(t, ledger, `CREATE TABLE effects(idempotency_key TEXT PRIMARY KEY);`)
	now := time.Now().UTC()
	policy := mq.ReplayPolicy{Retention: 24 * time.Hour, Margin: time.Minute}
	deadline := policy.Deadline(now, time.Time{})
	var tx strings.Builder
	tx.WriteString("BEGIN; INSERT INTO settlements VALUES ('settlement-1');\n")
	for _, event := range []string{"E1", "E2"} {
		op := mq.Operation{ID: "settlement-1", EventID: event, CreatedAt: now}
		op.Deadlines = map[string]time.Time{
			mustStepKey(t, op, "billing", "notify", mq.PerEvent):      deadline,
			mustStepKey(t, op, "billing", "receipt", mq.PerOperation): deadline,
		}
		m := mq.NewMessage("settled", []byte("order-42"))
		if err := op.WriteTo(m); err != nil {
			t.Fatal(err)
		}
		props, err := json.Marshal(m.Properties)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&tx, "INSERT INTO outbox(event_id,topic,body,props) VALUES (%s,%s,%s,%s);\n", sqlString(event), sqlString(m.Topic), sqlString(string(m.Body)), sqlString(string(props)))
	}
	tx.WriteString("COMMIT;")
	crashAtCheckpoint(t, business, tx.String())
	if got := sqlRun(t, business, "SELECT count(*) FROM settlements; SELECT count(*) FROM outbox WHERE sent=0;"); got != "1\n2" {
		t.Fatal("business and outbox commit", got)
	}
	if got := sqlRun(t, broker, "SELECT count(*) FROM deliveries;"); got != "0" {
		t.Fatal("unexpected pre-send delivery", got)
	}

	// Snapshot a committed batch. The append simulates broker acceptance in an
	// independent transaction. Mark only the acknowledged batch, by event ID.
	publish := "ATTACH " + sqlString(broker) + " AS broker;" + `
CREATE TEMP TABLE batch AS SELECT * FROM outbox WHERE sent=0;
INSERT INTO broker.deliveries(topic,body,props) SELECT topic,body,props FROM batch ORDER BY event_id;`
	crashAtCheckpoint(t, business, publish)
	if got := sqlRun(t, broker, "SELECT count(*) FROM deliveries"); got != "2" {
		t.Fatal("missing broker acknowledgements", got)
	}
	if got := sqlRun(t, business, "SELECT count(*) FROM outbox WHERE sent=0"); got != "2" {
		t.Fatal("premature sent marker", got)
	}
	mark := "UPDATE outbox SET sent=1 WHERE event_id IN (SELECT event_id FROM batch);"
	sqlRun(t, business, publish+mark)
	sqlRun(t, business, publish+mark) // another restart finds no pending rows
	raw := sqlRun(t, broker, `SELECT json_group_array(json_object('id',id,'topic',topic,'body',body,'props',json(props)))
FROM (SELECT * FROM deliveries ORDER BY id);`)
	var deliveries []struct {
		ID          int
		Topic, Body string
		Props       map[string]string
	}
	if err := json.Unmarshal([]byte(raw), &deliveries); err != nil {
		t.Fatal(err)
	}
	if len(deliveries) != 4 {
		t.Fatalf("deliveries %d", len(deliveries))
	}

	var calls int
	for i, d := range deliveries {
		msg := mq.MessageExt{MsgID: fmt.Sprint(d.ID), Message: mq.Message{Topic: d.Topic, Body: []byte(d.Body), Properties: d.Props}}
		op, err := mq.ReadOperation(&msg)
		wantEvent := []string{"E1", "E2"}[i%2]
		if err != nil || d.ID != i+1 || d.Topic != "settled" || d.Body != "order-42" || op.ID != "settlement-1" || op.EventID != wantEvent {
			t.Fatalf("delivery %v, op %v, err %v", d, op, err)
		}
		for _, key := range []string{
			mustStepKey(t, op, "billing", "notify", mq.PerEvent),
			mustStepKey(t, op, "billing", "receipt", mq.PerOperation),
		} {
			if !op.Deadlines[key].Equal(deadline) || !policy.CanStart(op, key) {
				t.Fatalf("lost start window for %s", key)
			}
			calls++
			sqlRun(t, ledger, "INSERT INTO effects VALUES ("+sqlString(key)+") ON CONFLICT DO NOTHING;")
		}
	}
	if got := sqlRun(t, ledger, "SELECT count(*) FROM effects"); got != "3" || calls != 8 {
		t.Fatalf("durable effects=%s calls=%d", got, calls)
	}
	for _, e := range []string{"E1", "E2"} {
		op := mq.Operation{ID: "settlement-1", EventID: e}
		for name, scope := range map[string]mq.StepScope{"notify": mq.PerEvent, "receipt": mq.PerOperation} {
			key, err := op.StepKey("billing", name, scope)
			if err != nil {
				t.Fatal(err)
			}
			if got := sqlRun(t, ledger, "SELECT count(*) FROM effects WHERE idempotency_key="+sqlString(key)); got != "1" {
				t.Fatal("missing effect", name, e)
			}
		}
	}
}

func TestOutboxPagingByEventID(t *testing.T) {
	for _, tc := range []struct {
		name        string
		appendPages bool
	}{
		{"acknowledged rows leave the pending set", false},
		{"new arrivals and uncertain acknowledgement", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := filepath.Join(t.TempDir(), "outbox.db")
			sqlRun(t, db, `CREATE TABLE outbox(event_id TEXT PRIMARY KEY, operation_id TEXT NOT NULL, sent INTEGER DEFAULT 0);
INSERT INTO outbox(event_id,operation_id) VALUES
('E01','op-1'),('E02','settlement-42'),('E03','op-3'),('E04','op-4'),('E05','op-5');`)

			// Each sqlRun opens a separate connection. Inserts commit between page reads.
			scanRound := func(round int) []string {
				upper := sqlRun(t, db, "SELECT MAX(event_id) FROM outbox WHERE sent=0")
				last := ""
				var pages []string
				for {
					query := `SELECT event_id AS EventID, operation_id AS ID FROM outbox
WHERE sent=0 AND event_id > ` + sqlString(last) + " AND event_id <= " + sqlString(upper) + " ORDER BY event_id LIMIT 2"
					raw := sqlRun(t, db, "SELECT json_group_array(json_object('EventID',EventID,'ID',ID)) FROM ("+query+")")
					var attempts []mq.Operation
					if err := json.Unmarshal([]byte(raw), &attempts); err != nil {
						t.Fatal(err)
					}
					if len(attempts) == 0 {
						return pages
					}
					if round == 1 && len(pages) == 3 {
						t.Fatalf("first round read a fourth page starting at %s", attempts[0].EventID)
					}
					var ids []string
					for _, op := range attempts {
						ids = append(ids, op.EventID)
						if op.EventID == "E02" {
							if op.ID != "settlement-42" {
								t.Fatalf("round %d sent E02 with operation ID %q", round, op.ID)
							}
							if tc.appendPages && round == 1 {
								continue // Broker outcome unknown. Keep the event pending.
							}
						}
						sqlRun(t, db, "UPDATE outbox SET sent=1 WHERE event_id="+sqlString(op.EventID))
					}
					last = attempts[len(attempts)-1].EventID
					pages = append(pages, strings.Join(ids, "/"))
					if tc.appendPages && round == 1 {
						if len(pages) == 1 {
							sqlRun(t, db, "INSERT INTO outbox(event_id,operation_id) VALUES ('E00','late')")
						}
						next := 6 + 2*(len(pages)-1)
						sqlRun(t, db, fmt.Sprintf("INSERT INTO outbox(event_id,operation_id) VALUES ('E%02d','new'),('E%02d','new')", next, next+1))
					}
				}
			}
			if got := scanRound(1); !slices.Equal(got, []string{"E01/E02", "E03/E04", "E05"}) {
				t.Fatalf("first round pages %v", got)
			}
			var want []string
			if tc.appendPages {
				want = []string{"E00/E02", "E06/E07", "E08/E09", "E10/E11"}
			}
			if got := scanRound(2); !slices.Equal(got, want) {
				t.Fatalf("second round pages %v, want %v", got, want)
			}
		})
	}
}

func TestAfterCommitNotificationSavepoints(t *testing.T) {
	for _, tc := range []struct {
		name, finishInner, finishOuter, sent, committed string
		failSend                                        bool
	}{
		{"outer rollback", "RELEASE item", "ROLLBACK", "", "0", false},
		{"inner rollback", "ROLLBACK TO item; RELEASE item", "COMMIT", "outer", "1", false},
		{"send fails after commit", "RELEASE item", "COMMIT", "", "1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := filepath.Join(t.TempDir(), "app.db")
			broker := filepath.Join(t.TempDir(), "broker.db")
			sqlRun(t, broker, "CREATE TABLE received(name TEXT);")
			if tc.failSend {
				sqlRun(t, broker, "CREATE TRIGGER unavailable BEFORE INSERT ON received BEGIN SELECT RAISE(ABORT, 'broker unavailable'); END;")
			}
			// This application's list of pending notifications is connection-local.
			// A savepoint rollback discards the registrations made inside it.
			afterCommit := sqlRun(t, db, `CREATE TABLE orders(id INTEGER PRIMARY KEY);
CREATE TEMP TABLE notifications(name TEXT);
BEGIN;
INSERT INTO orders VALUES (1);
INSERT INTO notifications VALUES ('outer');
SAVEPOINT item;
INSERT INTO notifications VALUES ('inner');`+tc.finishInner+";"+tc.finishOuter+"; SELECT name FROM notifications ORDER BY rowid;")
			var sendErr error
			if afterCommit != "" {
				for _, name := range strings.Split(afterCommit, "\n") {
					sendErr = sqliteCommand(t, broker, "INSERT INTO received VALUES ("+sqlString(name)+")").Run()
					if sendErr != nil {
						break
					}
				}
			}
			if (sendErr != nil) != tc.failSend || sqlRun(t, db, "SELECT count(*) FROM orders") != tc.committed ||
				sqlRun(t, broker, "SELECT name FROM received ORDER BY rowid") != tc.sent {
				t.Fatalf("pending notifications %q, send error %v", afterCommit, sendErr)
			}
		})
	}
}
