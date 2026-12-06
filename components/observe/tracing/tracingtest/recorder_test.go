package tracingtest

import (
	"context"
	"encoding/json"
	"flag"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/apus-run/gala/components/observe/tracing"
)

func TestRecorderStartSampling(t *testing.T) {
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const parentID = "00f067aa0ba902b7"
	const prefix = "00-" + traceID + "-" + parentID + "-"
	rec := New()
	tracer := rec.Tracer("test")
	sampled := rec.Extract(t.Context(), tracing.MapCarrier{header: prefix + "01"})
	unsampled := rec.Extract(t.Context(), tracing.MapCarrier{header: prefix + "00"})
	local, localParent := tracer.Start(unsampled, "local parent")
	defer localParent.End()
	for _, tc := range []struct {
		name         string
		parent       context.Context
		opts         []tracing.SpanOption
		wantSampled  bool
		wantParentID string
	}{
		{"root", t.Context(), nil, true, ""},
		{"sampled child", sampled, nil, true, parentID},
		{"unsampled child", unsampled, nil, false, parentID},
		{"local descendant", local, nil, false, localParent.SpanContext().SpanID},
		{"new root", unsampled, []tracing.SpanOption{tracing.WithNewRoot()}, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, span := tracer.Start(tc.parent, tc.name, tc.opts...)
			if !span.IsRecording() {
				t.Error("Recorder should record the local span")
			}
			span.End()
			if sc := span.SpanContext(); !sc.IsValid() || sc.Sampled != tc.wantSampled {
				t.Errorf("SpanContext = %+v, want sampled=%t", sc, tc.wantSampled)
			}
			if got, ok := rec.SpanByName(tc.name); !ok || got.ParentID != tc.wantParentID {
				t.Errorf("recorded=%t, ParentID=%q, want %q", ok, got.ParentID, tc.wantParentID)
			}
		})
	}
}

func TestRecorderExtractTraceFlags(t *testing.T) {
	const prefix = "01-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-"
	rec := New()
	for _, tc := range []struct {
		suffix  string
		valid   bool
		sampled bool
	}{
		{"02", true, false},
		{"03", true, true},
		{"03-future-data", true, true},
		{"1", false, false},
		{"gg", false, false},
	} {
		ctx := rec.Extract(t.Context(), tracing.MapCarrier{header: prefix + tc.suffix})
		if got := tracing.SpanFromContext(ctx).SpanContext(); got.IsValid() != tc.valid || got.Sampled != tc.sampled {
			t.Errorf("traceparent suffix %q: valid=%t sampled=%t, want %t and %t", tc.suffix, got.IsValid(), got.Sampled, tc.valid, tc.sampled)
		}
	}
}

func TestRecorderExtractWithExistingParent(t *testing.T) {
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const spanID = "00f067aa0ba902b7"
	const ids = "-" + traceID + "-" + spanID + "-"
	rec := New()
	ctx, parent := rec.Tracer("test").Start(t.Context(), "local")
	defer parent.End()

	for _, tc := range []struct{ name, value string }{
		{"empty", ""},
		{"missing flags", "00-" + traceID + "-" + spanID},
		{"short version", "0" + ids + "01"},
		{"reserved version", "ff" + ids + "01"},
		{"invalid version", "gz" + ids + "01"},
		{"uppercase version", "0A" + ids + "01"},
		{"short trace ID", "00-aaaa-" + spanID + "-01"},
		{"short span ID", "00-" + traceID + "-bbbb-01"},
		{"zero trace ID", "00-00000000000000000000000000000000-" + spanID + "-01"},
		{"zero span ID", "00-" + traceID + "-0000000000000000-01"},
		{"invalid trace ID", "00-g" + traceID[1:] + "-" + spanID + "-01"},
		{"invalid span ID", "00-" + traceID + "-g" + spanID[1:] + "-01"},
		{"uppercase trace ID", "00-A" + traceID[1:] + "-" + spanID + "-01"},
		{"uppercase span ID", "00-" + traceID + "-A" + spanID[1:] + "-01"},
		{"short flags", "00" + ids + "1"},
		{"invalid flags", "00" + ids + "gg"},
		{"uppercase flags", "01" + ids + "0F"},
		{"unsupported version 00 flags", "00" + ids + "04"},
		{"unsupported version 00 flags with a trailing dash", "00" + ids + "04-"},
		{"extra version 00 field", "00" + ids + "01-extra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := rec.Extract(ctx, tracing.MapCarrier{header: tc.value})
			if s := tracing.SpanFromContext(got); s != parent {
				t.Errorf("Extract(%q) replaced the local parent with %+v", tc.value, s.SpanContext())
			}
		})
	}

	for _, tc := range []struct {
		flags           string
		sampled, random bool
	}{{"00", false, false}, {"03", true, true}, {"03-", true, true}} {
		t.Run("valid remote parent "+tc.flags, func(t *testing.T) {
			got := rec.Extract(ctx, tracing.MapCarrier{header: "00" + ids + tc.flags})
			want := tracing.SpanContext{TraceID: traceID, SpanID: spanID, Sampled: tc.sampled, RandomTraceID: tc.random}
			if s := tracing.SpanFromContext(got); s.SpanContext() != want || s.IsRecording() {
				t.Errorf("current span = %+v, recording = %t, want remote %+v", s.SpanContext(), s.IsRecording(), want)
			}
		})
	}
}

func TestRecorderSkipsParentSpanID(t *testing.T) {
	const rollover = "gala-tracingtest-rollover"
	args := recorderSubprocessArgs(t)
	if len(args) != 1 || args[0] != rollover {
		runRecorderSubprocess(t, rollover)
		return
	}

	// 在子进程中让首个候选 ID 撞上父级，再取一次时序列恰好回绕。
	idSequence.Store(math.MaxUint64 - 1)

	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const parentID = "ffffffffffffffff"
	rec := New()
	ctx := rec.Extract(t.Context(), tracing.MapCarrier{header: "00-" + traceID + "-" + parentID + "-01"})
	_, child := rec.Tracer("downstream").Start(ctx, "receive")
	child.End()

	got, ok := rec.SpanByName("receive")
	if !ok || got.TraceID != traceID || got.ParentID != parentID {
		t.Fatalf("recorded child = %+v, want trace %s and parent %s", got, traceID, parentID)
	}
	if got.SpanID != "0000000000000001" {
		t.Errorf("child SpanID = %q, want 0000000000000001 after skipping the parent and zero", got.SpanID)
	}
}

func TestRecorderCrossProcessPropagation(t *testing.T) {
	const inject = "gala-tracingtest-inject"
	const extract = "gala-tracingtest-extract"
	var message struct {
		Carrier       tracing.MapCarrier
		Parent        tracing.SpanContext
		SequenceStart uint64
	}

	args := recorderSubprocessArgs(t)
	if len(args) == 2 && args[0] == inject {
		message.SequenceStart = idSequence.Load()
		rec := New()
		ctx, parent := rec.Tracer("upstream").Start(t.Context(), "send")
		defer parent.End()
		message.Parent = parent.SpanContext()
		message.Carrier = tracing.MapCarrier{}
		rec.Inject(ctx, message.Carrier)
		data, err := json.Marshal(message)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(args[1], data, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}

	if len(args) == 2 && args[0] == extract {
		data, err := os.ReadFile(args[1])
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &message); err != nil {
			t.Fatal(err)
		}
		sequenceStart := idSequence.Load()
		rec := New()
		ctx := rec.Extract(t.Context(), message.Carrier)
		if got := tracing.SpanFromContext(ctx).SpanContext(); !got.IsValid() || got != message.Parent {
			t.Fatalf("extracted parent = %+v, want %+v", got, message.Parent)
		}
		_, child := rec.Tracer("downstream").Start(ctx, "receive")
		child.End()
		got, ok := rec.SpanByName("receive")
		if !ok || got.TraceID != message.Parent.TraceID || got.ParentID != message.Parent.SpanID {
			t.Fatalf("recorded child = %+v, parent = %+v", got, message.Parent)
		}
		if got.SpanID == "" || got.SpanID == "0000000000000000" {
			t.Fatalf("invalid child SpanID %q", got.SpanID)
		}
		if got.SpanID == got.ParentID {
			t.Fatalf("child reused upstream SpanID %q", got.SpanID)
		}
		if sequenceStart == message.SequenceStart {
			t.Error("independent recorder processes used the same ID sequence start")
		}
		return
	}

	// 两端都从新进程的第一个 span 开始，避免其他测试推进序列后掩盖重复 ID。
	path := filepath.Join(t.TempDir(), "message.json")
	runRecorderSubprocess(t, inject, path)
	runRecorderSubprocess(t, extract, path)
}

// 只在测试二进制单独运行当前用例时读取 -- 后的子进程参数。
func recorderSubprocessArgs(t *testing.T) []string {
	if len(os.Args) < 2 || os.Args[1] != "-test.run=^"+t.Name()+"$" {
		return nil
	}
	return flag.Args()
}

func recorderCommand(t *testing.T, role string, values ...string) *exec.Cmd {
	t.Helper()
	args := []string{"-test.run=^" + t.Name() + "$"}
	if dir := os.Getenv("GOCOVERDIR"); testing.CoverMode() != "" && dir != "" {
		// 让 go test 一起汇总在子进程中执行的断言和 ID 回绕分支。
		args = append(args, "-test.gocoverdir="+dir)
	}
	args = append(args, "--", role)
	return exec.CommandContext(t.Context(), os.Args[0], append(args, values...)...)
}

func runRecorderSubprocess(t *testing.T, role string, values ...string) {
	t.Helper()
	cmd := recorderCommand(t, role, values...)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s subprocess: %v\n%s", role, err, output)
	}
}

type secretValue string

func (v secretValue) LogValue() slog.Value { return slog.StringValue("resolved:" + string(v)) }

func TestRecorderResolvesLogValuerAndSkipsEmptyKey(t *testing.T) {
	rec := New()
	_, span := rec.Tracer("test").Start(t.Context(), "op",
		tracing.WithAttrs(slog.Any("k", secretValue("ok")), slog.Attr{}),
	)
	span.End()
	got, ok := rec.SpanByName("op")
	if !ok {
		t.Fatal("span not recorded")
	}
	if got.Attrs["k"] != "resolved:ok" {
		t.Fatalf("Attrs[k] = %q, want resolved:ok", got.Attrs["k"])
	}
	if _, exists := got.Attrs[""]; exists {
		t.Fatalf("empty key attr was recorded: %+v", got.Attrs)
	}
}
