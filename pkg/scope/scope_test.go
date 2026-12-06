package scope_test

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apus-run/gala/pkg/scope"
)

type logProvider struct{ logger *slog.Logger }

func (p logProvider) Logger() *slog.Logger { return p.logger }

func TestLoggerFallsBackWhenProviderReturnsNil(t *testing.T) {
	ctx := scope.With(t.Context(), logProvider{})
	if got := scope.Logger(ctx); got != slog.Default() {
		t.Fatalf("Logger = %p, want slog.Default() %p", got, slog.Default())
	}
}

func TestApplicationAndWorkUnitLifetimes(t *testing.T) {
	type logging interface{ Logger() *slog.Logger }
	logger := slog.New(slog.DiscardHandler)
	ctx := scope.With(t.Context(), logProvider{logger})
	scope.Store(ctx, "value", 1)
	next := scope.New(ctx)
	if app := scope.Get[logging](next, "test.Log"); app.Logger() != logger || scope.Logger(next) != logger {
		t.Fatal("new unit lost the parent's application logger")
	}
	type otherApp struct{}
	replaced := scope.With(ctx, otherApp{})
	if _, ok := scope.Find[otherApp](replaced); !ok {
		t.Fatal("With did not install the new application")
	}
	if scope.Logger(replaced) != slog.Default() || scope.Logger(t.Context()) != slog.Default() {
		t.Fatal("expected the default logger without a logging provider")
	}
	if _, ok := scope.Load[int](replaced, "value"); ok {
		t.Fatal("With inherited the old unit's cached value")
	}
	if got, ok := scope.Load[int](ctx, "value"); !ok || got != 1 || scope.Logger(ctx) != logger {
		t.Fatal("replacing the application modified the parent")
	}
}

func TestMissingApplicationCapability(t *testing.T) {
	type sender interface{ Send() error }
	for _, ctx := range []context.Context{scope.New(t.Context()), scope.With(t.Context(), struct{}{})} {
		if app, ok := scope.Find[sender](ctx); ok || app != nil {
			t.Fatal("Find reported a missing capability as present")
		}
		func() {
			defer func() {
				message, ok := recover().(string)
				if !ok || !strings.Contains(message, "mail.Send") {
					t.Errorf("expected Get to panic with the caller name, got %q", message)
				}
			}()
			scope.Get[sender](ctx, "mail.Send")
		}()
	}
}

func TestUnitLifetime(t *testing.T) {
	parent, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	type traceKey struct{}
	parent = context.WithValue(parent, traceKey{}, "trace")
	now := time.Date(2025, 1, 2, 3, 4, 5, 0, time.FixedZone("business", -7*3600))
	parent = scope.WithClock(parent, func() time.Time { return now })
	ctx := scope.Ensure(parent)
	scope.Store(ctx, "id", 21)
	child, stop := context.WithCancel(ctx)
	defer stop()
	if scope.Ensure(child) != child {
		t.Fatal("Ensure replaced an existing work unit")
	}
	if got, ok := scope.Load[int](child, "id"); !ok || got != 21 {
		t.Fatalf("child id = %d, present = %v", got, ok)
	}
	if _, ok := scope.Load[string](ctx, "id"); ok {
		t.Fatal("Load accepted a mismatched type")
	}
	next := scope.New(child)
	if _, ok := scope.Load[int](next, "id"); ok {
		t.Fatal("new delivery inherited a cached value")
	}
	if next.Value(traceKey{}) != "trace" || scope.Now(next) != now {
		t.Fatal("new delivery lost its trace ID or clock")
	}
	want, _ := parent.Deadline()
	if got, ok := next.Deadline(); !ok || got != want {
		t.Fatal("new delivery lost its deadline")
	}
	cancel()
	if next.Err() != context.Canceled {
		t.Fatal("parent cancellation did not propagate")
	}
}

func TestLocalConcurrentFirstUse(t *testing.T) {
	var calls atomic.Int32
	state := scope.Local(func() *int32 {
		n := calls.Add(1)
		return &n
	})
	if got := state(t.Context()); got != nil || calls.Load() != 0 {
		t.Fatal("unscoped lookup initialized state")
	}
	ctx := scope.New(t.Context())
	var results [32]*int32
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() { results[i] = state(ctx) })
	}
	wg.Wait()
	for _, got := range results {
		if got == nil || got != results[0] || *got != 1 {
			t.Fatal("concurrent callers received distinct state")
		}
	}
	if got := state(scope.New(ctx)); got == results[0] || *got != 2 {
		t.Fatal("new delivery reused its parent's component state")
	}
}

func TestContextClocks(t *testing.T) {
	parent := t.Context()
	before := time.Now()
	if got := scope.Now(parent); got.Before(before) || got.After(time.Now()) {
		t.Fatalf("default clock returned %v", got)
	}
	first := time.Date(2000, 1, 1, 12, 0, 0, 0, time.UTC)
	current := first
	ctx := scope.WithClock(parent, func() time.Time { return current })
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	override := scope.WithClock(child, func() time.Time { return first })
	current = current.AddDate(0, 0, 1)
	if got := scope.Now(child); !got.Equal(current) {
		t.Errorf("inherited clock returned %v, want %v", got, current)
	}
	if got := scope.Now(override); !got.Equal(first) {
		t.Errorf("overridden clock returned %v, want %v", got, first)
	}
}

func TestControllableClock(t *testing.T) {
	var clock scope.Clock
	fixed := time.Date(2024, 1, 1, 23, 0, 0, 0, time.UTC)
	clock.StopAt(fixed)
	base := scope.WithClock(t.Context(), clock.Now)
	if got := scope.Now(scope.New(base)); !got.Equal(fixed) {
		t.Fatalf("controlled clock = %v", got)
	}
	override := fixed.Add(time.Hour)
	ctx := scope.WithClock(base, func() time.Time { return override })
	if got := scope.Now(scope.New(ctx)); got != override {
		t.Fatalf("override = %v", got)
	}
	before := time.Now()
	clock.Run()
	if got := scope.Now(base); got.Before(before) || got.After(time.Now()) {
		t.Fatalf("resumed clock = %v", got)
	}
}
