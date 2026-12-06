package tracingtest

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/apus-run/gala/components/observe/tracing"
)

type tracerFunc func(context.Context, string, ...tracing.SpanOption) (context.Context, tracing.Span)

func (f tracerFunc) Tracer(string) tracing.Tracer { return f }
func (f tracerFunc) Start(ctx context.Context, name string, opts ...tracing.SpanOption) (context.Context, tracing.Span) {
	return f(ctx, name, opts...)
}

type alwaysRecording struct{ tracing.Span }

func (alwaysRecording) IsRecording() bool { return true }

type extractFunc struct {
	tracing.Propagator
	extract func(context.Context, tracing.Carrier) context.Context
}

func (p extractFunc) Extract(ctx context.Context, c tracing.Carrier) context.Context {
	return p.extract(ctx, c)
}

// Run 供后端作者自检。子进程允许各项约定按预期失败。
func TestRunRejectsBrokenBackends(t *testing.T) {
	const role = "nonconforming-backends"
	if args := recorderSubprocessArgs(t); len(args) == 1 && args[0] == role {
		rec := New()
		base := rec.Tracer("broken")
		t.Run("lost context", func(t *testing.T) {
			Run(t, tracerFunc(func(ctx context.Context, n string, opts ...tracing.SpanOption) (context.Context, tracing.Span) {
				_, s := base.Start(ctx, n, opts...)
				return ctx, s
			}), rec)
		})
		t.Run("lost options and lifecycle", func(t *testing.T) {
			Run(t, tracerFunc(func(ctx context.Context, n string, _ ...tracing.SpanOption) (context.Context, tracing.Span) {
				ctx, s := base.Start(ctx, n)
				return ctx, alwaysRecording{s}
			}), nil)
		})
		t.Run("detached child", func(t *testing.T) {
			Run(t, tracerFunc(func(_ context.Context, n string, opts ...tracing.SpanOption) (context.Context, tracing.Span) {
				return base.Start(context.Background(), n, opts...)
			}), rec)
		})
		t.Run("ignored carrier", func(t *testing.T) {
			Run(t, rec, extractFunc{rec, func(ctx context.Context, _ tracing.Carrier) context.Context { return ctx }})
		})
		t.Run("fabricated upstream", func(t *testing.T) {
			parent, s := base.Start(t.Context(), "fallback")
			defer s.End()
			Run(t, rec, extractFunc{rec, func(ctx context.Context, c tracing.Carrier) context.Context {
				if len(c.Keys()) == 0 {
					return parent
				}
				return rec.Extract(ctx, c)
			}})
		})
		return
	}
	out, err := recorderCommand(t, role).CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("suite exit = %v\n%s", err, out)
	}
	output := string(out)
	for _, check := range []string{
		"lost_context/StartPutsSpanInContext",
		"lost_context/PropagationRoundTrip",
		"lost_options_and_lifecycle/NewRoot",
		"lost_options_and_lifecycle/SafeAfterEndAndWithNil",
		"detached_child/ChildSharesTrace",
		"detached_child/PropagationRoundTrip",
		"ignored_carrier/PropagationRoundTrip",
		"fabricated_upstream/PropagationRoundTrip",
	} {
		if !strings.Contains(output, "--- FAIL: "+t.Name()+"/"+check+" ") {
			t.Errorf("suite did not report failed check %s\n%s", check, output)
		}
	}
}
