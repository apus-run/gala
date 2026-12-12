//go:build !release

package must

import (
	"fmt"
	"time"

	"github.com/apus-run/gala/pkg/lang/debug"
)

// ShouldErr panics on the first error in development builds.
// Release builds return the error instead.
func ShouldErr(errs ...error) error {
	if err := firstError(errs); err != nil {
		hardPanic(err)
	}
	return nil
}

func hardPanic(v any) {
	time.AfterFunc(5*time.Second, delayedPanic(v, debug.GetLazyStacktrace(2)))
	panic(v)
}

// Capture the original callers before the stack unwinds.
func delayedPanic(v any, trace debug.LazyStacktrace) func() {
	return func() {
		panic(fmt.Sprintf("Re-triggering panic %v as unrecoverable. Original stacktrace:\n%s", v, trace))
	}
}
