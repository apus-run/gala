package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/apus-run/gala/components/workflows/store"
)

// Codec encodes and decodes durable payloads. Wrap recoverable I/O failures
// with ErrCodecIO so the Worker can retry without exhausting step attempts.
type Codec interface {
	ID() string
	Marshal(ctx context.Context, value any) ([]byte, error)
	Unmarshal(ctx context.Context, data []byte, value any) error
}

type JSONCodec struct{}

func (JSONCodec) ID() string { return "json.v1" }

func (JSONCodec) Marshal(ctx context.Context, value any) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

func (JSONCodec) Unmarshal(ctx context.Context, data []byte, value any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

type Wakeup struct {
	RunID RunID
	Queue string
	At    time.Time
}

type Notifier interface {
	Notify(ctx context.Context, wakeup Wakeup) error
}

type NotifierFunc func(context.Context, Wakeup) error

func (f NotifierFunc) Notify(ctx context.Context, wakeup Wakeup) error { return f(ctx, wakeup) }

type MetadataPropagator interface {
	Extract(ctx context.Context) map[string]string
	Inject(ctx context.Context, meta map[string]string) context.Context
}

// Option configures shared settings for either a [Client] or a [Worker].
// Use [WithOptions] to group options or [OptionFunc] to define one.
type Option interface {
	ClientOption
	WorkerOption
	apply(*Options) error
}

// OptionFunc adapts a function to [Option]. Return an error from the function
// or from a nested [Options.Apply] call to stop construction.
type OptionFunc func(*Options) error

func (f OptionFunc) apply(o *Options) error             { return f(o) }
func (f OptionFunc) applyClient(o *clientOptions) error { return f(&o.env) }
func (f OptionFunc) applyWorker(o *workerOptions) error { return f(&o.env) }

// Options holds the shared settings used to construct a client or worker.
// Start with [DefaultOptions] or [NewOptions]. Each constructor takes its own snapshot.
type Options struct {
	clock      func() time.Time
	codec      Codec
	decoders   map[string]Codec
	notifier   Notifier
	propagator MetadataPropagator
	logger     *slog.Logger
}

// DefaultOptions returns an independent configuration using the system clock,
// [JSONCodec] and the default slog logger.
func DefaultOptions() *Options {
	codec := JSONCodec{}
	return &Options{
		clock:    time.Now,
		codec:    codec,
		decoders: map[string]Codec{codec.ID(): codec},
		logger:   slog.Default(),
	}
}

// NewOptions applies opts to fresh defaults and returns the first option error.
// Use [Options.Validate] to check the resulting configuration.
func NewOptions(opts ...Option) (*Options, error) {
	o := DefaultOptions()
	if err := o.Apply(opts...); err != nil {
		return nil, err
	}
	return o, nil
}

// Apply applies non-nil options in order. It stops at the first error and keeps
// changes already made. Callers must serialize access to the same configuration.
func (o *Options) Apply(opts ...Option) error {
	for _, opt := range opts {
		if isNil(opt) {
			continue
		}
		if err := opt.apply(o); err != nil {
			return err
		}
	}
	return nil
}

// Validate checks that the shared settings can be used by a client or worker.
func (o *Options) Validate() error {
	if o.clock == nil || o.codec == nil || o.logger == nil {
		return fmt.Errorf("%w: shared options require a clock, codec and logger", store.ErrInvalid)
	}
	return nil
}

// WithOptions groups shared options for use with [NewClient], [NewWorker] or
// [Client.NewWorker]. It copies the slice and applies its non-nil options in
// order at the group's position in each constructor call.
func WithOptions(opts ...Option) Option {
	opts = slices.Clone(opts)
	return OptionFunc(func(o *Options) error { return o.Apply(opts...) })
}

// WithCodec registers the codec on either role and selects it for runs started by the client.
func WithCodec(codec Codec) Option {
	return OptionFunc(func(o *Options) error { return o.addCodec(codec, true) })
}

// WithDecoder registers a codec for reading runs that use its ID.
func WithDecoder(codec Codec) Option {
	return OptionFunc(func(o *Options) error { return o.addCodec(codec, false) })
}

// WithNotifier sets the notifier for workflow wakeups.
func WithNotifier(notifier Notifier) Option {
	return OptionFunc(func(o *Options) error {
		if !isNil(notifier) {
			o.notifier = notifier
		}
		return nil
	})
}

// WithPropagator sets how the client captures context metadata and the worker restores it.
func WithPropagator(propagator MetadataPropagator) Option {
	return OptionFunc(func(o *Options) error {
		if !isNil(propagator) {
			o.propagator = propagator
		}
		return nil
	})
}

// WithClock sets the logical clock for workflow timestamps, waits and retries.
// The store uses its own clock for leases.
func WithClock(now func() time.Time) Option {
	return OptionFunc(func(o *Options) error {
		if now != nil {
			o.clock = now
		}
		return nil
	})
}

// WithLogger sets the logger used for workflow diagnostics.
func WithLogger(logger *slog.Logger) Option {
	return OptionFunc(func(o *Options) error {
		if logger != nil {
			o.logger = logger
		}
		return nil
	})
}

func (o *Options) addCodec(codec Codec, encode bool) error {
	var id string
	if !isNil(codec) {
		id = codec.ID()
	}
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("%w: codec and codec ID are required", store.ErrInvalid)
	}
	// Constructed clients and workers may still use the previous map.
	decoders := make(map[string]Codec, len(o.decoders)+1)
	maps.Copy(decoders, o.decoders)
	decoders[id] = codec
	o.decoders = decoders
	if encode {
		o.codec = codec
	}
	return nil
}

func (o Options) decoder(id string) (Codec, error) {
	codec, ok := o.decoders[id]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrCodecUnavailable, id)
	}
	return codec, nil
}

func (o Options) now() time.Time { return o.clock().UTC() }

func (o Options) wake(ctx context.Context, persistence any, target store.DueRun) {
	if o.notifier == nil {
		return
	}
	afterCommit(ctx, persistence, func(ctx context.Context) {
		wakeup := Wakeup{RunID: target.ID, Queue: target.Queue, At: target.WakeAt}
		if err := o.notifier.Notify(ctx, wakeup); err != nil {
			o.logger.WarnContext(ctx, "workflow wakeup failed", "run_id", target.ID, "error", err)
		}
	})
}

func afterCommit(ctx context.Context, persistence any, fn func(context.Context)) {
	if scheduler, ok := persistence.(store.CommitScheduler); ok {
		scheduler.AfterCommit(ctx, fn)
		return
	}
	fn(ctx)
}

func isNil(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}
