// Command quickstart runs a workflow through submission, a wait, and a callback.
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/memory"
)

var approval = workflows.NewRef[string, bool](workflows.DefinitionKey{Name: "expense.approval", Version: 1})

func decisionToken(expenseID string) workflows.Token[bool] {
	return workflows.Token[bool]("expense/" + expenseID + "/decision")
}

func approve(run *workflows.Run, expenseID string) (bool, error) {
	deadline := run.CreatedAt().Add(24 * time.Hour)
	return run.WaitFor("decision", decisionToken(expenseID), workflows.WithWaitDeadline(deadline))
}

func main() {
	if err := demo(context.Background()); err != nil {
		log.Fatal(err)
	}
}

func demo(ctx context.Context) error {
	client, err := workflows.NewClient(memory.New())
	if err != nil {
		return err
	}
	worker, err := client.NewWorker(approval.Bind(approve))
	if err != nil {
		return err
	}

	const expenseID = "42"
	token := decisionToken(expenseID)
	key := workflows.UniqueKey{Value: expenseID, KeepAfterFinish: true}
	started, err := client.StartOnce(ctx, approval, key, expenseID,
		workflows.WithClaim(token), workflows.WithAttributes(map[string]string{"expense_id": expenseID}))
	if err != nil {
		return err
	}
	id := started.Run.ID()
	first, err := worker.Advance(ctx, id)
	if err != nil {
		return err
	}
	fmt.Println("首次推进", first.Status)

	// In a service this call belongs in the authenticated callback handler.
	delivery, err := client.Signal(ctx, workflows.Signal[bool]{
		RunID: id, Token: token, MessageID: "decision-42-1", Value: true,
	})
	if err != nil {
		return err
	}
	if delivery.Kind != workflows.SignalStored && delivery.Kind != workflows.SignalDuplicate {
		return fmt.Errorf("审批事件没有活动的接收实例 %s", id)
	}
	second, err := worker.Advance(ctx, id)
	if err != nil {
		return err
	}
	fmt.Println("再次推进", second.Status)
	approved, err := started.Run.Result(ctx)
	if err != nil {
		return err
	}
	fmt.Println("审批通过", approved)
	return nil
}
