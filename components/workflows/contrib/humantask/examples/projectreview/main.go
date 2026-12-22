// Command projectreview demonstrates a research project's review and revision cycle.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strconv"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/flowgraph"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"github.com/apus-run/gala/components/workflows/store"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var review = workflows.NewRef[string, string](workflows.DefinitionKey{Name: "research.project.review", Version: 1})

const (
	tenant    = "research"
	applicant = "applicant"
)

var panel = [...]string{"expert-a", "expert-b", "expert-c"}

func reviewProject(tasks *humantask.Service, run *workflows.Run, material string) (string, error) {
	for round := 1; ; round++ {
		scope := run.Scope("review-" + strconv.Itoa(round))
		opened, err := scope.Now("opened")
		if err != nil {
			return "", err
		}
		deadline := opened.Add(72 * time.Hour)
		votes := workflows.Token[humantask.Decision](fmt.Sprintf("%s/review/%d", run.ID(), round))
		specs := make([]humantask.TaskSpec, 0, len(panel))
		for _, expert := range panel {
			specs = append(specs, humantask.TaskSpec{
				TaskKey: fmt.Sprintf("review/%d/%s", round, expert), AssigneeID: expert,
				Title: "科研成果评审", SubjectRef: material,
			})
		}
		issued, err := scope.Step("open-panel", func(ctx context.Context) ([]humantask.Task, error) {
			return tasks.Open(ctx, humantask.OpenRequest{
				TenantID: tenant, RunID: run.ID(), Token: votes, DeadlineAt: deadline, Tasks: specs,
			})
		})
		if err != nil {
			return "", err
		}
		pending := make(map[string]string, len(issued))
		for _, task := range issued {
			pending[task.ID] = task.AssigneeID
		}
		inbox := scope.Inbox("opinions", votes)
		yes := 0
		for i := range issued {
			d, err := inbox.Next("vote-"+strconv.Itoa(i+1), workflows.WithWaitDeadline(deadline))
			if errors.Is(err, workflows.ErrWaitTimeout) {
				ids := make([]string, 0, len(issued))
				for _, task := range issued {
					ids = append(ids, task.ID)
				}
				if closeErr := scope.Do("close-expired-panel", func(ctx context.Context) error {
					return tasks.CloseOpen(ctx, humantask.CloseRequest{
						TenantID: tenant, RunID: run.ID(), TaskIDs: ids, Reason: "review expired",
					})
				}); closeErr != nil {
					return "", closeErr
				}
			}
			if err != nil {
				return "", err
			}
			if pending[d.TaskID] != d.ActorID || d.ActorID == "" || (d.Action != "approve" && d.Action != "revise") {
				return "", fmt.Errorf("unexpected opinion for task %s", d.TaskID)
			}
			delete(pending, d.TaskID)
			if d.Action == "approve" {
				yes++
			}
		}
		if yes >= 2 {
			return material, nil
		}
		revision := workflows.Token[humantask.Decision](fmt.Sprintf("%s/revision/%d", run.ID(), round))
		if err := scope.Do("open-revision", func(ctx context.Context) error {
			_, err := tasks.Open(ctx, humantask.OpenRequest{
				TenantID: tenant, RunID: run.ID(), Token: revision, Tasks: []humantask.TaskSpec{{
					TaskKey: fmt.Sprintf("revision/%d", round), AssigneeID: applicant,
					Title: "补交科研成果", SubjectRef: material,
				}},
			})
			return err
		}); err != nil {
			return "", err
		}
		d, err := scope.WaitFor("revision", revision)
		if err != nil {
			return "", err
		}
		var next string
		if err := json.Unmarshal(d.Data, &next); err != nil {
			return "", err
		}
		if d.ActorID != applicant || d.Action != "resubmit" || next == "" || next == material {
			return "", fmt.Errorf("a new material version is required")
		}
		material = next
	}
}

func reviewGraph() (*flowgraph.Graph, error) {
	var ops []flowgraph.Operation
	for i := range panel {
		ops = append(ops, flowgraph.Operation{Kind: store.OperationInbox, ID: "vote-" + strconv.Itoa(i+1), AnyPath: true})
	}
	return flowgraph.New(flowgraph.Definition{
		Key: review.Key(),
		Nodes: []flowgraph.Node{
			{ID: "start", Label: "提交科研成果", Kind: flowgraph.Start},
			{ID: "panel", Label: "专家评审", Kind: flowgraph.Human, Operations: ops},
			{ID: "revision", Label: "补交成果", Kind: flowgraph.Human, Operations: []flowgraph.Operation{
				{Kind: store.OperationWait, ID: "revision", AnyPath: true},
			}},
			{ID: "end", Label: "复评通过", Kind: flowgraph.End},
		},
		Edges: []flowgraph.Edge{
			{ID: "submitted", From: "start", To: "panel"},
			{ID: "revise", From: "panel", To: "revision", Label: "需补正"},
			{ID: "resubmit", From: "revision", To: "panel", Label: "开启新一轮"},
			{ID: "approved", From: "panel", To: "end", Label: "多数通过"},
		},
	})
}

type snapshot struct {
	Label string               `json:"label"`
	View  flowgraph.Projection `json:"view"`
}

type report struct {
	Diagram   flowgraph.Definition `json:"diagram"`
	Snapshots []snapshot           `json:"snapshots"`
	Decisions []humantask.Decision `json:"decisions"`
	Result    string               `json:"approved_material"`
}

func setupReview(ctx context.Context, clock func() time.Time) (*workflows.Client, *workflows.Worker, *humantask.Service, io.Closer, error) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return nil, nil, nil, nil, err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	sqlDB.SetMaxOpenConns(1)
	ready := false
	defer func() {
		if !ready {
			_ = sqlDB.Close()
		}
	}()
	persistence, err := gormstore.New(db)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if err := persistence.Migrate(ctx); err != nil {
		return nil, nil, nil, nil, err
	}
	client, err := workflows.NewClient(persistence, workflows.WithClock(clock))
	if err != nil {
		return nil, nil, nil, nil, err
	}
	tasks, err := humantask.New(db, persistence, client, humantask.WithClock(clock))
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if err := tasks.Migrate(ctx); err != nil {
		return nil, nil, nil, nil, err
	}
	worker, err := client.NewWorker(review.Bind(func(run *workflows.Run, material string) (string, error) {
		return reviewProject(tasks, run, material)
	}))
	if err != nil {
		return nil, nil, nil, nil, err
	}
	ready = true
	return client, worker, tasks, sqlDB, nil
}

func demo(ctx context.Context) (report, error) {
	client, worker, tasks, db, err := setupReview(ctx, time.Now)
	if err != nil {
		return report{}, err
	}
	defer db.Close()
	graph, err := reviewGraph()
	if err != nil {
		return report{}, err
	}
	handle, err := client.Start(ctx, review, "material-v1")
	if err != nil {
		return report{}, err
	}
	id := handle.ID()
	result := report{Diagram: graph.Definition()}
	advance := func(label string) error {
		if _, err := worker.Advance(ctx, id); err != nil {
			return err
		}
		run, found, err := client.Find(ctx, id)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("missing run %s", id)
		}
		var view flowgraph.Projection
		var after uint64
		for {
			// Keep pages small so the example exercises pagination too.
			journal, err := client.Journal(ctx, id, workflows.PageRequest{After: after, Limit: 4})
			if err != nil {
				return err
			}
			chunk, err := graph.Project(run, journal)
			if err != nil {
				return err
			}
			if after == 0 {
				view = chunk
			} else {
				view.Activity = append(view.Activity, chunk.Activity...)
				view.NextAfter = chunk.NextAfter
			}
			if view.NextAfter == 0 {
				break
			}
			after = view.NextAfter
		}
		result.Snapshots = append(result.Snapshots, snapshot{Label: label, View: view})
		return nil
	}
	submit := func(user, material, action string, data json.RawMessage) error {
		actor := humantask.Actor{TenantID: tenant, UserID: user}
		page, err := tasks.ListOpen(ctx, actor, humantask.PageRequest{})
		if err != nil {
			return err
		}
		if len(page.Tasks) != 1 || page.Tasks[0].SubjectRef != material {
			return fmt.Errorf("%s: expected one pending task for %s, got %+v", user, material, page.Tasks)
		}
		task := page.Tasks[0]
		_, err = tasks.Submit(ctx, actor, humantask.SubmitRequest{
			TaskID: task.ID, RequestID: "reply/" + task.ID, Action: action, Data: data,
		})
		return err
	}

	if err := advance("首轮待评"); err != nil {
		return report{}, err
	}
	for i, user := range panel {
		action := "revise"
		if i == 0 {
			action = "approve"
		}
		if err := submit(user, "material-v1", action, nil); err != nil {
			return report{}, err
		}
	}
	if err := advance("待补交材料"); err != nil {
		return report{}, err
	}
	if err := submit(applicant, "material-v1", "resubmit", json.RawMessage(`"material-v2"`)); err != nil {
		return report{}, err
	}
	if err := advance("复评待办"); err != nil {
		return report{}, err
	}
	for i, user := range panel {
		action := "approve"
		if i == 2 {
			action = "revise"
		}
		if err := submit(user, "material-v2", action, nil); err != nil {
			return report{}, err
		}
	}
	if err := advance("复评通过"); err != nil {
		return report{}, err
	}
	result.Result, err = handle.Result(ctx)
	if err != nil {
		return report{}, err
	}
	history, err := tasks.ListDecisions(ctx, tenant, id, humantask.PageRequest{})
	if err != nil {
		return report{}, err
	}
	result.Decisions = history.Decisions
	return result, nil
}

func main() {
	asHTML := flag.Bool("html", false, "write an HTML flowgraph instead of JSON")
	flag.Parse()
	result, err := demo(context.Background())
	if err != nil {
		log.Fatal(err)
	}
	if *asHTML {
		if err := writeHTML(os.Stdout, result); err != nil {
			log.Fatal(err)
		}
		return
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(result); err != nil {
		log.Fatal(err)
	}
}
