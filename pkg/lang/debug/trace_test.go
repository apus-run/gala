package debug_test

import (
	"runtime"
	"strings"
	"testing"

	"github.com/apus-run/gala/pkg/lang/debug"
	"github.com/stretchr/testify/require"
)

func TestTrace(t *testing.T) {
	f := runtime.Frame{File: "worker.go", Line: 17}
	require.Equal(t, "<unknown> (worker.go:17)", debug.FrameToString(f))
	f.Function = "worker.run"
	require.Equal(t, "worker.run (worker.go:17)", debug.FrameToString(f))

	trace := debug.GetLazyStacktrace(0)
	require.NotEmpty(t, trace)
	text := trace.String()
	require.Contains(t, strings.SplitN(text, "\n", 2)[0], "debug.GetLazyStacktrace")
	require.Contains(t, text, "TestTrace")
	require.Equal(t, text, trace.String())
	caller := debug.GetLazyStacktrace(1).String()
	require.Contains(t, strings.SplitN(caller, "\n", 2)[0], "TestTrace")
}

func TestFreeOSMemory(t *testing.T) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	debug.FreeOSMemory()
	runtime.ReadMemStats(&after)
	require.Greater(t, after.NumGC, before.NumGC)
}
