package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/memory"
	"github.com/apus-run/gala/components/workflows/store"
)

func Example() {
	main()
	// Output:
	// 申报 org7/2026/A-17 申报书-v1
	// 审核 第 1 轮退回补正，第 2 轮通过
	// 立项 P-083 任务书-v1 申报书-v2
	// 评审 第 1 轮 成果-v1，1 票同意
	// 评审 第 2 轮 成果-v2，2 票同意
	// 验收 提交整改报告-v1，第 2 轮验收通过
	// 归档 P-083 成果-v2
}

type scenario struct {
	demo
	now   time.Time
	saved []result
}

func newScenario(t *testing.T) *scenario {
	t.Helper()
	return launch(t, memory.New())
}

func launch(t *testing.T, persistence store.ClientStore) *scenario {
	t.Helper()
	s := &scenario{now: time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)}
	s.app = application{Unit: "org7", Batch: "2026", Number: "A-17", Materials: "application-v1"}
	client, err := workflows.NewClient(persistence, workflows.WithClock(func() time.Time { return s.now }))
	if err != nil {
		t.Fatal(err)
	}
	s.client = client
	s.restart(t)
	started, err := submit(t.Context(), client, s.app)
	if err != nil || !started.Created {
		t.Fatalf("first submission = %+v, %v", started, err)
	}
	s.id = started.Run.ID()
	return s
}

func (s *scenario) restart(t *testing.T) {
	t.Helper()
	o := office{save: func(_ context.Context, file result) error {
		s.saved = append(s.saved, file)
		return nil
	}}
	worker, err := s.client.NewWorker(lifecycle.Bind(o.process))
	if err != nil {
		t.Fatal(err)
	}
	s.worker = worker
}

func (s *scenario) sendOK[T any](t *testing.T, task task[T], round int, id string, value T) {
	t.Helper()
	if err := s.send(t.Context(), task, round, id, value); err != nil {
		t.Fatalf("%s/%d %s: %v", task, round, id, err)
	}
}

func (s *scenario) wait[T any](t *testing.T, task task[T], round int) workflows.WaitInfo {
	t.Helper()
	w, found, err := s.client.WaitingFor(t.Context(), task.token(s.app, round))
	if err != nil || !found || w.RunID != s.id {
		t.Fatalf("expected wait for %s/%d, got %+v, %t, %v", task, round, w, found, err)
	}
	return w
}

func (s *scenario) completed(t *testing.T, want string) result {
	t.Helper()
	got, err := s.client.Attach(lifecycle, s.id).Result(t.Context())
	if err != nil || got.Conclusion != want {
		t.Fatalf("expected %s, got %+v, %v", want, got, err)
	}
	return got
}

func approvedGrant() grant {
	return grant{Approved: true, ProjectID: "P-083", TaskBook: "brief-v1", Experts: [3]string{"A", "B", "C"}}
}

func (s *scenario) startReview(t *testing.T) {
	t.Helper()
	// The first decision can arrive before any Worker has run.
	s.sendOK(t, audit, 1, "audit", approve)
	s.sendOK(t, funding, 1, "grant", approvedGrant())
	s.sendOK(t, deliverable, 1, "work", "work-v1")
}

func (s *scenario) passReview(t *testing.T, round int) {
	t.Helper()
	s.sendOK(t, review, round, "a", opinion{"A", true})
	s.sendOK(t, review, round, "b", opinion{"B", true})
	s.wait(t, review, round) // Two yes votes still require the third opinion.
	s.sendOK(t, review, round, "c", opinion{"C", false})
}

func TestSubmissionIdentityAndEarlyAudit(t *testing.T) {
	s := newScenario(t)
	ctx := t.Context()
	duplicate := s.app
	duplicate.Materials = "changed"
	reused, err := submit(ctx, s.client, duplicate)
	if err != nil || reused.Created || reused.Run.ID() != s.id {
		t.Fatalf("duplicate = %+v, %v", reused, err)
	}
	for _, other := range []application{
		{Unit: "org8", Batch: "2026", Number: "A-17", Materials: "v1"},
		{Unit: "org7", Batch: "2027", Number: "A-17", Materials: "v1"},
		{Unit: "org7/2026", Batch: "A", Number: "17", Materials: "v1"},
		{Unit: "org7", Batch: "2026/A", Number: "17", Materials: "v1"},
	} {
		created, err := submit(ctx, s.client, other)
		if err != nil || !created.Created || created.Run.ID() == s.id {
			t.Fatalf("other application %v: %+v %v", other, created, err)
		}
	}
	empty := s.app
	empty.Number = " "
	if _, err := submit(ctx, s.client, empty); err == nil {
		t.Fatal("accepted empty application number")
	}
	// An early signal is stored, although there is no active wait yet.
	ack, err := s.client.Signal(ctx, workflows.Signal[decision]{
		RunID: s.id, Token: audit.token(s.app, 1), MessageID: "early", Value: reject,
	})
	if err != nil || ack.Kind != workflows.SignalStored || ack.Ready {
		t.Fatalf("early signal %+v %v", ack, err)
	}
	if err := s.advance(ctx); err != nil {
		t.Fatal(err)
	}
	got := s.completed(t, "审核未通过")
	if got.Materials != s.app.Materials || len(s.saved) != 0 {
		t.Fatalf("changed application %+v", got)
	}
	reused, err = submit(ctx, s.client, s.app)
	if err != nil || reused.Created || reused.Run.ID() != s.id {
		t.Fatalf("resubmitted ended run %+v, %v", reused, err)
	}
}

func TestCorrectionsAndSeparateRounds(t *testing.T) {
	s := newScenario(t)
	ctx := t.Context()
	if err := s.advance(ctx); err != nil {
		t.Fatal(err)
	}
	s.wait(t, audit, 1)
	s.sendOK(t, audit, 1, "decision", revise)
	s.wait(t, supplement, 1)
	s.sendOK(t, supplement, 1, "resubmit", "application-v2")
	s.wait(t, audit, 2)
	s.sendOK(t, audit, 2, "decision", approve)
	s.sendOK(t, funding, 1, "grant", approvedGrant())
	if len(s.saved) != 1 || s.saved[0].Materials != "application-v2" || s.saved[0].Conclusion != "已立项" {
		t.Fatalf("registration %+v", s.saved)
	}

	s.sendOK(t, deliverable, 1, "work", "work-v1")
	for _, v := range []opinion{{"A", false}, {"B", true}, {"C", false}} {
		s.sendOK(t, review, 1, v.ExpertID, v)
	}
	s.wait(t, deliverable, 2)
	s.sendOK(t, deliverable, 2, "work", "work-v2")
	s.passReview(t, 2)
	s.sendOK(t, acceptance, 1, "inspect", revise)
	s.wait(t, rectification, 1)
	s.sendOK(t, rectification, 1, "fix", "report-v1")
	s.wait(t, acceptance, 2)

	// An old task may still own its token. A message on that token cannot
	// satisfy the next round, even if the upstream event ID is new.
	old, err := s.client.Signal(ctx, workflows.Signal[decision]{
		RunID: s.id, Token: acceptance.token(s.app, 1), MessageID: "late", Value: approve,
	})
	if err != nil || old.Kind != workflows.SignalStored || old.Ready {
		t.Fatalf("stale signal %+v %v", old, err)
	}
	if err := s.advance(ctx); err == nil {
		t.Fatal("advanced without a second decision")
	}
	s.wait(t, acceptance, 2)
	s.restart(t)
	s.sendOK(t, acceptance, 2, "inspect", approve)
	got := s.completed(t, "验收通过")
	want := []assessment{{"work-v1", 1}, {"work-v2", 2}}
	if got.Application != "org7/2026/A-17" || got.ProjectID != "P-083" || got.TaskBook != "brief-v1" ||
		got.AcceptanceRound != 2 || got.Report != "report-v1" || got.Deliverable != "work-v2" || !slices.Equal(got.Reviews, want) {
		t.Fatalf("unexpected final file %+v", got)
	}
	if len(s.saved) != 2 || s.saved[1].Conclusion != got.Conclusion || !slices.Equal(s.saved[1].Reviews, want) {
		t.Fatalf("expected one registration and one archive, got %+v", s.saved)
	}
}

func TestExpertAndMessageDeduplicationAcrossReplay(t *testing.T) {
	s := newScenario(t)
	s.startReview(t)
	s.sendOK(t, review, 1, "m1", opinion{"A", true})
	ack, err := s.client.Signal(t.Context(), workflows.Signal[opinion]{
		RunID: s.id, Token: review.token(s.app, 1), MessageID: "m1", Value: opinion{"A", false},
	})
	if err != nil || ack.Kind != workflows.SignalDuplicate {
		t.Fatalf("duplicate %+v %v", ack, err)
	}
	s.sendOK(t, review, 1, "m2", opinion{"A", false})
	s.sendOK(t, review, 1, "unknown", opinion{"other", true})
	s.sendOK(t, review, 1, "m3", opinion{"B", false})
	s.restart(t)
	if w := s.wait(t, review, 1); w.Sequence != 5 {
		t.Fatalf("next read %+v", w)
	}
	s.sendOK(t, review, 1, "m4", opinion{"C", true})
	s.wait(t, acceptance, 1)
	s.sendOK(t, acceptance, 1, "inspect", reject)
	got := s.completed(t, "验收未通过")
	if !slices.Equal(got.Reviews, []assessment{{"work-v1", 2}}) || len(s.saved) != 2 {
		t.Fatalf("result %+v, writes %+v", got, s.saved)
	}
}

func TestReviewDeadline(t *testing.T) {
	for _, timely := range []bool{true, false} {
		name := "late"
		if timely {
			name = "exactly at cutoff"
		}
		t.Run(name, func(t *testing.T) {
			s := newScenario(t)
			s.startReview(t)
			cutoff := s.now.Add(72 * time.Hour)
			s.now = s.now.Add(48 * time.Hour)
			s.sendOK(t, review, 1, "a", opinion{"A", true})
			s.sendOK(t, review, 1, "b", opinion{"B", true})
			s.restart(t)
			if w := s.wait(t, review, 1); !w.Deadline.Equal(cutoff) {
				t.Fatalf("deadline moved to %v", w.Deadline)
			}
			s.now = cutoff
			if !timely {
				s.now = s.now.Add(time.Second)
			}
			ack, err := s.client.Signal(t.Context(), workflows.Signal[opinion]{
				RunID: s.id, Token: review.token(s.app, 1), MessageID: "c", Value: opinion{"C", false},
			})
			if err != nil || ack.Kind != workflows.SignalStored || ack.Ready != timely {
				t.Fatalf("receipt %+v %v", ack, err)
			}
			s.now = cutoff.Add(time.Hour) // Both runs resume after the cutoff.
			if err := s.advance(t.Context()); err != nil {
				t.Fatal(err)
			}
			if timely {
				s.wait(t, acceptance, 1)
			} else {
				file := s.completed(t, "评审超时转人工")
				if len(file.Reviews) != 0 || file.AcceptanceRound != 0 {
					t.Fatalf("advanced with an incomplete panel %+v", file)
				}
			}
		})
	}
}

func TestNotFunded(t *testing.T) {
	s := newScenario(t)
	s.sendOK(t, audit, 1, "decision", approve)
	s.sendOK(t, funding, 1, "grant", grant{Approved: false})
	file := s.completed(t, "未立项")
	if file.ProjectID != "" || len(s.saved) != 0 {
		t.Fatalf("created project despite denial: %+v", file)
	}
}

func TestUnroutableAndDuplicateSignals(t *testing.T) {
	s := newScenario(t)
	ctx := t.Context()
	if err := s.send(ctx, acceptance, 1, "unrelated", approve); err == nil {
		t.Fatal("accepted decision without a task")
	}
	if err := s.send(ctx, audit, 1, "", approve); err == nil {
		t.Fatal("accepted empty message ID")
	}
	s.sendOK(t, audit, 1, "decision", approve)
	s.sendOK(t, audit, 1, "decision", reject)
	s.wait(t, funding, 1)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.advance(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled advance: %v", err)
	}
}

func TestInvalidDecisionsAndVersions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		send    func(*testing.T, *scenario) error
		message string
	}{
		{"audit", func(t *testing.T, s *scenario) error {
			return s.send(t.Context(), audit, 1, "bad", decision("unknown"))
		}, "未知审核决定"},
		{"resubmission", func(t *testing.T, s *scenario) error {
			s.sendOK(t, audit, 1, "return", revise)
			return s.send(t.Context(), supplement, 1, "bad", s.app.Materials)
		}, "补正须提交新版本"},
		{"missing grant", func(t *testing.T, s *scenario) error {
			s.sendOK(t, audit, 1, "audit", approve)
			return s.send(t.Context(), funding, 1, "bad", grant{Approved: true})
		}, "立项缺少"},
		{"repeated expert", func(t *testing.T, s *scenario) error {
			s.sendOK(t, audit, 1, "audit", approve)
			g := approvedGrant()
			g.Experts[2] = "A"
			return s.send(t.Context(), funding, 1, "bad", g)
		}, "专家名单无效"},
		{"empty deliverable", func(t *testing.T, s *scenario) error {
			s.sendOK(t, audit, 1, "audit", approve)
			s.sendOK(t, funding, 1, "grant", approvedGrant())
			return s.send(t.Context(), deliverable, 1, "bad", " ")
		}, "评审须提交新版本"},
		{"acceptance", func(t *testing.T, s *scenario) error {
			s.startReview(t)
			s.passReview(t, 1)
			return s.send(t.Context(), acceptance, 1, "bad", decision("unknown"))
		}, "未知验收决定"},
		{"missing report", func(t *testing.T, s *scenario) error {
			s.startReview(t)
			s.passReview(t, 1)
			s.sendOK(t, acceptance, 1, "inspect", revise)
			return s.send(t.Context(), rectification, 1, "bad", "")
		}, "整改须提交新版本"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newScenario(t)
			err := tc.send(t, s)
			if !errors.Is(err, workflows.ErrRunFailed) || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("got %v, want failed run with %q", err, tc.message)
			}
		})
	}
}

func TestRegistrationRetryUsesTheSameIdempotencyKey(t *testing.T) {
	s := newScenario(t)
	var attempts []workflows.Attempt
	o := office{save: func(ctx context.Context, file result) error {
		attempt, ok := workflows.CurrentAttempt(ctx)
		if !ok {
			return errors.New("missing attempt context")
		}
		attempts = append(attempts, attempt)
		if len(attempts) == 1 {
			return errors.New("registry busy")
		}
		return nil
	}}
	worker, err := s.client.NewWorker(lifecycle.Bind(o.process))
	if err != nil {
		t.Fatal(err)
	}
	s.worker = worker
	s.sendOK(t, audit, 1, "audit", approve)
	s.sendOK(t, funding, 1, "grant", approvedGrant())
	info, found, err := s.client.Find(t.Context(), s.id)
	if err != nil || !found || info.Status != workflows.StatusWaiting || !info.WakeAt.Equal(s.now.Add(time.Second)) {
		t.Fatalf("after transient error: %+v, %v", info, err)
	}
	s.now = info.WakeAt
	if err := s.advance(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.wait(t, deliverable, 1)
	if len(attempts) != 2 || attempts[0].Number != 1 || attempts[1].Number != 2 ||
		attempts[0].IdempotencyKey == "" || attempts[0].IdempotencyKey != attempts[1].IdempotencyKey {
		t.Fatalf("registration attempts %+v", attempts)
	}
}

type clockWriteFault struct {
	*memory.Store
	err error
}

func (s *clockWriteFault) Record(ctx context.Context, lease store.Lease, entry store.Entry) error {
	if entry.Key.Kind == store.OperationClock && s.err != nil {
		err := s.err
		s.err = nil
		return err
	}
	return s.Store.Record(ctx, lease, entry)
}

func TestRecoverInterruptedReviewWithoutRegisteringTwice(t *testing.T) {
	fault := errors.New("journal temporarily unavailable")
	s := launch(t, &clockWriteFault{Store: memory.New(), err: fault})
	s.sendOK(t, audit, 1, "audit", approve)
	s.sendOK(t, funding, 1, "grant", approvedGrant())
	if err := s.send(t.Context(), deliverable, 1, "work", "work-v1"); !errors.Is(err, fault) {
		t.Fatalf("expected failed journal write, got %v", err)
	}
	s.restart(t)
	s.now = s.now.Add(time.Second)
	if err := s.advance(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.passReview(t, 1)
	s.sendOK(t, acceptance, 1, "inspect", approve)
	got := s.completed(t, "验收通过")
	if got.Deliverable != "work-v1" || len(s.saved) != 2 || s.saved[0].Conclusion != "已立项" || s.saved[1].Conclusion != "验收通过" {
		t.Fatalf("after recovery: %+v, writes %+v", got, s.saved)
	}
}
