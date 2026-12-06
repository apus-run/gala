package workflows_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/claimcheck"
	"github.com/apus-run/gala/components/workflows/memory"
	"github.com/apus-run/gala/components/workflows/store"
)

type requestIDPropagator struct{}

func (p requestIDPropagator) Extract(ctx context.Context) map[string]string {
	id, _ := ctx.Value(p).(string)
	return map[string]string{"request_id": id}
}

func (p requestIDPropagator) Inject(ctx context.Context, meta map[string]string) context.Context {
	return context.WithValue(ctx, p, meta["request_id"])
}

func TestNilConstructorOptions(t *testing.T) {
	var optional workflows.Option
	var fn workflows.OptionFunc
	var missing *workflows.OptionFunc
	group := workflows.WithOptions(workflows.WithOptions(optional, fn, missing), nil)
	s := memory.New()
	client := newClient(t, s, nil, optional, fn, missing, group)
	newWorker(t, s, workflows.NewRegistry(), nil, optional, fn, missing, group)
	_, err := client.NewWorker(func(*workflows.Registry) error { return nil }, optional, fn, missing, group)
	check(t, err)
}

type optionEntry struct {
	name string
	call func(first, next workflows.Option) (returnedValue bool, err error)
}

func (e optionEntry) runInvalid(t *testing.T, first, next workflows.Option) error {
	t.Helper()
	returned, err := e.call(first, next)
	if returned {
		t.Errorf("%s returned a non-nil value for invalid options (error = %v)", e.name, err)
	}
	return err
}

func optionEntries(t *testing.T) []optionEntry {
	t.Helper()
	s := memory.New()
	client := newClient(t, s)
	register := func(*workflows.Registry) error { return nil }
	return []optionEntry{
		{"Options.Apply", func(first, next workflows.Option) (bool, error) {
			return false, workflows.DefaultOptions().Apply(first, next)
		}},
		{"NewOptions", func(first, next workflows.Option) (bool, error) {
			o, err := workflows.NewOptions(first, next)
			return o != nil, err
		}},
		{"NewClient", func(first, next workflows.Option) (bool, error) {
			c, err := workflows.NewClient(s, first, next)
			return c != nil, err
		}},
		{"NewWorker", func(first, next workflows.Option) (bool, error) {
			w, err := workflows.NewWorker(s, workflows.NewRegistry(), first, next)
			return w != nil, err
		}},
		{"Client.NewWorker", func(first, next workflows.Option) (bool, error) {
			w, err := client.NewWorker(register, first, next)
			return w != nil, err
		}},
	}
}

func TestOptionFuncPropagatesFirstError(t *testing.T) {
	rejected := errors.New("configuration rejected")
	stop := workflows.OptionFunc(func(*workflows.Options) error { return rejected })
	for _, entry := range optionEntries(t) {
		t.Run(entry.name, func(t *testing.T) {
			next := workflows.OptionFunc(func(*workflows.Options) error {
				t.Fatal("applied an option after an error")
				return nil
			})
			group := workflows.WithOptions(workflows.WithOptions(stop, next), next)
			if err := entry.runInvalid(t, group, next); err != rejected {
				t.Errorf("error = %v, want the original error", err)
			}
		})
	}
}

func TestSharedOptionsValidation(t *testing.T) {
	clearOptions := workflows.OptionFunc(func(o *workflows.Options) error {
		*o = workflows.Options{}
		return nil
	})
	o, err := workflows.NewOptions(clearOptions)
	check(t, err)
	if err := o.Validate(); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("Validate on empty options = %v, want ErrInvalid", err)
	}
	check(t, workflows.DefaultOptions().Validate())
	s := memory.New()
	if c, err := workflows.NewClient(s, clearOptions); c != nil || !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("NewClient returned %v, %v, want nil and ErrInvalid", c, err)
	}
	if w, err := workflows.NewWorker(s, workflows.NewRegistry(), clearOptions); w != nil || !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("NewWorker returned %v, %v, want nil and ErrInvalid", w, err)
	}
	clock := workflows.WithClock(time.Now)
	if err := o.Apply(clock, workflows.WithCodec(nil)); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("Apply error = %v, want ErrInvalid", err)
	}
	// The clock applied before the error is still present.
	remaining := workflows.WithOptions(workflows.WithCodec(workflows.JSONCodec{}), workflows.WithLogger(slog.Default()))
	check(t, o.Apply(remaining))
	check(t, o.Validate())
	newClient(t, s, clearOptions, clock, remaining)
}

func TestConstructorsDetachCapturedOptions(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var captured []*workflows.Options
	shared := workflows.OptionFunc(func(o *workflows.Options) error {
		captured = append(captured, o)
		return o.Apply(workflows.WithClock(func() time.Time { return now }))
	})
	s := memory.New()
	client := newClient(t, s, shared)
	ref := workflows.NewRef[int, int](workflows.DefinitionKey{Name: "delayed", Version: 1})
	register := ref.Bind(func(_ *workflows.Run, n int) (int, error) { return n, nil })
	registry := workflows.NewRegistry()
	check(t, register(registry))
	independent := newWorker(t, s, registry, shared)
	derived, err := client.NewWorker(register, shared)
	check(t, err)
	if len(captured) != 3 {
		t.Fatalf("option called %d times, want once per constructor", len(captured))
	}
	for _, o := range captured {
		check(t, o.Apply(workflows.WithClock(func() time.Time { return now.Add(time.Hour) })))
	}
	handle := start(t, client, ref, 1, workflows.WithDelay(time.Hour))
	info, found, err := client.Find(t.Context(), handle.ID())
	if err != nil || !found || !info.CreatedAt.Equal(now) {
		t.Fatalf("workflow created at %v, found %t, error %v", info.CreatedAt, found, err)
	}
	advance(t, independent, handle.ID(), workflows.AdvanceNotDue, "")
	advance(t, derived, handle.ID(), workflows.AdvanceNotDue, "")
}

func TestIndependentClientAndWorkerLogWakeupsWithRequestID(t *testing.T) {
	s := memory.New()
	var logs bytes.Buffer
	logger := workflows.WithLogger(slog.New(slog.NewTextHandler(&logs, nil)))
	propagator := requestIDPropagator{}
	metadata := workflows.WithPropagator(propagator)
	notify := workflows.WithNotifier(workflows.NotifierFunc(func(ctx context.Context, _ workflows.Wakeup) error {
		return fmt.Errorf("wakeup unavailable for request %v", ctx.Value(propagator))
	}))
	opts := []workflows.Option{logger, nil, metadata, notify}
	shared := workflows.WithOptions(opts...)
	clear(opts) // The group has captured its options.

	client := newClient(t, struct{ store.ClientStore }{s}, shared, workflows.WithDefaultQueue("reminders"))
	ref := workflows.NewRef[string, string](workflows.DefinitionKey{Name: "reminder", Version: 1})
	registry := workflows.NewRegistry()
	check(t, registry.Register(ref, func(run *workflows.Run, message string) (string, error) {
		return message, run.Sleep("remind", time.Hour)
	}))
	worker := newWorker(t, struct{ store.WorkerStore }{s}, registry, shared, workflows.WithQueues("reminders"))

	handle, err := client.Start(context.WithValue(t.Context(), propagator, "R42"), ref, "follow up")
	check(t, err)
	advance(t, worker, handle.ID(), workflows.AdvanceApplied, workflows.StatusWaiting)
	if strings.Count(logs.String(), "wakeup unavailable for request R42") != 2 {
		t.Fatalf("expected both wakeups to log the original request ID, got %s", &logs)
	}
}

type countingCodec struct {
	workflows.JSONCodec
	idCalls int
}

func (c *countingCodec) ID() string {
	c.idCalls++
	return c.JSONCodec.ID()
}

func TestSharedOptionsRejectNilCodecs(t *testing.T) {
	var codec *workflows.JSONCodec
	entries := optionEntries(t)
	for _, tc := range []struct {
		name  string
		first func(next workflows.Option) workflows.Option
	}{
		{"codec", func(workflows.Option) workflows.Option { return workflows.WithCodec(nil) }},
		{"decoder", func(workflows.Option) workflows.Option { return workflows.WithDecoder(codec) }},
		{"group", func(next workflows.Option) workflows.Option {
			return workflows.WithOptions(workflows.WithOptions(workflows.WithDecoder(codec)), next)
		}},
	} {
		for _, entry := range entries {
			t.Run(tc.name+"/"+entry.name, func(t *testing.T) {
				afterError := &countingCodec{}
				decoder := workflows.WithDecoder(afterError)
				calls := 0
				next := workflows.OptionFunc(func(o *workflows.Options) error {
					calls++
					return o.Apply(decoder)
				})
				if err := entry.runInvalid(t, tc.first(next), next); !errors.Is(err, store.ErrInvalid) {
					t.Errorf("error = %v, want ErrInvalid", err)
				}
				if calls != 0 || afterError.idCalls != 0 {
					t.Errorf("subsequent option calls = %d, decoder ID calls = %d, want both zero", calls, afterError.idCalls)
				}
			})
		}
	}
}

type blankIDCodec struct{ workflows.JSONCodec }

func (blankIDCodec) ID() string { return " \t\n" }

type codecConfigError struct{ cause error }

func (e *codecConfigError) Error() string { return "configure codec: " + e.cause.Error() }
func (e *codecConfigError) Unwrap() error { return e.cause }

func TestNestedOptionsRejectBlankCodecID(t *testing.T) {
	entries := optionEntries(t)
	for _, tc := range []struct {
		name    string
		invalid workflows.Option
	}{
		{"WithCodec", workflows.WithCodec(blankIDCodec{})},
		{"WithDecoder", workflows.WithDecoder(blankIDCodec{})},
	} {
		for _, entry := range entries {
			t.Run(tc.name+"/"+entry.name, func(t *testing.T) {
				calls := 0
				next := workflows.OptionFunc(func(*workflows.Options) error {
					calls++
					return nil
				})
				var wrapped *codecConfigError
				wrap := workflows.OptionFunc(func(o *workflows.Options) error {
					if err := o.Apply(workflows.WithOptions(tc.invalid, next), next); err != nil {
						wrapped = &codecConfigError{cause: err}
						return fmt.Errorf("apply workflow options: %w", wrapped)
					}
					return nil
				})

				err := entry.runInvalid(t, workflows.WithOptions(wrap, next), next)
				if !errors.Is(err, store.ErrInvalid) {
					t.Errorf("error = %v, want ErrInvalid", err)
				}
				var got *codecConfigError
				if !errors.As(err, &got) || got != wrapped {
					t.Errorf("error = %v, want the original *codecConfigError", err)
				}
				if calls != 0 {
					t.Errorf("ran subsequent options %d times, want 0", calls)
				}
			})
		}
	}
}

func TestClientWorkerInheritsCodecsAndIsolatesOverrides(t *testing.T) {
	s := memory.New()
	codec := claimcheck.New(workflows.JSONCodec{})
	encoded := newClient(t, s, workflows.WithCodec(codec))
	plain := newClient(t, s)
	ref := workflows.NewRef[string, int](workflows.DefinitionKey{Name: "length", Version: 1})
	length := func(_ context.Context, value string) (int, error) { return len(value), nil }
	register := ref.Bind(workflows.Step("measure", length))
	inherited, err := encoded.NewWorker(register)
	check(t, err)
	overridden, err := plain.NewWorker(register, workflows.WithDecoder(codec))
	check(t, err)
	for _, w := range []*workflows.Worker{inherited, overridden} {
		handle := start(t, encoded, ref, "abcd")
		advance(t, w, handle.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
		got, err := handle.Result(t.Context())
		if err != nil || got != 4 {
			t.Fatalf("adapted step result = %d, %v", got, err)
		}
		if _, err := plain.Attach(ref, handle.ID()).Result(t.Context()); !errors.Is(err, workflows.ErrCodecUnavailable) {
			t.Fatalf("worker decoder leaked into client: %v", err)
		}
	}
}

func TestClientWorkerClockOverride(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := workflows.WithClock(func() time.Time { return now })
	later := workflows.WithClock(func() time.Time { return now.Add(time.Hour) })
	shared := workflows.WithOptions(later, clock)
	client := newClient(t, memory.New(), later, shared)
	ref := workflows.NewRef[int, int](workflows.DefinitionKey{Name: "delayed", Version: 1})
	register := ref.Bind(func(_ *workflows.Run, n int) (int, error) { return n, nil })
	ahead, err := client.NewWorker(register, shared, later)
	check(t, err)
	inherited, err := client.NewWorker(register, workflows.WithOptions())
	check(t, err)

	handle := start(t, client, ref, 1, workflows.WithDelay(time.Hour))
	advance(t, inherited, handle.ID(), workflows.AdvanceNotDue, "")
	advance(t, ahead, handle.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
}

func TestClientWorkerValidatesStoreAndRegistration(t *testing.T) {
	client := newClient(t, memory.New())
	for _, tc := range []struct {
		name  string
		store store.ClientStore
	}{
		{"nil interface", nil},
		{"typed nil pointer", (*memory.Store)(nil)},
	} {
		t.Run("WithStore/"+tc.name, func(t *testing.T) {
			bound, err := client.WithStore(tc.store)
			if bound != nil {
				t.Errorf("WithStore returned %v, want nil Client", bound)
			}
			if !errors.Is(err, store.ErrInvalid) {
				t.Errorf("WithStore error = %v, want ErrInvalid", err)
			}
		})
	}

	clientOnly := newClient(t, struct{ store.ClientStore }{memory.New()})
	ref := workflows.NewRef[string, string](workflows.DefinitionKey{Name: "dispatch", Version: 1})
	rejected := errors.New("register workflows")
	for _, tc := range []struct {
		name     string
		client   *workflows.Client
		register func(*workflows.Registry) error
		wantErr  error
	}{
		{"client-only store", clientOnly, func(*workflows.Registry) error { return nil }, store.ErrInvalid},
		{"nil registration", client, nil, store.ErrInvalid},
		{"nil handler", client, ref.Bind(workflows.Step[string, string]("send", nil)), store.ErrInvalid},
		{"registration error", client, func(*workflows.Registry) error { return rejected }, rejected},
	} {
		t.Run("NewWorker/"+tc.name, func(t *testing.T) {
			worker, err := tc.client.NewWorker(tc.register)
			if worker != nil {
				t.Errorf("NewWorker returned %v, want nil Worker", worker)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("NewWorker error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestExponentialBackoffCapsWithoutOverflow(t *testing.T) {
	limit := time.Duration(math.MaxInt64)
	for _, tc := range []struct {
		name        string
		base, limit time.Duration
		attempt     int
		want        time.Duration
	}{
		{"first attempt", time.Second, time.Minute, 1, time.Second},
		{"doubles", time.Second, time.Minute, 3, 4 * time.Second},
		{"cap on first attempt", time.Minute, time.Second, 1, time.Second},
		{"large attempt", time.Nanosecond, limit, math.MaxInt, limit},
		{"large base", limit / 3, limit, 3, limit},
		{"disabled", -time.Second, time.Minute, 3, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := workflows.ExponentialBackoff(tc.base, tc.limit)(tc.attempt); got != tc.want {
				t.Fatalf("delay = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestParseStatusAndRetryOverride(t *testing.T) {
	if status, err := workflows.ParseStatus("waiting"); err != nil || status != workflows.StatusWaiting {
		t.Fatalf("ParseStatus(waiting) = %q, %v", status, err)
	}
	if _, err := workflows.ParseStatus("missing"); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("ParseStatus(missing) error = %v", err)
	}
	cause := errors.New("remote server is busy")
	wrapped := fmt.Errorf("request: %w", workflows.RetryAfter(cause, 4*time.Second))
	if delay, ok := workflows.AsRetryAfter(wrapped); !ok || delay != 4*time.Second || !errors.Is(wrapped, cause) {
		t.Fatalf("AsRetryAfter = %v, %v", delay, ok)
	}
	if _, ok := workflows.AsRetryAfter(cause); ok {
		t.Fatal("ordinary error appeared to request a retry delay")
	}
}
