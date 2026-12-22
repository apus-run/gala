package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/flowgraph"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"github.com/apus-run/gala/components/workflows/store"
)

const tenant = "research-demo"
const applicant = "applicant"
const initialMaterial = "material-v1"
const positionAttribute = "review_position"

type person struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
}

var experts = [...]person{
	{ID: "expert-a", Name: "周明", Role: "领域专家"},
	{ID: "expert-b", Name: "林悦", Role: "方法专家"},
	{ID: "expert-c", Name: "陈远", Role: "应用专家"},
}

var people = append(append([]person(nil), experts[:]...), person{ID: applicant, Name: "许宁", Role: "项目申请人"})

var review = workflows.NewRef[string, reviewResult](workflows.DefinitionKey{
	Name: "demo.research.project.review", Version: 1,
})

type reviewResult struct {
	Material string `json:"material"`
	Round    int    `json:"round"`
	Yes      int    `json:"yes"`
}

type reviewPosition struct {
	Round    int    `json:"round"`
	Material string `json:"material"`
	Phase    string `json:"phase"`
}

func markPosition(run *workflows.Run, position reviewPosition) error {
	return run.Do("show-"+position.Phase, func(context.Context) error {
		encoded, err := json.Marshal(position)
		if err != nil {
			return err
		}
		return run.SetAttribute(positionAttribute, string(encoded))
	})
}

func reviewProject(tasks *humantask.Service, run *workflows.Run, material string) (reviewResult, error) {
	seen := map[string]bool{material: true}
	for round := 1; ; round++ {
		scope := run.Scope("review-" + strconv.Itoa(round))
		if err := markPosition(scope, reviewPosition{Round: round, Material: material, Phase: "review"}); err != nil {
			return reviewResult{}, err
		}
		yes, err := reviewRound(tasks, scope, round, material)
		if err != nil {
			return reviewResult{}, err
		}
		if yes >= 2 {
			// This journal entry provides explicit evidence for the end node.
			result := reviewResult{Material: material, Round: round, Yes: yes}
			return scope.Step("accepted", func(context.Context) (reviewResult, error) { return result, nil })
		}
		if err := markPosition(scope, reviewPosition{Round: round, Material: material, Phase: "revision"}); err != nil {
			return reviewResult{}, err
		}
		next, err := waitForRevision(tasks, scope, round, material)
		if err != nil {
			return reviewResult{}, err
		}
		if seen[next] {
			return reviewResult{}, fmt.Errorf("material version %q was already reviewed", next)
		}
		seen[next], material = true, next
	}
}

func reviewRound(tasks *humantask.Service, scope *workflows.Run, round int, material string) (int, error) {
	opened, err := scope.Now("opened")
	if err != nil {
		return 0, err
	}
	deadline := opened.Add(72 * time.Hour).Truncate(time.Microsecond)
	token := workflows.Token[humantask.Decision](fmt.Sprintf("%s/review/%d", scope.ID(), round))
	specs := make([]humantask.TaskSpec, 0, len(experts))
	for _, expert := range experts {
		specs = append(specs, humantask.TaskSpec{
			TaskKey: fmt.Sprintf("review/%d/%s", round, expert.ID), AssigneeID: expert.ID,
			Title: "科研成果评审", SubjectRef: material,
		})
	}
	issued, err := scope.Step("open-panel", func(ctx context.Context) ([]humantask.Task, error) {
		return tasks.Open(ctx, humantask.OpenRequest{
			TenantID: tenant, RunID: scope.ID(), Token: token, DeadlineAt: deadline, Tasks: specs,
		})
	})
	if err != nil {
		return 0, err
	}
	pending := make(map[string]string, len(issued))
	for _, task := range issued {
		pending[task.ID] = task.AssigneeID
	}
	inbox := scope.Inbox("opinions", token)
	yes := 0
	for i := range issued {
		decision, err := inbox.Next(voteOperation(i), workflows.WithWaitDeadline(deadline))
		if errors.Is(err, workflows.ErrWaitTimeout) {
			ids := make([]string, 0, len(issued))
			for _, task := range issued {
				ids = append(ids, task.ID)
			}
			if closeErr := scope.Do("close-expired-panel", func(ctx context.Context) error {
				return tasks.CloseOpen(ctx, humantask.CloseRequest{
					TenantID: tenant, RunID: scope.ID(), TaskIDs: ids, Reason: "review expired",
				})
			}); closeErr != nil {
				return 0, closeErr
			}
		}
		if err != nil {
			return 0, err
		}
		if expected := pending[decision.TaskID]; expected == "" || decision.ActorID != expected ||
			(decision.Action != "approve" && decision.Action != "revise") {
			return 0, fmt.Errorf("unexpected opinion for %s", decision.TaskID)
		}
		delete(pending, decision.TaskID)
		if decision.Action == "approve" {
			yes++
		}
	}
	return yes, nil
}

func waitForRevision(tasks *humantask.Service, scope *workflows.Run, round int, material string) (string, error) {
	token := workflows.Token[humantask.Decision](fmt.Sprintf("%s/revision/%d", scope.ID(), round))
	id, err := scope.Step("open-revision", func(ctx context.Context) (string, error) {
		issued, err := tasks.Open(ctx, humantask.OpenRequest{
			TenantID: tenant, RunID: scope.ID(), Token: token, Tasks: []humantask.TaskSpec{{
				TaskKey: fmt.Sprintf("revision/%d", round), AssigneeID: applicant,
				Title: "补交科研成果", SubjectRef: material,
			}},
		})
		if err != nil {
			return "", err
		}
		return issued[0].ID, nil
	})
	if err != nil {
		return "", err
	}
	decision, err := scope.WaitFor("revision", token)
	if err != nil {
		return "", err
	}
	var next string
	if err := json.Unmarshal(decision.Data, &next); err != nil {
		return "", err
	}
	if decision.TaskID != id || decision.ActorID != applicant || decision.Action != "resubmit" || next == "" || next == material {
		return "", fmt.Errorf("a new material version is required")
	}
	return next, nil
}

func voteOperation(i int) string { return "vote-" + strconv.Itoa(i+1) }

func reviewGraph() (*flowgraph.Graph, error) {
	var votes []flowgraph.Operation
	for i := range experts {
		votes = append(votes, flowgraph.Operation{Kind: store.OperationInbox, ID: voteOperation(i), AnyPath: true})
	}
	return flowgraph.New(flowgraph.Definition{
		Key: review.Key(),
		Nodes: []flowgraph.Node{
			{ID: "start", Label: "提交成果", Kind: flowgraph.Start},
			{ID: "panel", Label: "专家评审", Kind: flowgraph.Human, Operations: votes},
			{ID: "revision", Label: "补交成果", Kind: flowgraph.Human, Operations: []flowgraph.Operation{
				{Kind: store.OperationWait, ID: "revision", AnyPath: true},
			}},
			{ID: "end", Label: "评审通过", Kind: flowgraph.End, Operations: []flowgraph.Operation{
				{Kind: store.OperationStep, ID: "accepted", AnyPath: true},
			}},
		},
		Edges: []flowgraph.Edge{
			{ID: "submitted", From: "start", To: "panel"},
			{ID: "revise", From: "panel", To: "revision", Label: "需补正"},
			{ID: "resubmit", From: "revision", To: "panel", Label: "进入复评"},
			{ID: "approved", From: "panel", To: "end", Label: "多数同意"},
		},
	})
}
