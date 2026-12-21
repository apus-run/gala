package bdb

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uptrace/bun/schema"
)

func TestLogHookExplicitFields(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		opts LogHookOptions
		want string
	}{
		{"metadata", LogHookOptions{}, "error.type"},
		{"sql", LogHookOptions{LogSQL: true, MaxQueryLen: 6}, "SELECT...(truncated)"},
		{"args", LogHookOptions{LogArgs: true}, "bound-value"},
		{"error", LogHookOptions{LogErrorText: true}, "driver-detail"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			hook := NewLogHook(slog.New(slog.NewTextHandler(&buf, nil)), tc.opts)
			hook.AfterQuery(t.Context(), &QueryEvent{
				Query: "SELECT 'inline-value'",
				Args:  []driver.NamedValue{{Ordinal: 1, Value: "bound-value"}},
				Err:   errors.New("driver-detail"),
			})
			log := buf.String()
			if !strings.Contains(log, tc.want) || strings.Contains(log, "inline-value") ||
				strings.Contains(log, "bound-value") != tc.opts.LogArgs ||
				strings.Contains(log, "driver-detail") != tc.opts.LogErrorText {
				t.Fatalf("unexpected log: %s", log)
			}
		})
	}
}

type pgStubError string

func (e pgStubError) Error() string    { return "pg error " + string(e) }
func (e pgStubError) SQLState() string { return string(e) }

type sqliteStubError int

func (e sqliteStubError) Error() string { return fmt.Sprintf("sqlite error %d", int(e)) }
func (e sqliteStubError) Code() int     { return int(e) }

type MySQLError struct {
	Number  uint16
	Message string
}

func (e *MySQLError) Error() string { return e.Message }

func TestErrorClassification(t *testing.T) {
	t.Parallel()

	if !IsNotFound(sql.ErrNoRows) || !IsNotFound(fmt.Errorf("wrap: %w", ErrNotFound)) {
		t.Fatal("expected IsNotFound to match sql.ErrNoRows and ErrNotFound")
	}

	dupCases := []error{
		ErrDuplicateKey,
		fmt.Errorf("pg: %w", pgStubError("23505")),
		fmt.Errorf("sqlite unique: %w", sqliteStubError(2067)),
		fmt.Errorf("sqlite pk: %w", sqliteStubError(1555)),
		fmt.Errorf("mysql: %w", &MySQLError{Number: 1062, Message: "Duplicate entry"}),
		errors.Join(errors.New("rollback err"), &MySQLError{Number: 1062, Message: "Duplicate entry"}),
	}
	for _, err := range dupCases {
		if !IsDuplicateKey(err) {
			t.Fatalf("expected IsDuplicateKey=true for %v", err)
		}
	}
	if IsDuplicateKey(pgStubError("22P02")) {
		t.Fatal("unexpected IsDuplicateKey=true for non-duplicate pg error")
	}

	fkCases := []error{
		ErrForeignKey,
		pgStubError("23503"),
		sqliteStubError(787),
		&MySQLError{Number: 1451, Message: "Cannot delete parent row"},
		&MySQLError{Number: 1452, Message: "Cannot add child row"},
	}
	for _, err := range fkCases {
		if !IsForeignKey(err) {
			t.Fatalf("expected IsForeignKey=true for %v", err)
		}
	}

	retryCases := []error{
		ErrRetryable,
		pgStubError("40001"),
		pgStubError("40P01"),
		sqliteStubError(5),
		sqliteStubError(261),
		&MySQLError{Number: 1213, Message: "Deadlock"},
	}
	for _, err := range retryCases {
		if !IsRetryable(err) {
			t.Fatalf("expected IsRetryable=true for %v", err)
		}
	}
}

func TestJoinedDriverErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		match         func(error) bool
		other, target error
	}{
		{IsDuplicateKey, sqliteStubError(1), sqliteStubError(1555)},
		{IsForeignKey, pgStubError("22000"), pgStubError("23503")},
		{IsRetryable, &MySQLError{Number: 1062}, &MySQLError{Number: 1213}},
		{IsDuplicateKey, pgStubError("22000"), &MySQLError{Number: 1062}},
	} {
		wrapped := fmt.Errorf("statement: %w", tc.target)
		for _, joined := range []error{errors.Join(tc.other, wrapped), errors.Join(wrapped, tc.other)} {
			if !tc.match(fmt.Errorf("batch: %w", joined)) {
				t.Errorf("missed %T in %v", tc.target, joined)
			}
		}
	}
	if IsRetryable(errors.Join(sqliteStubError(5), &AfterCommitError{Err: ErrRetryable})) {
		t.Fatal("post-commit errors must veto retries across the entire tree")
	}
}

type logRecord struct {
	level slog.Level
	msg   string
}

type captureLogger struct {
	mu      sync.Mutex
	records []logRecord
}

func (l *captureLogger) Log(_ context.Context, level slog.Level, msg string, _ ...any) {
	l.mu.Lock()
	l.records = append(l.records, logRecord{level: level, msg: msg})
	l.mu.Unlock()
}

func (l *captureLogger) snapshot() []logRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]logRecord, len(l.records))
	copy(out, l.records)
	return out
}

type stubDriver struct {
	mu        sync.Mutex
	execDelay time.Duration
	execErr   error
	queries   []string
}

func (d *stubDriver) record(q string) {
	d.mu.Lock()
	d.queries = append(d.queries, q)
	d.mu.Unlock()
}

func (d *stubDriver) Open(string) (driver.Conn, error) { return &stubConn{drv: d}, nil }

type stubConnector struct{ drv *stubDriver }

func (c *stubConnector) Connect(context.Context) (driver.Conn, error) {
	return &stubConn{drv: c.drv}, nil
}
func (c *stubConnector) Driver() driver.Driver { return c.drv }

type stubConn struct{ drv *stubDriver }

func (c *stubConn) Prepare(q string) (driver.Stmt, error) { return &stubStmt{drv: c.drv, q: q}, nil }
func (c *stubConn) Close() error                          { return nil }
func (c *stubConn) Begin() (driver.Tx, error)             { return &stubTx{}, nil }
func (c *stubConn) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	c.drv.record(q)
	if c.drv.execDelay > 0 {
		time.Sleep(c.drv.execDelay)
	}
	if c.drv.execErr != nil {
		return nil, c.drv.execErr
	}
	return driver.RowsAffected(1), nil
}

type stubStmt struct {
	drv *stubDriver
	q   string
}

func (s *stubStmt) Close() error  { return nil }
func (s *stubStmt) NumInput() int { return -1 }
func (s *stubStmt) Exec([]driver.Value) (driver.Result, error) {
	s.drv.record("stmt:" + s.q)
	return driver.RowsAffected(1), nil
}
func (s *stubStmt) Query([]driver.Value) (driver.Rows, error) { return nil, errors.New("unused") }

type stubTx struct{}

func (t *stubTx) Commit() error   { return nil }
func (t *stubTx) Rollback() error { return nil }

type nopDialect struct {
	schema.Dialect
}

func (nopDialect) Init(*sql.DB)           {}
func (nopDialect) Tables() *schema.Tables { return nil }

type stubProvider struct {
	drv *stubDriver
}

func (p *stubProvider) Dialect() Dialect           { return DialectPostgres }
func (p *stubProvider) BunDialect() schema.Dialect { return nopDialect{} }
func (p *stubProvider) OpenConnector(string) (driver.Connector, error) {
	return &stubConnector{drv: p.drv}, nil
}

type pairingHook struct {
	mu      sync.Mutex
	before  int
	after   int
	skipped int
}

func (h *pairingHook) BeforeQuery(ctx context.Context, _ *QueryEvent) context.Context {
	h.mu.Lock()
	h.before++
	h.mu.Unlock()
	return ctx
}

func (h *pairingHook) AfterQuery(_ context.Context, ev *QueryEvent) {
	h.mu.Lock()
	h.after++
	if ev.Skipped {
		h.skipped++
	}
	h.mu.Unlock()
}

func TestHookConnectorSlowErrSkipAndTxLifecycle(t *testing.T) {
	t.Parallel()

	logger := &captureLogger{}
	drv := &stubDriver{execDelay: 15 * time.Millisecond}
	logH := NewLogHook(logger, LogHookOptions{SlowThreshold: 5 * time.Millisecond})
	pairH := &pairingHook{}

	conn := &hookConnector{base: &stubConnector{drv: drv}, runner: hookRunner{owner: &provider{}, dialect: DialectPostgres, role: "master", hooks: []QueryHook{logH, pairH}}}
	db := sql.OpenDB(conn)
	defer db.Close()

	if _, err := db.ExecContext(context.Background(), "UPDATE orders SET status = $1", "paid"); err != nil {
		t.Fatalf("exec failed: %v", err)
	}

	recs := logger.snapshot()
	if len(recs) != 1 || recs[0].level != slog.LevelWarn || recs[0].msg != "slow sql operation" {
		t.Fatalf("expected 1 slow query warn log, got %+v", recs)
	}

	// Verify driver.ErrSkip preserves 1:1 Before/After pairing with Skipped=true
	// and does NOT emit an error log.
	drv.execDelay = 0
	drv.execErr = driver.ErrSkip
	if _, err := db.ExecContext(context.Background(), "SELECT 1"); err != nil {
		t.Fatalf("fallback exec failed: %v", err)
	}
	for _, r := range logger.snapshot() {
		if r.level == slog.LevelError {
			t.Fatalf("unexpected error log on driver.ErrSkip: %+v", r)
		}
	}
	pairH.mu.Lock()
	defer pairH.mu.Unlock()
	if pairH.before != pairH.after || pairH.skipped != 1 {
		t.Fatalf("expected paired hooks with 1 skipped, got before=%d after=%d skipped=%d", pairH.before, pairH.after, pairH.skipped)
	}
}

func TestTxSharedHandleSavepointsAfterCommitAndMultiProvider(t *testing.T) {
	t.Parallel()

	drvA := &stubDriver{}
	drvB := &stubDriver{}

	cA, openErr := NewDB(context.Background(), &stubProvider{drv: drvA}, "stub://a")
	if openErr != nil {
		t.Fatalf("new cA: %v", openErr)
	}
	defer cA.Close()

	cB, openErr := NewDB(context.Background(), &stubProvider{drv: drvB}, "stub://b")
	if openErr != nil {
		t.Fatalf("new cB: %v", openErr)
	}
	defer cB.Close()

	var escapedCtx context.Context
	hookErr := fmt.Errorf("publish failed: %w", ErrRetryable)

	err := cA.TX(t.Context(), func(ctxA context.Context) error {
		escapedCtx = ctxA

		// Nested tx on another Provider must NOT truncate cA's tx node from ctx.
		if err := cB.TX(ctxA, func(ctxB context.Context) error {
			if _, ok := cA.SQL(ctxB).(*sql.Tx); !ok {
				t.Fatal("expected cA.SQL(ctxB) to preserve outer cA *sql.Tx")
			}
			if _, ok := cB.SQL(ctxB).(*sql.Tx); !ok {
				t.Fatal("expected cB.SQL(ctxB) to return inner cB *sql.Tx")
			}
			if _, ok := cA.SQL(Outside(ctxB)).(*sql.DB); !ok {
				t.Fatal("expected Outside(ctxB) to escape transactions")
			}
			return nil
		}); err != nil {
			return err
		}

		// Nested savepoint on cA.
		if err := cA.TX(ctxA, func(nestedCtx context.Context) error {
			_, err := cA.SQL(nestedCtx).ExecContext(nestedCtx, "INSERT INTO items VALUES (1)")
			return err
		}); err != nil {
			return err
		}

		return AfterCommit(ctxA, func(context.Context) error {
			return hookErr
		})
	})

	var acErr *AfterCommitError
	if IsRetryable(fmt.Errorf("order: %w", err)) {
		t.Fatal("a failed notification must not make the committed transaction retryable")
	}
	if !errors.Is(err, ErrAfterCommit) || !errors.As(err, &acErr) || acErr.Prov != cA || !errors.Is(err, hookErr) {
		t.Fatalf("expected AfterCommitError wrapping hookErr, got %v", err)
	}

	// Reusing escapedCtx after tx ended must fail with ErrTransactionEnded.
	if err := AfterCommit(escapedCtx, func(context.Context) error { return nil }); !errors.Is(err, ErrTransactionEnded) {
		t.Fatalf("expected ErrTransactionEnded on AfterCommit, got %v", err)
	}
	if err := cA.TX(escapedCtx, func(context.Context) error { return nil }); !errors.Is(err, ErrTransactionEnded) {
		t.Fatalf("expected ErrTransactionEnded on nested TX, got %v", err)
	}
}

func TestReplicaRoutingAndWriteTrackingPerProvider(t *testing.T) {
	t.Parallel()
	ctx := TrackWrites(t.Context())
	open := func() Provider {
		t.Helper()
		p, err := NewDB(ctx, &stubProvider{drv: &stubDriver{}}, "master", WithReplicas("a", "b"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := p.Close(); err != nil {
				t.Error(err)
			}
		})
		return p
	}
	first, second := open(), open()
	primary := first.SQL(ctx)
	a, b := first.SQL(ctx, WithReplica()), first.SQL(ctx, WithReplica())
	if a == b || a == primary || b == primary || first.SQL(ctx, WithReplica()) != a {
		t.Fatal("replicas should alternate independently of primary reads")
	}
	if first.SQL(ctx, WithReplica(), WithMaster()) != primary {
		t.Fatal("WithMaster must override a previous replica preference")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := first.SQL(ctx).ExecContext(ctx, "UPDATE items SET qty=1"); err != nil {
				t.Error(err)
			}
			if first.SQL(TrackWrites(ctx), WithReplica()) != primary {
				t.Error("committed write lost")
			}
			if second.SQL(ctx, WithReplica()) == second.SQL(ctx) {
				t.Error("write leaked to another provider")
			}
		})
	}
	wg.Wait()
}

func TestExpiredHandleCreatedOnDemand(t *testing.T) {
	t.Parallel()
	p, err := NewDB(t.Context(), &stubProvider{drv: &stubDriver{}}, "master")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var stale context.Context
	if err := p.TX(t.Context(), func(ctx context.Context) error {
		stale = ctx
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	impl, ok := p.(*provider)
	if !ok {
		t.Fatalf("unexpected provider %T", p)
	}
	if impl.expired != nil {
		t.Fatal("normal transaction created a rejecting pool")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := p.SQL(stale).ExecContext(stale, "SELECT 1"); !errors.Is(err, ErrTransactionEnded) {
				t.Errorf("stale SQL: %v", err)
			}
			if p.DB(stale) != impl.expired {
				t.Error("stale lookups should share the same rejecting pool")
			}
		})
	}
	wg.Wait()
}
