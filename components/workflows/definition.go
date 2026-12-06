// Package workflows executes versioned, durable workflows.
package workflows

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/apus-run/gala/components/workflows/store"
)

type (
	DefinitionKey = store.DefinitionKey
	RunID         = store.RunID
	Status        = store.Status
	UniqueKey     = store.UniqueKey
	RunRecord     = store.RunRecord
)

const (
	StatusPending   = store.StatusPending
	StatusRunning   = store.StatusRunning
	StatusWaiting   = store.StatusWaiting
	StatusCompleted = store.StatusCompleted
	StatusFailed    = store.StatusFailed
	StatusCancelled = store.StatusCancelled
)

// Ref identifies a registered definition and binds its input and result types.
type Ref[In, Out any] struct{ key DefinitionKey }

func NewRef[In, Out any](key DefinitionKey) Ref[In, Out] {
	return Ref[In, Out]{key: key}
}

func (r Ref[In, Out]) Key() DefinitionKey { return r.key }

// Bind returns a registration function for a Worker that runs this handler.
func (r Ref[In, Out]) Bind(handle func(*Run, In) (Out, error), opts ...RegisterOption[In]) func(*Registry) error {
	opts = slices.Clone(opts)
	return func(registry *Registry) error { return registry.Register(r, handle, opts...) }
}

type Registry struct {
	mu   sync.RWMutex
	defs map[DefinitionKey]definition
}

type definition struct {
	handle   func(*Run, []byte) ([]byte, error)
	onFailed func(context.Context, Codec, []byte, error) error
}

type registration[In any] struct {
	onFailed func(context.Context, In, error) error
}

type RegisterOption[In any] func(*registration[In])

func WithOnFailed[In any](fn func(context.Context, In, error) error) RegisterOption[In] {
	return func(o *registration[In]) { o.onFailed = fn }
}

func NewRegistry() *Registry { return &Registry{} }

func (r *Registry) Register[In, Out any](
	ref Ref[In, Out],
	handle func(*Run, In) (Out, error),
	opts ...RegisterOption[In],
) error {
	if !ref.key.Valid() || handle == nil {
		return fmt.Errorf("%w: a versioned definition and handler are required", store.ErrInvalid)
	}
	var options registration[In]
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	d := definition{
		handle: func(run *Run, data []byte) ([]byte, error) {
			var input In
			ctx := run.Context()
			if err := run.state.codec.Unmarshal(ctx, data, &input); err != nil {
				return nil, run.codecError(fmt.Errorf("workflows: decode input for %s: %w", ref.key, err), false)
			}
			output, err := handle(run, input)
			if err != nil {
				return nil, err
			}
			encoded, err := run.state.codec.Marshal(ctx, output)
			if err != nil {
				return nil, run.codecError(fmt.Errorf("workflows: encode result for %s: %w", ref.key, err), false)
			}
			return encoded, nil
		},
	}
	if options.onFailed != nil {
		d.onFailed = func(ctx context.Context, codec Codec, data []byte, cause error) error {
			var input In
			if err := codec.Unmarshal(ctx, data, &input); err != nil {
				return err
			}
			return options.onFailed(ctx, input, cause)
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.defs[ref.key]; exists {
		return fmt.Errorf("workflows: definition %s is already registered", ref.key)
	}
	if r.defs == nil {
		r.defs = make(map[DefinitionKey]definition)
	}
	r.defs[ref.key] = d
	return nil
}

func (r *Registry) snapshot() map[DefinitionKey]definition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return maps.Clone(r.defs)
}
