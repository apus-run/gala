//go:build !release

package must

import (
	"errors"
	"testing"
	"testing/synctest"

	"github.com/apus-run/gala/pkg/lang/debug"
	"github.com/stretchr/testify/require"
)

func TestDevelopmentPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := errors.New("first")
		require.PanicsWithValue(t, first, func() { ShouldErr(nil, first, errors.New("second")) })
		require.PanicsWithValue(t, first, func() { Should(first) })
	})
}

func TestDelayedPanicPreservesTrace(t *testing.T) {
	trace := debug.GetLazyStacktrace(1)
	require.PanicsWithValue(t, "Re-triggering panic first as unrecoverable. Original stacktrace:\n"+trace.String(), delayedPanic("first", trace))
}
