package workflows

import (
	"context"
	"slices"

	"github.com/apus-run/gala/components/workflows/store"
)

type Attempt struct {
	RunID          RunID
	Step           store.OperationKey
	Number         int
	IdempotencyKey string
}

type attemptKey struct{}

func CurrentAttempt(ctx context.Context) (Attempt, bool) {
	attempt, ok := ctx.Value(attemptKey{}).(Attempt)
	return attempt, ok
}

type StepInfo struct {
	RunID      RunID
	Definition DefinitionKey
	StepKey    string
	Attempt    int
	Replayed   bool
}

type RunFunc func(context.Context, RunRecord) ([]byte, error)
type RunMiddleware func(RunFunc) RunFunc
type StepFunc func(context.Context, StepInfo) (any, error)
type StepMiddleware func(StepFunc) StepFunc

func chainRun(middlewares []RunMiddleware, next RunFunc) RunFunc {
	for _, mw := range slices.Backward(middlewares) {
		if mw != nil {
			next = mw(next)
		}
	}
	return next
}

func chainStep(middlewares []StepMiddleware, next StepFunc) StepFunc {
	for _, mw := range slices.Backward(middlewares) {
		if mw != nil {
			next = mw(next)
		}
	}
	return next
}
