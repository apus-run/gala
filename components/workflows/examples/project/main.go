// Command project demonstrates an application, funding, expert review and
// acceptance. Run it with GOWORK=off go run ./examples/project.
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/memory"
)

// The demo plays the roles of the applicant, the program office and the experts.
// A service would authenticate each caller and route by the stored task and RunID.
func main() {
	ctx := context.Background()
	client := must(workflows.NewClient(memory.New()))
	// One worker advances one run synchronously. A real project registry would
	// enforce uniqueness in its database and persist the task book and reports.
	files := make(map[string]result)
	o := office{save: func(ctx context.Context, file result) error {
		files[file.Application] = file
		return nil
	}}
	worker := must(client.NewWorker(lifecycle.Bind(o.process)))
	a := application{Unit: "org7", Batch: "2026", Number: "A-17", Materials: "申报书-v1"}
	started := must(submit(ctx, client, a))
	d := demo{client: client, worker: worker, app: a, id: started.Run.ID()}
	fmt.Println("申报", a.key(), a.Materials)
	check(d.advance(ctx))

	check(d.send(ctx, audit, 1, "audit-1", revise))
	check(d.send(ctx, supplement, 1, "upload-2", "申报书-v2"))
	check(d.send(ctx, audit, 2, "audit-2", approve))
	fmt.Println("审核 第 1 轮退回补正，第 2 轮通过")
	check(d.send(ctx, funding, 1, "grant-1", grant{
		Approved: true, ProjectID: "P-083", TaskBook: "任务书-v1", Experts: [3]string{"甲", "乙", "丙"},
	}))
	file := files[a.key()]
	fmt.Println("立项", file.ProjectID, file.TaskBook, file.Materials)

	for i, work := range []string{"成果-v1", "成果-v2"} {
		round := i + 1
		check(d.send(ctx, deliverable, round, "upload", work))
		check(d.send(ctx, review, round, "m1", opinion{"甲", true}))
		check(d.send(ctx, review, round, "m2", opinion{"乙", false}))
		check(d.send(ctx, review, round, "m3", opinion{"丙", round == 2}))
	}
	check(d.send(ctx, acceptance, 1, "inspect-1", revise))
	check(d.send(ctx, rectification, 1, "report-1", "整改报告-v1"))
	check(d.send(ctx, acceptance, 2, "inspect-2", approve))

	final := must(started.Run.Result(ctx))
	for i, r := range final.Reviews {
		fmt.Printf("评审 第 %d 轮 %s，%d 票同意\n", i+1, r.Deliverable, r.Yes)
	}
	fmt.Printf("验收 提交%s，第 %d 轮%s\n", final.Report, final.AcceptanceRound, final.Conclusion)
	fmt.Println("归档", final.ProjectID, files[a.key()].Deliverable)
}

type demo struct {
	client *workflows.Client
	worker *workflows.Worker
	app    application
	id     workflows.RunID
}

// Drive a single waiting run deterministically instead of starting a background scan.
func (d demo) send[T any](ctx context.Context, t task[T], round int, messageID string, value T) error {
	ack, err := d.client.Signal(ctx, workflows.Signal[T]{
		RunID: d.id, Token: t.token(d.app, round), MessageID: messageID, Value: value,
	})
	if err != nil {
		return err
	}
	if ack.Kind == workflows.SignalNoOwner {
		return fmt.Errorf("任务没有接收实例 %s/%d", t, round)
	}
	if ack.Kind == workflows.SignalDuplicate && !ack.Ready {
		return nil
	}
	// The preclaimed audit can arrive before the first Advance. Ready only
	// describes an existing wait, so let the worker check the run itself.
	return d.advance(ctx)
}

func (d demo) advance(ctx context.Context) error {
	res, err := d.worker.Advance(ctx, d.id)
	if err != nil {
		return err
	}
	if res.Status == workflows.StatusFailed {
		_, err := d.client.Attach(lifecycle, d.id).Result(ctx)
		return err
	}
	if res.State != workflows.AdvanceApplied {
		return fmt.Errorf("实例未推进 %s，状态 %d", d.id, res.State)
	}
	return nil
}

func must[T any](value T, err error) T {
	check(err)
	return value
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
