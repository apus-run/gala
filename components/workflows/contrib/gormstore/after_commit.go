package gormstore

import (
	"context"
	"errors"
	"slices"

	"github.com/apus-run/gala/components/workflows"
)

// ErrAfterCommit indicates that the database committed and a callback failed.
var ErrAfterCommit = errors.New("workflows: after-commit callback failed")

// ErrAfterCommitUnavailable indicates that the callback requires an active
// transaction managed by Transaction.
var ErrAfterCommitUnavailable = errors.New("workflows: after-commit callback requires an active managed transaction")

// AfterCommit registers fn on the active Transaction in ctx. With a context
// outside Transaction, it calls fn immediately.
func AfterCommit(ctx context.Context, fn func(context.Context) error) error {
	if fn == nil {
		return nil
	}
	hooks := contextHooks(ctx)
	if hooks == nil {
		return fn(ctx)
	}
	if !hooks.managed || !hooks.append(fn) {
		return ErrAfterCommitUnavailable
	}
	return nil
}

// StartAfterCommit starts a workflow using a Client whose store can be accessed
// after the transaction commits.
func StartAfterCommit[In, Out any](
	ctx context.Context, client *workflows.Client, ref workflows.Ref[In, Out], input In, opts ...workflows.StartOption,
) error {
	opts = slices.Clone(opts)
	return AfterCommit(ctx, func(ctx context.Context) error {
		_, err := client.Start(ctx, ref, input, opts...)
		return err
	})
}

// StartOnceAfterCommit starts or reuses a workflow after commit using key.
func StartOnceAfterCommit[In, Out any](
	ctx context.Context, client *workflows.Client, ref workflows.Ref[In, Out], key workflows.UniqueKey, input In,
	opts ...workflows.StartOption,
) error {
	opts = slices.Clone(opts)
	return AfterCommit(ctx, func(ctx context.Context) error {
		_, err := client.StartOnce(ctx, ref, key, input, opts...)
		return err
	})
}

// SignalAfterCommit delivers a signal after commit. The signal's RunID and
// MessageID are used for ownership and deduplication.
func SignalAfterCommit[T any](ctx context.Context, client *workflows.Client, signal workflows.Signal[T]) error {
	return AfterCommit(ctx, func(ctx context.Context) error {
		_, err := client.Signal(ctx, signal)
		return err
	})
}
