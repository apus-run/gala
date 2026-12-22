package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/approval"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
)

var review = workflows.NewRef[string, string](workflows.DefinitionKey{
	Name: "example.inter-institution-review", Version: 1,
})

func (a *app) readRound(run *workflows.Run, st stage, ordinal int, version string) (approval.Receipt, error) {
	scope := run.Scope(st.Node).Scope(strconv.Itoa(ordinal))
	opened, err := scope.Step("open", func(ctx context.Context) (approval.Receipt, error) {
		return a.openRound(ctx, run.ID(), st, ordinal, version)
	})
	if err != nil {
		return approval.Receipt{}, err
	}
	parent := scope.Inbox("votes", approval.Token(run.ID(), st.Node, ordinal))
	for i := 0; ; i++ {
		checkID := strconv.Itoa(i)
		current, err := scope.Step("read-"+checkID, func(ctx context.Context) (approval.Receipt, error) {
			return a.approvals.Get(ctx, owner.TenantID, opened.RoundID)
		})
		if err != nil || current.State != approval.OpenState {
			return current, err
		}
		probe, err := scope.Now("now-" + checkID)
		if err != nil {
			return approval.Receipt{}, err
		}
		// A bounded check observes withdrawal/cancellation without a vote.
		// Cast is the adjudicator; Inbox is only a wakeup and replay record.
		_, err = parent.Next("vote-"+checkID, workflows.WithWaitDeadline(probe.Add(time.Minute)))
		if err != nil && !errors.Is(err, workflows.ErrWaitTimeout) {
			return approval.Receipt{}, err
		}
	}
}

func (a *app) review(run *workflows.Run, version string) (string, error) {
	for _, st := range stages[:2] {
		r, err := a.readRound(run, st, 1, version)
		if err != nil {
			return "", err
		}
		if r.State != approval.Approved {
			return fmt.Sprintf("%s: %s", st.Node, r.State), nil
		}
	}

	st := stages[2]
	for round := 1; ; round++ {
		r, err := a.readRound(run, st, round, version)
		if err != nil {
			return "", err
		}
		scope := run.Scope(st.Node).Scope(strconv.Itoa(round))
		switch r.State {
		case approval.Approved:
			applied, err := scope.Step("apply", func(ctx context.Context) (bool, error) {
				err := a.apply(ctx, r.RoundID, version)
				if errors.Is(err, approval.ErrConflict) {
					return false, nil
				}
				return err == nil, err
			})
			if err != nil {
				return "", err
			}
			if !applied {
				return "version-changed: needs review", nil
			}
			return version, nil
		case approval.Returned:
			next, err := a.waitRevision(scope, round, version)
			if err != nil {
				return "", err
			}
			version = next
		default:
			return string(r.State), nil
		}
	}
}

func (a *app) waitRevision(scope *workflows.Run, round int, version string) (string, error) {
	token := workflows.Token[humantask.Decision](fmt.Sprintf("%s/revision/%d", scope.ID(), round))
	taskID, err := scope.Step("request-revision", func(ctx context.Context) (string, error) {
		tasks, err := a.tasks.Open(ctx, humantask.OpenRequest{
			TenantID: owner.TenantID, RunID: scope.ID(), Token: token,
			Tasks: []humantask.TaskSpec{{
				TaskKey: fmt.Sprintf("revision/%d", round), AssigneeID: owner.UserID,
				Title: "补交文书", SubjectRef: version,
			}},
		})
		if err != nil {
			return "", err
		}
		return tasks[0].ID, nil
	})
	if err != nil {
		return "", err
	}
	decision, err := scope.WaitFor("revision", token)
	if err != nil {
		return "", err
	}
	var next string
	if decision.TaskID != taskID || decision.ActorID != owner.UserID || decision.Action != "resubmit" ||
		json.Unmarshal(decision.Data, &next) != nil || next == "" || next == version {
		return "", fmt.Errorf("invalid revision")
	}
	return next, nil
}
