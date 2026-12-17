package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/apus-run/gala/components/workflows"
)

var lifecycle = workflows.NewRef[application, result](workflows.DefinitionKey{
	Name: "project.lifecycle", Version: 1,
})

type application struct {
	Unit, Batch, Number string
	Materials           string // Versioned reference, not the attachment bytes.
}

// The project number is assigned later. Keep routing on the original application.
func (a application) key() string {
	return url.PathEscape(a.Unit) + "/" + url.PathEscape(a.Batch) + "/" + url.PathEscape(a.Number)
}

type decision string

const (
	approve decision = "approve"
	revise  decision = "revise"
	reject  decision = "reject"
)

type grant struct {
	Approved            bool
	ProjectID, TaskBook string
	Experts             [3]string
}

type opinion struct {
	ExpertID string
	Approve  bool
}

// A task binds the callback payload type to a stage. A new round needs a
// different token as well as a different journal scope.
type task[T any] string

const (
	audit         task[decision] = "audit"
	supplement    task[string]   = "supplement"
	funding       task[grant]    = "funding"
	deliverable   task[string]   = "deliverable"
	review        task[opinion]  = "review"
	acceptance    task[decision] = "acceptance"
	rectification task[string]   = "rectification"
)

func (t task[T]) token(a application, round int) workflows.Token[T] {
	return workflows.Token[T](fmt.Sprintf("%s/%s/%d", a.key(), t, round))
}

func submit(ctx context.Context, client *workflows.Client, a application) (workflows.StartResult[result], error) {
	for _, field := range []string{a.Unit, a.Batch, a.Number, a.Materials} {
		if strings.TrimSpace(field) == "" {
			return workflows.StartResult[result]{}, errors.New("申报单位、批次、申请号和材料版本不能为空")
		}
	}
	key := workflows.UniqueKey{Value: a.key(), KeepAfterFinish: true}
	return client.StartOnce(ctx, lifecycle, key, a,
		workflows.WithClaim(audit.token(a, 1)),
		workflows.WithAttributes(map[string]string{"application": a.key()}))
}

type assessment struct {
	Deliverable string
	Yes         int
}

type result struct {
	Application, Materials string
	ProjectID, TaskBook    string
	Deliverable, Report    string
	Reviews                []assessment
	AcceptanceRound        int
	Conclusion             string
}

// office receives the business application's idempotent filing operation.
// Only durable steps call it. Replaying the handler rebuilds the local record.
type office struct {
	save func(context.Context, result) error
}

func (o office) process(run *workflows.Run, a application) (result, error) {
	materials, passed, err := checkMaterials(run, a)
	if err != nil {
		return result{}, err
	}
	file := result{Application: a.key(), Materials: materials}
	if !passed {
		file.Conclusion = "审核未通过"
		return file, nil
	}

	// 立项。批复固定任务书和专家名单。未立项也是正常的业务结论。
	g, err := run.WaitFor("funding", funding.token(a, 1))
	if err != nil {
		return result{}, err
	}
	if !g.Approved {
		file.Conclusion = "未立项"
		return file, nil
	}
	if strings.TrimSpace(g.ProjectID) == "" || strings.TrimSpace(g.TaskBook) == "" {
		return result{}, errors.New("立项缺少项目号或任务书")
	}
	panel := make(map[string]bool, len(g.Experts))
	for _, id := range g.Experts {
		if id == "" || id != strings.TrimSpace(id) || panel[id] {
			return result{}, errors.New("评审专家名单无效")
		}
		panel[id] = true
	}
	file.ProjectID, file.TaskBook, file.Conclusion = g.ProjectID, g.TaskBook, "已立项"
	if err := run.Do("register", func(ctx context.Context) error { return o.save(ctx, file) }); err != nil {
		return result{}, err
	}

	if err := reviewWork(run, a, panel, &file); err != nil {
		if errors.Is(err, workflows.ErrWaitTimeout) {
			file.Conclusion = "评审超时转人工"
			return file, nil
		}
		return result{}, err
	}
	if err := inspect(run, a, &file); err != nil {
		return result{}, err
	}
	err = run.Do("archive", func(ctx context.Context) error { return o.save(ctx, file) })
	return file, err
}

// 补正沿用原申请，每个材料版本各自等待审核决定。
func checkMaterials(run *workflows.Run, a application) (materials string, approved bool, err error) {
	materials = a.Materials
	for version := 1; ; version++ {
		scope := run.Scope("audit-" + strconv.Itoa(version))
		d, err := scope.WaitFor("decision", audit.token(a, version))
		if err != nil {
			return "", false, err
		}
		switch d {
		case approve:
			return materials, true, nil
		case reject:
			return materials, false, nil
		case revise:
			next, err := scope.WaitFor("supplement", supplement.token(a, version))
			if err != nil {
				return "", false, err
			}
			if strings.TrimSpace(next) == "" || next == materials {
				return "", false, errors.New("补正须提交新版本的材料")
			}
			materials = next
		default:
			return "", false, fmt.Errorf("未知审核决定 %q", d)
		}
	}
}

// 未通过时等待修改后的成果，再开启新一轮评审。
func reviewWork(run *workflows.Run, a application, panel map[string]bool, file *result) error {
	for round := 1; ; round++ {
		scope := run.Scope("review-" + strconv.Itoa(round))
		work, err := scope.WaitFor("deliverable", deliverable.token(a, round))
		if err != nil {
			return err
		}
		if strings.TrimSpace(work) == "" || work == file.Deliverable {
			return errors.New("评审须提交新版本的成果")
		}
		file.Deliverable = work
		yes, err := collectOpinions(scope, review.token(a, round), panel)
		if err != nil {
			return err
		}
		file.Reviews = append(file.Reviews, assessment{Deliverable: work, Yes: yes})
		if yes >= 2 {
			return nil
		}
	}
}

// Each read has a stable operation ID and the same cutoff. Rebuild pending
// from the original panel on replay, including when the same expert resubmits.
func collectOpinions(run *workflows.Run, token workflows.Token[opinion], panel map[string]bool) (int, error) {
	opened, err := run.Now("opened")
	if err != nil {
		return 0, err
	}
	cutoff := workflows.WithWaitDeadline(opened.Add(72 * time.Hour))
	inbox := run.Inbox("opinions", token)
	pending := maps.Clone(panel)
	yes := 0
	for read := 1; len(pending) > 0; read++ {
		vote, err := inbox.Next(strconv.Itoa(read), cutoff)
		if err != nil {
			return 0, err
		}
		if !pending[vote.ExpertID] {
			continue
		}
		delete(pending, vote.ExpertID)
		if vote.Approve {
			yes++
		}
	}
	return yes, nil
}

// 整改后只重走验收，不重复立项或评审。
func inspect(run *workflows.Run, a application, file *result) error {
	for round := 1; ; round++ {
		scope := run.Scope("acceptance-" + strconv.Itoa(round))
		d, err := scope.WaitFor("decision", acceptance.token(a, round))
		if err != nil {
			return err
		}
		file.AcceptanceRound = round
		switch d {
		case approve:
			file.Conclusion = "验收通过"
			return nil
		case reject:
			file.Conclusion = "验收未通过"
			return nil
		case revise:
			report, err := scope.WaitFor("report", rectification.token(a, round))
			if err != nil {
				return err
			}
			if strings.TrimSpace(report) == "" || report == file.Report {
				return errors.New("整改须提交新版本的报告")
			}
			file.Report = report
		default:
			return fmt.Errorf("未知验收决定 %q", d)
		}
	}
}
