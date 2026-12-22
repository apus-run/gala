package approval_test

import (
	"context"
	"crypto/rand"
	"errors"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/approval"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"github.com/glebarez/sqlite"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var owner = approval.Actor{TenantID: "A", MemberRef: "A-owner", UserID: "owner"}
var roles = []approval.Seat{
	{Key: "b", Actor: approval.Actor{TenantID: "B", MemberRef: "B-17", UserID: "alice"}},
	{Key: "c", Actor: approval.Actor{TenantID: "C", MemberRef: "C-42", UserID: "bob"}},
	{Key: "d", Actor: approval.Actor{TenantID: "D", MemberRef: "D-19", UserID: "chris"}},
}
var review = workflows.NewRef[string, humantask.Decision](workflows.DefinitionKey{Name: "review-test", Version: 1})

type fixture struct {
	t      *testing.T
	db     *gorm.DB
	svc    *approval.Service
	tasks  *humantask.Service
	worker *workflows.Worker
	runID  workflows.RunID
	now    time.Time
}

func setup(t *testing.T, ready bool) *fixture {
	t.Helper()
	db := testDB(t)
	ctx := t.Context()
	f := &fixture{t: t, db: db, now: time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)}
	clock := func() time.Time { return f.now }
	persistence, err := gormstore.New(db)
	check(t, err)
	check(t, persistence.Migrate(ctx))
	client, err := workflows.NewClient(persistence, workflows.WithClock(clock))
	check(t, err)
	f.tasks, err = humantask.New(db, persistence, client, humantask.WithClock(clock))
	check(t, err)
	check(t, f.tasks.Migrate(ctx))
	f.svc, err = approval.New(db, persistence, client, approval.WithClock(clock))
	check(t, err)
	check(t, f.svc.Migrate(ctx))
	f.worker, err = client.NewWorker(review.Bind(func(run *workflows.Run, _ string) (humantask.Decision, error) {
		return run.WaitFor("first-vote", approval.Token(run.ID(), "legal-review", 1))
	}))
	check(t, err)
	handle, err := client.Start(ctx, review, "doc")
	check(t, err)
	f.runID = handle.ID()
	if ready {
		f.advance()
	}
	return f
}

func (f *fixture) advance() {
	f.t.Helper()
	got, err := f.worker.Advance(f.t.Context(), f.runID)
	check(f.t, err)
	if got.Status != workflows.StatusWaiting {
		f.t.Fatalf("waiting status = %+v", got)
	}
}

func (f *fixture) request() approval.OpenRequest {
	return approval.OpenRequest{
		RequestID: "open-1", OwnerTenantID: owner.TenantID, NodeKey: "legal-review",
		RunID: f.runID, RoundNo: 1, SubjectRef: "case-42/proposal", SubjectVersion: "v1",
		Mode: approval.All, Seats: roles,
	}
}

func ballot(round approval.Receipt, seat int, vote approval.Vote) approval.CastRequest {
	return approval.CastRequest{
		RequestID: "vote-" + roles[seat].Key, RoundID: round.RoundID,
		TaskID: round.OpenedTaskIDs[seat], SubjectVersion: "v1", Vote: vote, Comment: "reviewed",
	}
}

func taskActor(actor approval.Actor) humantask.Actor {
	return humantask.Actor{TenantID: actor.TenantID, UserID: actor.UserID}
}

func TestPoliciesSealFixedSeats(t *testing.T) {
	cases := []struct {
		name     string
		mode     approval.Mode
		finish   approval.FinishPolicy
		required int
		votes    []approval.Vote
		outcome  approval.State
	}{
		{"all waits for every seat", approval.All, approval.CollectAll, 0, []approval.Vote{approval.Approve, approval.Approve, approval.Approve}, approval.Approved},
		{"all fails early when impossible", approval.All, approval.Early, 0, []approval.Vote{approval.Return}, approval.Returned},
		{"any accepts one approval", approval.Any, approval.Early, 0, []approval.Vote{approval.Return, approval.Approve}, approval.Approved},
		{"any reaches no approval", approval.Any, approval.Early, 0, []approval.Vote{approval.Return, approval.Return, approval.Return}, approval.Returned},
		{"quorum closes remaining seat", approval.Quorum, approval.Early, 2, []approval.Vote{approval.Approve, approval.Approve}, approval.Approved},
		{"quorum collect all waits despite threshold", approval.Quorum, approval.CollectAll, 2, []approval.Vote{approval.Approve, approval.Approve, approval.Return}, approval.Approved},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, true)
			ctx := t.Context()
			req := f.request()
			req.Mode, req.Finish, req.Required = tc.mode, tc.finish, tc.required
			round, err := f.svc.Open(ctx, owner, req)
			check(t, err)
			if round.State != approval.OpenState || len(round.OpenedTaskIDs) != 3 {
				t.Fatalf("opened round = %+v", round)
			}
			for i, vote := range tc.votes {
				b := ballot(round, i, vote)
				r, err := f.svc.Cast(ctx, roles[i].Actor, b)
				check(t, err)
				wantState := approval.OpenState
				wantClosed := 0
				if i == len(tc.votes)-1 {
					wantState, wantClosed = tc.outcome, 3-len(tc.votes)
				}
				if r.State != wantState || len(r.ClosedTaskIDs) != wantClosed || r.Revision != int64(i+2) {
					t.Fatalf("vote %d = %+v, want %s with %d closed", i+1, r, wantState, wantClosed)
				}
			}
			for i, seat := range roles {
				task, err := f.tasks.GetTask(ctx, taskActor(seat.Actor), round.OpenedTaskIDs[i])
				check(t, err)
				want := humantask.Closed
				if i < len(tc.votes) {
					want = humantask.Submitted
				}
				if task.Status != want {
					t.Fatalf("seat %s task = %s, want %s", seat.Key, task.Status, want)
				}
			}
			got, err := f.svc.Get(ctx, owner.TenantID, round.RoundID)
			check(t, err)
			if got.State != tc.outcome {
				t.Fatalf("persisted outcome = %+v", got)
			}
		})
	}
}

func TestReturnedRoundResubmissionUsesNewVersionAndTasks(t *testing.T) {
	f := setup(t, true)
	ctx := t.Context()
	req := f.request()
	req.Finish = approval.Early
	first, err := f.svc.Open(ctx, owner, req)
	check(t, err)
	b := ballot(first, 0, approval.Return)
	closed, err := f.svc.Cast(ctx, roles[0].Actor, b)
	check(t, err)
	again, err := f.svc.Cast(ctx, roles[0].Actor, b)
	check(t, err)
	if closed.State != approval.Returned || !reflect.DeepEqual(closed, again) {
		t.Fatalf("return or retry = %+v / %+v", closed, again)
	}
	changed := b
	changed.Comment = "changed"
	_, err = f.svc.Cast(ctx, roles[0].Actor, changed)
	want(t, err, approval.ErrConflict)

	nextReq := req
	nextReq.RequestID, nextReq.RoundNo = "open-2", 2
	_, err = f.svc.Open(ctx, owner, nextReq)
	want(t, err, approval.ErrConflict)
	nextReq.SubjectVersion = "v2"
	next, err := f.svc.Open(ctx, owner, nextReq)
	check(t, err)
	if next.RoundID == first.RoundID || next.OpenedTaskIDs[0] == first.OpenedTaskIDs[0] {
		t.Fatalf("round reused identity: %+v", next)
	}
	nextReq.Seats = []approval.Seat{roles[2], roles[0], roles[1]}
	again, err = f.svc.Open(ctx, owner, nextReq)
	check(t, err)
	if !reflect.DeepEqual(again, next) {
		t.Fatalf("different receipt after reordering: %+v", again)
	}
	wrong := ballot(next, 0, approval.Approve)
	wrong.RequestID = "second-vote"
	_, err = f.svc.Cast(ctx, roles[0].Actor, wrong)
	want(t, err, approval.ErrConflict)
	wrong.SubjectVersion, wrong.TaskID = "v2", first.OpenedTaskIDs[0]
	_, err = f.svc.Cast(ctx, roles[0].Actor, wrong)
	want(t, err, approval.ErrNotFound)
	wrong.TaskID = next.OpenedTaskIDs[0]
	impersonated := roles[0].Actor
	impersonated.MemberRef = "B-after-rehire"
	_, err = f.svc.Cast(ctx, impersonated, wrong)
	want(t, err, approval.ErrForbidden)
	impersonated = roles[0].Actor
	impersonated.TenantID = "C"
	_, err = f.svc.Cast(ctx, impersonated, wrong)
	want(t, err, approval.ErrNotFound)
}

func TestConcurrentOpenReplaysOriginalReceipt(t *testing.T) {
	f := setup(t, true)
	ctx := t.Context()
	req := f.request()
	type outcome struct {
		receipt approval.Receipt
		err     error
	}
	start := make(chan struct{})
	opened := make(chan outcome, 2)
	for range 2 {
		go func() {
			<-start
			receipt, err := f.svc.Open(ctx, owner, req)
			opened <- outcome{receipt, err}
		}()
	}
	close(start)
	first, second := <-opened, <-opened
	check(t, first.err)
	check(t, second.err)
	if !reflect.DeepEqual(first.receipt, second.receipt) || len(first.receipt.OpenedTaskIDs) != len(roles) {
		t.Fatalf("concurrent open receipts = %+v, %+v", first.receipt, second.receipt)
	}
	for _, seat := range roles {
		page, err := f.tasks.ListOpen(ctx, taskActor(seat.Actor), humantask.PageRequest{})
		check(t, err)
		if len(page.Tasks) != 1 {
			t.Fatalf("seat %s got %d tasks", seat.Key, len(page.Tasks))
		}
	}
}

func TestConcurrentAnyRecordsOnlyOneDecision(t *testing.T) {
	f := setup(t, true)
	ctx := t.Context()
	req := f.request()
	req.Mode = approval.Any
	round, err := f.svc.Open(ctx, owner, req)
	check(t, err)
	start := make(chan struct{})
	results := make(chan error, 2)
	for i := range 2 {
		go func() {
			<-start
			_, err := f.svc.Cast(ctx, roles[i].Actor, ballot(round, i, approval.Approve))
			results <- err
		}()
	}
	close(start)
	accepted := 0
	for range 2 {
		if err := <-results; err == nil {
			accepted++
		} else {
			want(t, err, approval.ErrClosed)
		}
	}
	total := 0
	for _, seat := range roles {
		history, err := f.tasks.ListDecisions(ctx, seat.Actor.TenantID, f.runID, humantask.PageRequest{})
		check(t, err)
		total += len(history.Decisions)
	}
	if accepted != 1 || total != 1 {
		t.Fatalf("accepted=%d recorded=%d, want one of each", accepted, total)
	}
}

func TestRetryAfterNotReadyAndOuterRollback(t *testing.T) {
	f := setup(t, false)
	ctx := t.Context()
	req := f.request()
	req.Mode = approval.Any
	round, err := f.svc.Open(ctx, owner, req)
	check(t, err)
	b := ballot(round, 0, approval.Approve)
	_, err = f.svc.Cast(ctx, roles[0].Actor, b)
	want(t, err, approval.ErrNotReady)
	f.advance()
	rollback := errors.New("grant update failed")
	err = gormstore.Transaction(ctx, f.db, func(txCtx context.Context, tx *gorm.DB) error {
		bound, err := f.svc.WithTx(tx)
		check(t, err)
		got, err := bound.Cast(txCtx, roles[0].Actor, b)
		check(t, err)
		if got.State != approval.Approved {
			t.Fatalf("tentative result = %+v", got)
		}
		return rollback
	})
	want(t, err, rollback)
	read, err := f.svc.Get(ctx, owner.TenantID, round.RoundID)
	check(t, err)
	history, err := f.tasks.ListDecisions(ctx, roles[0].Actor.TenantID, f.runID, humantask.PageRequest{})
	check(t, err)
	other, err := f.tasks.ListOpen(ctx, taskActor(roles[1].Actor), humantask.PageRequest{})
	check(t, err)
	if read.State != approval.OpenState || read.Revision != 1 || len(history.Decisions) != 0 || len(other.Tasks) != 1 {
		t.Fatalf("rollback left side effects: %+v / %+v / %+v", read, history, other)
	}
	result, err := f.svc.Cast(ctx, roles[0].Actor, b)
	check(t, err)
	if result.State != approval.Approved {
		t.Fatalf("retry = %+v", result)
	}
}

func TestRejectDuplicatePersonAndEndWithoutVotes(t *testing.T) {
	f := setup(t, true)
	ctx := t.Context()
	req := f.request()
	req.Seats = slices.Clone(req.Seats)
	req.Seats[1].Actor.UserID = req.Seats[0].Actor.UserID
	_, err := f.svc.Open(ctx, owner, req)
	want(t, err, approval.ErrInvalid)
	req = f.request()
	round, err := f.svc.Open(ctx, owner, req)
	check(t, err)
	end := approval.EndRequest{RequestID: "withdraw-1", RoundID: round.RoundID, ExpectedRevision: round.Revision, Reason: approval.Withdrawn}
	result, err := f.svc.End(ctx, owner, end)
	check(t, err)
	if result.State != approval.Withdrawn || len(result.ClosedTaskIDs) != 3 {
		t.Fatalf("withdrawal = %+v", result)
	}
	again, err := f.svc.End(ctx, owner, end)
	check(t, err)
	if !reflect.DeepEqual(result, again) {
		t.Fatalf("withdrawal retry = %+v", again)
	}
}

func slicesClone(seats []approval.Seat) []approval.Seat {
	return append([]approval.Seat(nil), seats...)
}

func TestEndAtDeadlineAndWithdrawalAfterVote(t *testing.T) {
	f := setup(t, true)
	ctx := t.Context()
	req := f.request()
	req.Deadline = f.now.Add(time.Hour)
	round, err := f.svc.Open(ctx, owner, req)
	check(t, err)
	voted, err := f.svc.Cast(ctx, roles[0].Actor, ballot(round, 0, approval.Approve))
	check(t, err)
	if voted.State != approval.OpenState {
		t.Fatalf("first vote closed the round: %+v", voted)
	}
	end := approval.EndRequest{RequestID: "end-1", RoundID: round.RoundID, ExpectedRevision: voted.Revision, Reason: approval.Withdrawn}
	_, err = f.svc.End(ctx, owner, end)
	want(t, err, approval.ErrConflict)
	end.Reason = approval.Expired
	f.now = req.Deadline
	_, err = f.svc.End(ctx, owner, end)
	want(t, err, approval.ErrConflict)
	f.now = f.now.Add(time.Microsecond)
	ended, err := f.svc.End(ctx, owner, end)
	check(t, err)
	if ended.State != approval.Expired || len(ended.ClosedTaskIDs) != 2 {
		t.Fatalf("expiration = %+v", ended)
	}
	task, err := f.tasks.GetTask(ctx, taskActor(roles[0].Actor), round.OpenedTaskIDs[0])
	check(t, err)
	if task.Status != humantask.Submitted {
		t.Fatalf("expiration changed recorded vote: %+v", task)
	}
}

func TestBypassedTaskSubmissionCannotSealRound(t *testing.T) {
	f := setup(t, true)
	ctx := f.t.Context()
	req := f.request()
	req.Mode = approval.Any
	round, err := f.svc.Open(ctx, owner, req)
	check(t, err)
	input := ballot(round, 0, approval.Approve)
	_, err = f.tasks.Submit(ctx, taskActor(roles[0].Actor), humantask.SubmitRequest{
		TaskID: input.TaskID, RequestID: input.RequestID, Action: string(input.Vote), Comment: input.Comment,
	})
	check(t, err)
	_, err = f.svc.Cast(ctx, roles[0].Actor, input)
	want(t, err, approval.ErrConflict)
	state, err := f.svc.Get(ctx, owner.TenantID, round.RoundID)
	check(t, err)
	if state.State != approval.OpenState || state.Revision != 1 {
		t.Fatalf("a direct task write changed approval: %+v", state)
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func want(t *testing.T, err, expected error) {
	t.Helper()
	if !errors.Is(err, expected) {
		t.Fatalf("error = %v, want %v", err, expected)
	}
}

func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	cfg := func() *gorm.Config { return &gorm.Config{Logger: logger.Discard} }
	dsn := os.Getenv("WORKFLOWS_APPROVAL_POSTGRES_DSN")
	if dsn == "" {
		db, err := gorm.Open(sqlite.Open("file::memory:?_pragma=foreign_keys(1)"), cfg())
		check(t, err)
		pool, err := db.DB()
		check(t, err)
		pool.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = pool.Close() })
		return db
	}
	parsed, err := url.Parse(dsn)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		t.Fatal("WORKFLOWS_APPROVAL_POSTGRES_DSN must be a PostgreSQL URL")
	}
	admin, err := gorm.Open(postgres.Open(dsn), cfg())
	check(t, err)
	adminPool, err := admin.DB()
	check(t, err)
	t.Cleanup(func() { _ = adminPool.Close() })
	schema := "approval_test_" + strings.ToLower(rand.Text())
	check(t, admin.Exec("CREATE SCHEMA "+schema).Error)
	t.Cleanup(func() { check(t, admin.Exec("DROP SCHEMA "+schema+" CASCADE").Error) })
	params := parsed.Query()
	params.Set("search_path", schema)
	parsed.RawQuery = params.Encode()
	db, err := gorm.Open(postgres.Open(parsed.String()), cfg())
	check(t, err)
	pool, err := db.DB()
	check(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	return db
}
