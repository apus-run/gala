package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/memory"
)

func Example() {
	if err := demo(context.Background()); err != nil {
		panic(err)
	}
	// Output:
	// 首次推进 waiting
	// 再次推进 completed
	// 审批通过 true
}

func Example_customOption() {
	withDepartment := func(name string) workflows.Option {
		return workflows.OptionFunc(func(o *workflows.Options) error {
			if name == "" {
				return errors.New("缺少审批部门")
			}
			return o.Apply(workflows.WithLogger(slog.Default().With("department", name)))
		})
	}

	common := []workflows.Option{withDepartment("finance"), workflows.WithClock(time.Now)}
	shared := workflows.WithOptions(common...)
	s := memory.New()
	_, clientErr := workflows.NewClient(s, shared, workflows.WithDefaultQueue("expenses"))
	_, workerErr := workflows.NewWorker(s, workflows.NewRegistry(), shared, workflows.WithQueues("expenses"))
	fmt.Println(clientErr == nil, workerErr == nil)

	_, err := workflows.NewClient(s, withDepartment(""))
	fmt.Println(err)
	// Output:
	// true true
	// 缺少审批部门
}

func Example_continuation() {
	ctx := context.Background()
	start := time.Now()
	now := start
	const interval = time.Minute
	pages := workflows.NewRef[int, int](workflows.DefinitionKey{Name: "import.pages", Version: 1})
	opts := []workflows.StartOption{workflows.WithDelay(interval)}
	handler := func(run *workflows.Run, page int) (int, error) {
		if page == 1 {
			return 0, run.ContinueAsNew(pages, page+1, opts...)
		}
		return page, nil
	}
	client, err := workflows.NewClient(memory.New(), workflows.WithClock(func() time.Time { return now }))
	if err != nil {
		panic(err)
	}
	worker, err := client.NewWorker(pages.Bind(handler))
	if err != nil {
		panic(err)
	}
	handle, err := client.Start(ctx, pages, 1, opts...)
	if err != nil {
		panic(err)
	}
	for {
		result, err := worker.Advance(ctx, handle.ID())
		if err != nil {
			panic(err)
		}
		if result.State == workflows.AdvanceNotDue {
			now = now.Add(interval)
			continue
		}
		page, err := handle.Result(ctx)
		if next, ok := errors.AsType[*workflows.ContinuedError](err); ok {
			handle = client.Attach(pages, next.NextRunID)
			continue
		}
		if err != nil {
			panic(err)
		}
		fmt.Println(page, now.Sub(start))
		break
	}
	// Output: 2 2m0s
}

func TestApprovalDeadline(t *testing.T) {
	now := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	opts := []workflows.Option{
		workflows.WithClock(func() time.Time { return now }),
		workflows.WithLogger(slog.New(slog.NewTextHandler(t.Output(), nil))),
	}
	shared := workflows.WithOptions(opts...)
	s := memory.New()
	const queue = "expenses"
	client, err := workflows.NewClient(s, shared, workflows.WithDefaultQueue(queue))
	if err != nil {
		t.Fatal(err)
	}
	registry := workflows.NewRegistry()
	if err := registry.Register(approval, approve); err != nil {
		t.Fatal(err)
	}
	worker, err := workflows.NewWorker(s, registry, shared, workflows.WithQueues(queue))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	handle, err := client.Start(ctx, approval, "42")
	if err != nil {
		t.Fatal(err)
	}
	waiting, err := worker.Advance(ctx, handle.ID())
	if err != nil || waiting.Status != workflows.StatusWaiting || !waiting.WakeAt.Equal(now.Add(24*time.Hour)) {
		t.Fatalf("first advance = %+v, %v", waiting, err)
	}
	now = waiting.WakeAt
	finished, err := worker.Advance(ctx, handle.ID())
	if err != nil || finished.Status != workflows.StatusFailed {
		t.Fatalf("advance at deadline = %+v, %v", finished, err)
	}
	_, err = handle.Result(ctx)
	failure, ok := errors.AsType[*workflows.RunError](err)
	if !ok || failure.Message != workflows.ErrWaitTimeout.Error() {
		t.Fatalf("result error = %v, want a wait timeout", err)
	}
}
