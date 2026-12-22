// Command institution-review runs a four-institution fixed-seat example.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/approval"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type demonstration struct {
	app    *app
	worker *workflows.Worker
	handle workflows.Handle[string]
	out    io.Writer
}

func (d demonstration) advance(ctx context.Context) error {
	_, err := d.worker.Advance(ctx, d.handle.ID())
	return err
}

func (d demonstration) pending(ctx context.Context, actor approval.Actor) (humantask.Task, error) {
	page, err := d.app.tasks.ListOpen(ctx, asTaskActor(actor), humantask.PageRequest{})
	if err != nil {
		return humantask.Task{}, err
	}
	var visible []humantask.Task
	for _, task := range page.Tasks {
		if strings.HasPrefix(task.TaskKey, "approval/") {
			if _, err := d.app.readMaterial(ctx, actor, task.ID); errors.Is(err, approval.ErrForbidden) {
				continue
			} else if err != nil {
				return humantask.Task{}, err
			}
		}
		visible = append(visible, task)
	}
	if len(visible) != 1 {
		return humantask.Task{}, fmt.Errorf("%s has %d visible open tasks, want one", actor.TenantID, len(visible))
	}
	return visible[0], nil
}

func (d demonstration) vote(ctx context.Context, actor approval.Actor, vote approval.Vote, expected approval.State) error {
	task, err := d.pending(ctx, actor)
	if err != nil {
		return err
	}
	access, err := d.app.readMaterial(ctx, actor, task.ID)
	if err != nil {
		return err
	}
	result, err := d.app.cast(ctx, actor, task.ID, vote)
	if err != nil {
		return err
	}
	if result.State != expected {
		return fmt.Errorf("vote for %s yielded %s, want %s", access.Resource, result.State, expected)
	}
	_, err = fmt.Fprintf(d.out, "%s | %s | %s | %s | closed=%d\n", actor.TenantID, access.Resource, vote, result.State, len(result.ClosedTaskIDs))
	return err
}

func runExample(ctx context.Context, out io.Writer) error {
	db, err := gorm.Open(sqlite.Open("file::memory:?_pragma=foreign_keys(1)"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return err
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	defer pool.Close()
	pool.SetMaxOpenConns(1)
	a, err := newApp(ctx, db)
	if err != nil {
		return err
	}
	worker, err := a.client.NewWorker(review.Bind(a.review))
	if err != nil {
		return err
	}
	handle, err := a.client.Start(ctx, review, "v1")
	if err != nil {
		return err
	}
	d := demonstration{app: a, worker: worker, handle: handle, out: out}
	if err := d.advance(ctx); err != nil {
		return err
	}
	b, err := d.pending(ctx, auditor)
	if err != nil {
		return err
	}
	if _, err := a.cast(ctx, lawyer, b.ID, approval.Approve); !errors.Is(err, approval.ErrForbidden) {
		return fmt.Errorf("wrong institution must be rejected, got %v", err)
	}
	fmt.Fprintln(out, "跨机构申请 A | B 的对账任务对 C 不可用")

	fmt.Fprintln(out, "All | B 对账与 C 脱敏合同核验")
	if err := d.vote(ctx, auditor, approval.Approve, approval.OpenState); err != nil {
		return err
	}
	if err := d.vote(ctx, lawyer, approval.Approve, approval.Approved); err != nil {
		return err
	}
	if err := d.advance(ctx); err != nil {
		return err
	}

	fmt.Fprintln(out, "Any | 任一有效同意即可继续")
	expertTask, err := d.pending(ctx, expert)
	if err != nil {
		return err
	}
	if err := d.vote(ctx, expert, approval.Approve, approval.Approved); err != nil {
		return err
	}
	receipt, err := a.cast(ctx, expert, expertTask.ID, approval.Approve)
	if err != nil || receipt.State != approval.Approved || receipt.Revision != 2 {
		return fmt.Errorf("retry after grant closure: %+v, %v", receipt, err)
	}
	if err := d.advance(ctx); err != nil {
		return err
	}

	fmt.Fprintln(out, "Quorum 2/3 | 第一轮 v1")
	old, err := d.pending(ctx, lawyer)
	if err != nil {
		return err
	}
	if err := d.vote(ctx, auditor, approval.Return, approval.OpenState); err != nil {
		return err
	}
	if err := d.vote(ctx, expert, approval.Return, approval.Returned); err != nil {
		return err
	}
	if err := d.advance(ctx); err != nil {
		return err
	}
	revision, err := d.pending(ctx, owner)
	if err != nil {
		return err
	}
	if err := a.submitRevision(ctx, revision.ID, "v2"); err != nil {
		return err
	}
	if err := a.submitRevision(ctx, revision.ID, "v2"); err != nil {
		return fmt.Errorf("retry revision: %w", err)
	}
	fmt.Fprintln(out, "A | 补交 v2")
	if err := d.advance(ctx); err != nil {
		return err
	}
	if _, err := a.cast(ctx, lawyer, old.ID, approval.Approve); !errors.Is(err, approval.ErrForbidden) {
		return fmt.Errorf("retired grant must be rejected, got %v", err)
	}

	fmt.Fprintln(out, "Quorum 2/3 | 第二轮 v2")
	previous, err := d.pending(ctx, auditor)
	if err != nil {
		return err
	}
	access, err := a.readMaterial(ctx, auditor, previous.ID)
	if err != nil {
		return err
	}
	if err := a.revoke(ctx, owner, previous.ID); err != nil {
		return err
	}
	if _, err := a.readMaterial(ctx, auditor, previous.ID); !errors.Is(err, approval.ErrForbidden) {
		return fmt.Errorf("revoked material still readable: %v", err)
	}
	if _, err := a.cast(ctx, auditor, previous.ID, approval.Approve); !errors.Is(err, approval.ErrForbidden) {
		return fmt.Errorf("revoked reviewer still able to vote: %v", err)
	}
	round, err := a.approvals.Get(ctx, owner.TenantID, access.RoundID)
	if err != nil {
		return err
	}
	if _, err := a.transferReview(ctx, owner, approval.TransferRequest{
		RequestID: "transfer/" + previous.ID, RoundID: round.RoundID, TaskID: previous.ID, To: backup,
		ExpectedRevision: round.Revision, Reason: "原机构成员撤权",
	}); err != nil {
		return err
	}
	fmt.Fprintln(out, "B 已撤权 | 原席位转交 C 的替补成员 | 门槛仍为 2/3")
	if err := d.vote(ctx, backup, approval.Approve, approval.OpenState); err != nil {
		return err
	}
	if err := d.vote(ctx, expert, approval.Approve, approval.Approved); err != nil {
		return err
	}
	count := func(want int64) error {
		var got int64
		if err := db.WithContext(ctx).Model(&appliedReview{}).Count(&got).Error; err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("application records = %d, want %d", got, want)
		}
		return nil
	}
	if err := count(0); err != nil {
		return err
	}
	fmt.Fprintln(out, "v2 已决议，待应用")
	if err := d.advance(ctx); err != nil {
		return err
	}
	approved, err := handle.Result(ctx)
	if err != nil {
		return err
	}
	if approved != "v2" {
		return fmt.Errorf("unexpected approved version %q", approved)
	}
	if err := d.advance(ctx); err != nil {
		return err
	}
	if err := count(1); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%s 已应用一次\n", approved)
	return err
}

func main() {
	if err := runExample(context.Background(), os.Stdout); err != nil {
		log.Fatal(err)
	}
}
